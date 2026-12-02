package main

import (
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

var (
	errTableGameUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "access.table_game_unavailable", "game unavailable for this table operation")
	errResumeGameRequired   = runtime.NewStatusError(runtime.ErrorClassDomain, "access.resume_game_required", "return to the original game before switching")
	errOriginalGameGone     = runtime.NewStatusError(runtime.ErrorClassDomain, "access.original_table_gone", "original table is unavailable")
)

type gameEntry struct {
	claimID    string
	resumeOnly bool
}

func (agent *agent) onEnterTable(self gsr.CommandContext, reply protocol.Context, request *demopb.EnterTableRequest) error {
	game, err := agent.gameForEntry(request.Game)
	if err != nil {
		return err
	}
	entry, err := agent.claimEntry(self, game.Name(), request.GetResumeOnly())
	if err != nil {
		return err
	}
	snapshot, err := game.EnterTable(self, entry)
	if err != nil {
		if originalTableGone(err, game.Name()) {
			return errOriginalGameGone
		}
		// 只有本次新占用且游戏已明确拒绝进入时才释放。未知结果交给原游戏核对。
		var unknown *unknownEnterError
		if !entry.resumeOnly && !errors.As(err, &unknown) && !errors.Is(err, errInvalidBackendReply) && !enterOutcomeUnknown(err) {
			name := game.Name()
			if _, releaseErr := agent.call(self, "online", onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand, agent.session.userID, name, name, entry.claimID); releaseErr != nil {
				_ = self.Logger().Error("未确认释放被拒绝的入桌占用", "game", name, "error", releaseErr.Error())
			}
		}
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ENTER_TABLE), &demopb.EnterTableResponse{Snapshot: snapshot})
}

// claimEntry 只在进入时访问 Online；恢复请求绝不创建新的占用。
func (agent *agent) claimEntry(self gsr.ServiceContext, game string, resumeOnly bool) (gameEntry, error) {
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
		value, err = agent.call(self, "online", onlinerpc.ServiceName, onlinerpc.ClaimGameCommand, uid, login, game, game, candidate)
	}
	if err != nil {
		return gameEntry{}, err
	}
	claim, _ := value.(map[string]any)
	name, _ := claim["game"].(string)
	node, _ := claim["game_node"].(string)
	id, _ := claim["claim_id"].(string)
	if name == "" || node != name || id == "" {
		return gameEntry{}, errInvalidBackendReply
	}
	if name != game {
		return gameEntry{}, errResumeGameRequired
	}
	return gameEntry{claimID: id, resumeOnly: id != candidate}, nil
}

func originalTableGone(err error, game string) bool {
	var status *runtime.StatusError
	return errors.As(err, &status) && status.Code == runtime.ErrorCode(game+".original_table_gone")
}

// gameForEntry 在同一次遍历中找到目标组件并检查同连接的入桌互斥。
func (agent *agent) gameForEntry(name string) (gameComponent, error) {
	if err := agent.session.snapshot().RequireLogin(); err != nil {
		return nil, err
	}
	var target gameComponent
	for _, game := range agent.games {
		if game.Name() == name {
			target = game
		} else if game.Entered() {
			return nil, errEnterRequired
		}
	}
	if target == nil {
		return nil, errTableGameUnavailable
	}
	return target, nil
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
