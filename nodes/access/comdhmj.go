package main

import (
	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	dhmjrpc "github.com/cnooljaw/gsrdemo/common/rpc/dhmj"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	"github.com/cnooljaw/gsrdemo/common/table"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

const dhmjGame = "dhmj"

// comDhmj 属于当前 Agent，保留目录返回的牌桌地址。
type comDhmj struct {
	deps         componentDependencies
	tableID      table.ID
	tableService cluster.ServiceName
	tableNode    cluster.NodeID
	roomID       string
	seat         int64
}

var _ gameComponent = (*comDhmj)(nil)

func newComDhmj(deps componentDependencies) *comDhmj {
	return &comDhmj{deps: deps}
}

func (*comDhmj) Name() string { return dhmjGame }

func (game *comDhmj) Entered() bool { return game.tableID != "" }

func (game *comDhmj) ClearTableRoute() {
	game.tableID, game.tableService, game.tableNode, game.roomID, game.seat = "", "", "", "", 0
}

func (game *comDhmj) ProtocolHandlers() map[uint32]any {
	return map[uint32]any{
		uint32(demopb.MsgId_C2S_DHMJ_DISCARD):   game.onDiscard,
		uint32(demopb.MsgId_C2S_DHMJ_RESPOND):   game.onRespond,
		uint32(demopb.MsgId_C2S_DHMJ_SELF_WIN):  game.onSelfWin,
		uint32(demopb.MsgId_C2S_DHMJ_KONG):      game.onKong,
		uint32(demopb.MsgId_C2S_DHMJ_PASS_SELF): game.onPassSelf,
		uint32(demopb.MsgId_C2S_DHMJ_TRUSTEE):   game.onTrustee,
	}
}

func (game *comDhmj) CommandHandlers() map[runtime.CommandID]any {
	return map[runtime.CommandID]any{
		dhmjSettlementPushCommand: game.handleSettlementPush,
		dhmjDiscardPushCommand:    game.handleDiscardPush,
		dhmjDrawPushCommand:       game.handleDrawPush,
		dhmjFlowerPushCommand:     game.handleFlowerPush,
		dhmjDealPushCommand:       game.handleDealPush,
		dhmjTurnPushCommand:       game.handleTurnPush,
		dhmjMeldPushCommand:       game.handleMeldPush,
		dhmjRoundEndPushCommand:   game.handleRoundEndPush,
		dhmjSeatPushCommand:       game.handleSeatPush,
		dhmjTrusteePushCommand:    game.handleTrusteePush,
	}
}

func (game *comDhmj) handleTrusteePush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := game.matchesEvent(login, payload); !matches || err != nil {
		return err
	}
	revision, revisionOK := payload["revision"].(uint64)
	seat, seatOK := payload["seat"].(int64)
	enabled, enabledOK := payload["enabled"].(bool)
	if !revisionOK || revision == 0 || !seatOK || seat < 0 || seat >= 4 || !enabledOK {
		return errInvalidBackendReply
	}
	return game.deps.Push(uint32(demopb.MsgId_S2C_DHMJ_TRUSTEE_PUSH), &demopb.DhmjTrusteePush{
		TableId: string(game.tableID), Revision: revision, Seat: seat, Enabled: enabled,
	})
}

func (game *comDhmj) handleSeatPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := game.matchesEvent(login, payload); !matches || err != nil {
		return err
	}
	revision, revisionOK := payload["revision"].(uint64)
	seat, seatOK := payload["seat"].(int64)
	uid, uidOK := payload["user_id"].(uint64)
	joined, joinedOK := payload["joined"].(bool)
	ready, readyOK := payload["ready"].(bool)
	if !revisionOK || revision == 0 || !seatOK || seat < 0 || seat >= 4 || !uidOK || uid == 0 ||
		!joinedOK || !readyOK || (!joined && ready) {
		return errInvalidBackendReply
	}
	return game.deps.Push(uint32(demopb.MsgId_S2C_DHMJ_SEAT_PUSH), &demopb.DhmjSeatPush{
		TableId: string(game.tableID), Revision: revision, Seat: seat, UserId: uid, Joined: joined, Ready: ready,
	})
}

func (game *comDhmj) matchesEvent(login string, payload map[string]any) (bool, error) {
	identity := game.deps.Identity()
	if identity.UserID == 0 || identity.LoginID != login || !game.Entered() {
		return false, nil
	}
	id, ok := payload["table_id"].(string)
	if !ok || id == "" {
		return false, errInvalidBackendReply
	}
	return table.ID(id) == game.tableID, nil
}

func (game *comDhmj) handleDiscardPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := game.matchesEvent(login, payload); !matches || err != nil {
		return err
	}
	revision, revisionOK := payload["revision"].(uint64)
	seat, seatOK := payload["seat"].(int64)
	turn, turnOK := payload["turn"].(uint64)
	tile, tileOK := payload["tile"].(int64)
	if !revisionOK || revision == 0 || !seatOK || seat < 0 || seat >= 4 ||
		!turnOK || turn == 0 || !tileOK || tile <= 0 || tile > 0x37 {
		return errInvalidBackendReply
	}
	return game.deps.Push(uint32(demopb.MsgId_S2C_DHMJ_DISCARD_PUSH), &demopb.DhmjDiscardPush{
		TableId: string(game.tableID), Revision: revision, Seat: seat, Turn: turn, Tile: tile,
	})
}

func (game *comDhmj) handleSettlementPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := game.matchesEvent(login, payload); !matches || err != nil {
		return err
	}
	identity := game.deps.Identity()
	settlement, ok := payload["settlement"].(map[string]any)
	uid, uidOK := settlement["user_id"].(uint64)
	if !ok || !uidOK || uid == 0 {
		return errInvalidBackendReply
	}
	if uid != identity.UserID {
		return nil
	}
	operationID, idOK := settlement["operation_id"].(string)
	version, versionOK := settlement["version"].(uint64)
	if !idOK || operationID == "" || settlement["status"] != "committed" || !versionOK || version == 0 {
		return errInvalidBackendReply
	}
	for _, field := range [...]string{"fee", "paid", "received", "balance"} {
		if amount, ok := settlement[field].(int64); !ok || amount < 0 {
			return errInvalidBackendReply
		}
	}
	message := &demopb.DhmjSettlementPush{}
	if err := clientMessage(payload, message); err != nil {
		return err
	}
	return game.deps.Push(uint32(demopb.MsgId_S2C_DHMJ_SETTLEMENT_PUSH), message)
}

func (game *comDhmj) EnterTable(self gsr.CommandContext, entry gameEntry) (*demopb.TableSnapshot, error) {
	identity := game.deps.Identity()
	route, value, err := joinNamedTable(self, game.deps, identity, tableEntryRPC{
		node: entry.node, directory: dhmjrpc.ServiceName,
		resolve: dhmjrpc.ResolveCommand, resume: dhmjrpc.ResumeCommand, discard: dhmjrpc.DiscardCommand, join: dhmjattack.TableJoinGameCommand,
		retryCode: "dhmj.seat_expired",
	}, entry)
	if route.id != "" {
		game.tableID, game.tableService, game.tableNode, game.roomID = route.id, route.service, entry.node, entry.roomID
	}
	if err != nil {
		return nil, err
	}
	snapshot, err := dhmjSnapshot(value, identity.UserID)
	if err != nil {
		return nil, err
	}
	if table.ID(snapshot.TableId) != route.id {
		return nil, errInvalidBackendReply
	}
	game.seat = snapshot.Seat
	snapshot.RoomId = game.roomID
	return snapshot, nil
}

func (game *comDhmj) ReadyTable(self gsr.CommandContext) error {
	value, err := game.callTable(self, dhmjattack.TableReadyCommand)
	return actionResult(value, err)
}

func (game *comDhmj) onDiscard(self gsr.CommandContext, reply protocol.Context, request *demopb.DhmjDiscardRequest) error {
	value, err := game.callTable(self, dhmjattack.TableDiscardCommand, request.Turn, request.Tile)
	return replyActionAck(reply, actionResult(value, err))
}

func (game *comDhmj) onRespond(self gsr.CommandContext, reply protocol.Context, request *demopb.DhmjRespondRequest) error {
	value, err := game.callTable(self, dhmjattack.TableRespondCommand, request.WindowId, request.Action)
	return replyActionAck(reply, actionResult(value, err))
}

func (game *comDhmj) onSelfWin(self gsr.CommandContext, reply protocol.Context, request *demopb.DhmjSelfWinRequest) error {
	value, err := game.callTable(self, dhmjattack.TableSelfWinCommand, request.Turn)
	return replyActionAck(reply, actionResult(value, err))
}

func (game *comDhmj) onKong(self gsr.CommandContext, reply protocol.Context, request *demopb.DhmjKongRequest) error {
	value, err := game.callTable(self, dhmjattack.TableKongCommand, request.Turn, request.Tile)
	return replyActionAck(reply, actionResult(value, err))
}

func (game *comDhmj) onPassSelf(self gsr.CommandContext, reply protocol.Context, request *demopb.DhmjPassSelfRequest) error {
	value, err := game.callTable(self, dhmjattack.TablePassSelfCommand, request.Turn)
	return replyActionAck(reply, actionResult(value, err))
}

func (game *comDhmj) onTrustee(self gsr.CommandContext, reply protocol.Context, request *demopb.DhmjTrusteeRequest) error {
	value, err := game.callTable(self, dhmjattack.TableTrusteeCommand, request.Enabled)
	return replyActionAck(reply, actionResult(value, err))
}

func (game *comDhmj) TableSnapshot(self gsr.CommandContext) (*demopb.TableSnapshot, error) {
	identity := game.deps.Identity()
	value, err := game.callTable(self, dhmjattack.TableSnapshotCommand)
	if err != nil {
		return nil, err
	}
	snapshot, err := dhmjSnapshot(value, identity.UserID)
	if err != nil || table.ID(snapshot.TableId) != game.tableID || snapshot.Seat != game.seat {
		return nil, errInvalidBackendReply
	}
	snapshot.RoomId = game.roomID
	return snapshot, nil
}

func (game *comDhmj) LeaveTable(self gsr.CommandContext) error {
	value, err := game.callTable(self, dhmjattack.TableLeaveCommand)
	if err := leaveTableResult(value, err); err != nil {
		return err
	}
	game.ClearTableRoute()
	return nil
}

func (game *comDhmj) callTable(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	identity := game.deps.Identity()
	if err := identity.RequireLogin(); err != nil {
		return nil, err
	}
	if !game.Entered() {
		return nil, errEnterRequired
	}
	return game.deps.Call(self, game.tableNode, game.tableService, cmd, append([]any{identity.UserID, identity.LoginID}, args...)...)
}

func (game *comDhmj) Disconnect(self gsr.ServiceContext) error {
	defer game.ClearTableRoute()
	if !game.Entered() {
		return nil
	}
	identity := game.deps.Identity()
	_, err := game.deps.Call(self, game.tableNode, game.tableService, dhmjattack.TableLeaveCommand, identity.UserID, identity.LoginID)
	return err
}

func dhmjSnapshot(value any, userID uint64) (*demopb.TableSnapshot, error) {
	fields, ok := value.(map[string]any)
	seat, hasSeat := fields["seat"].(int64)
	if !ok || !hasSeat || seat < 0 || seat >= 4 {
		return nil, errInvalidBackendReply
	}
	header, detail := tableSnapshotFields(fields, "dhmj")
	// Cluster 使用每个座位一个牌列表，Protobuf 用消息包住每组牌。
	if fields["phase"] == "playing" || fields["phase"] == "finished" {
		lists, ok := fields["discards"].([]any)
		if !ok || len(lists) != 4 {
			return nil, errInvalidBackendReply
		}
		discards := make([]any, len(lists))
		for seat, tiles := range lists {
			list, ok := tiles.([]any)
			if !ok {
				return nil, errInvalidBackendReply
			}
			discards[seat] = map[string]any{"tiles": list}
		}
		detail["discards"] = discards
	}
	snapshot := &demopb.TableSnapshot{}
	if err := clientMessage(header, snapshot); err != nil {
		return nil, err
	}
	switch snapshot.Phase {
	case "waiting", "playing", "finished":
	default:
		return nil, errInvalidBackendReply
	}
	if snapshot.TableId == "" {
		return nil, errInvalidBackendReply
	}
	if end := snapshot.GetDhmj().GetRoundEnd(); end != nil && (snapshot.Phase != "finished" || !validDhmjRoundEnd(end)) {
		return nil, errInvalidBackendReply
	}
	if settlement := snapshot.GetDhmj().GetSettlement(); settlement != nil && settlement.UserId != 0 && settlement.UserId != userID {
		return nil, errInvalidBackendReply
	}
	for _, player := range snapshot.Players {
		if player.GetSeat() == seat && player.GetUserId() == userID {
			return snapshot, nil
		}
	}
	return nil, errInvalidBackendReply
}
