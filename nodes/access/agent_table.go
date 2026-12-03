package main

import (
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

var (
	errTableGameUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "access.table_game_unavailable", "game unavailable for this table operation")
	errOriginalGameGone     = errors.New("original table is unavailable")
)

type resumeGameRequired string

func (resumeGameRequired) Error() string { return "return to the original game before switching" }

type gameEntry struct {
	claimID    string
	node       cluster.NodeID
	roomID     string
	resumeOnly bool
}

func supportsRoomAdmission(game string) bool {
	return game == "landlord" || game == dhmjGame || game == moleGame
}

func (agent *agent) onEnterTable(self gsr.CommandContext, reply protocol.Context, request *demopb.EnterTableRequest) error {
	game, err := agent.gameForEntry(request.Game)
	if err != nil {
		return err
	}
	roomID := request.GetRoomId()
	if roomID != "" && !supportsRoomAdmission(game.Name()) {
		return errTableGameUnavailable
	}
	entry, err := agent.claimEntry(self, game.Name(), roomID, request.GetResumeOnly())
	if err != nil {
		return replyEnterFailure(reply, game, err)
	}
	// Online 确认了唯一有效的占用，其他游戏的本地路由可以清除。
	for _, previous := range agent.games {
		if previous.Name() != game.Name() {
			previous.ClearTableRoute()
		}
	}
	snapshot, err := game.EnterTable(self, entry)
	if err != nil {
		if entryStatusIs(err, runtime.ErrorCode(game.Name()+".original_table_gone")) {
			return replyEnterFailure(reply, game, errOriginalGameGone)
		}
		// 原连接可能在读取占用之后完成离桌。只在 Online 确认后给客户端明确结果。
		if entry.resumeOnly && entryStatusIs(err, runtime.ErrorCode(game.Name()+".game_claim_mismatch")) {
			if _, claimErr := agent.claimEntry(self, game.Name(), "", true); claimErr != nil {
				return replyEnterFailure(reply, game, claimErr)
			}
		}
		// 只有本次新占用且游戏已明确拒绝进入时才释放。未知结果交给原游戏核对。
		var unknown *unknownEnterError
		if !entry.resumeOnly && !errors.As(err, &unknown) && !errors.Is(err, errInvalidBackendReply) && !enterOutcomeUnknown(err) {
			agent.releaseEntryClaim(self, game.Name(), string(entry.node), entry.claimID)
		}
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ENTER_TABLE), &demopb.EnterTableResponse{
		Result: &demopb.EnterTableResponse_Snapshot{Snapshot: snapshot},
	})
}

func replyEnterFailure(reply protocol.Context, game gameComponent, err error) error {
	var resume resumeGameRequired
	response := &demopb.EnterTableResponse{}
	switch {
	case errors.As(err, &resume):
		response.Result = &demopb.EnterTableResponse_ResumeGame{ResumeGame: string(resume)}
	case errors.Is(err, errOriginalGameGone):
		if game != nil {
			game.ClearTableRoute()
		}
		response.Result = &demopb.EnterTableResponse_OriginalTableGone{OriginalTableGone: &demopb.EnterTableResponse_OriginalSeatMissing{}}
	default:
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ENTER_TABLE), response)
}

// claimEntry 只在进入时访问 Online；恢复请求绝不创建新的占用。
func (agent *agent) claimEntry(self gsr.ServiceContext, game, roomID string, resumeOnly bool) (gameEntry, error) {
	uid, login := agent.session.userID, agent.session.loginID
	var candidate string
	var value any
	var err error
	if resumeOnly {
		value, err = agent.call(self, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, login)
		if err == nil && value == nil {
			return gameEntry{}, errOriginalGameGone
		}
	} else {
		candidate, err = connectionID()
		if err != nil {
			return gameEntry{}, err
		}
		command, target := runtime.CommandID(onlinerpc.ClaimGameCommand), game
		if roomID != "" {
			command, target = onlinerpc.ClaimRoomGameCommand, roomID
		}
		value, err = agent.call(self, "online", onlinerpc.ServiceName, command, uid, login, game, target, candidate)
		// 请求还未发给游戏，候选占用可能已写入。按候选 ID 尝试释放一次。
		if enterOutcomeUnknown(err) || errors.Is(err, runtime.ErrServicePanicked) || entryStatusIs(err, "online.game_claim_unavailable") {
			agent.releaseEntryCandidate(self, game, roomID, candidate)
		}
	}
	if err != nil {
		return gameEntry{}, err
	}
	claim, _ := value.(map[string]any)
	name, _ := claim["game"].(string)
	node, _ := claim["game_node"].(string)
	id, _ := claim["claim_id"].(string)
	room, _ := claim["room_id"].(string)
	roomRouted := room != "" && supportsRoomAdmission(name)
	if name == "" || node == "" || id == "" || (!roomRouted && node != name) ||
		(id == candidate && (name != game || room != roomID)) {
		if candidate != "" {
			agent.releaseEntryCandidate(self, game, roomID, candidate)
		}
		return gameEntry{}, errInvalidBackendReply
	}
	if name != game {
		return gameEntry{}, resumeGameRequired(name)
	}
	return gameEntry{claimID: id, node: cluster.NodeID(node), roomID: room, resumeOnly: id != candidate}, nil
}

func (agent *agent) releaseEntryCandidate(self gsr.ServiceContext, game, roomID, candidate string) {
	if roomID == "" {
		agent.releaseEntryClaim(self, game, game, candidate)
		return
	}
	// 房间由 Online 选择节点。申请回执丢失时，先确认实际节点和原候选身份。
	value, err := agent.call(self, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, agent.session.userID, agent.session.loginID)
	if err != nil {
		_ = self.Logger().Error("入桌候选占用未确认", "game", game, "error", err.Error())
		return
	}
	claim, _ := value.(map[string]any)
	node, _ := claim["game_node"].(string)
	if claim["game"] == game && claim["room_id"] == roomID && claim["claim_id"] == candidate && node != "" {
		agent.releaseEntryClaim(self, game, node, candidate)
	}
}

func (agent *agent) releaseEntryClaim(self gsr.ServiceContext, game, node, claimID string) {
	value, err := agent.call(self, "online", onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand, agent.session.userID, game, node, claimID)
	if _, ok := value.(bool); err == nil && !ok {
		err = errInvalidBackendReply
	}
	if err != nil {
		_ = self.Logger().Error("入桌占用释放未确认", "game", game, "error", err.Error())
	}
}

func entryStatusIs(err error, code runtime.ErrorCode) bool {
	var status *runtime.StatusError
	return errors.As(err, &status) && status.Code == code
}

// gameForEntry 核对登录并选择目标组件。游戏占用由 Online 判定。
func (agent *agent) gameForEntry(name string) (gameComponent, error) {
	if err := agent.session.snapshot().RequireLogin(); err != nil {
		return nil, err
	}
	for _, game := range agent.games {
		if game.Name() == name {
			return game, nil
		}
	}
	return nil, errTableGameUnavailable
}

func (agent *agent) currentTableGame() (gameComponent, error) {
	if err := agent.session.snapshot().RequireLogin(); err != nil {
		return nil, err
	}
	for _, game := range agent.games {
		if game.Entered() {
			return game, nil
		}
	}
	return nil, errEnterRequired
}

func (agent *agent) onGetTableSnapshot(self gsr.CommandContext, reply protocol.Context, _ *demopb.GetTableSnapshotRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	snapshot, err := game.TableSnapshot(self)
	if err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_GET_TABLE_SNAPSHOT), &demopb.GetTableSnapshotResponse{Snapshot: snapshot})
}

func (agent *agent) onReadyTable(self gsr.CommandContext, reply protocol.Context, _ *demopb.ReadyTableRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	ready, ok := game.(interface {
		ReadyTable(gsr.CommandContext) error
	})
	if !ok {
		return errTableGameUnavailable
	}
	return replyActionAck(reply, ready.ReadyTable(self))
}

func (agent *agent) onLeaveTable(self gsr.CommandContext, reply protocol.Context, _ *demopb.LeaveTableRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	return replyActionAck(reply, game.LeaveTable(self))
}

func replyActionAck(reply protocol.Context, err error) error {
	if err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ACTION_ACK), &demopb.ActionAck{})
}
