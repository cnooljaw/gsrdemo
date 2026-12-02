package main

import (
	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	"github.com/cnooljaw/gsrdemo/common/table"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

// comLandlord 处理本游戏接入协议，只持有路由，由所属 Agent 串行调用。
type comLandlord struct {
	deps         componentDependencies
	tableID      table.ID
	tableService cluster.ServiceName
	tableNode    cluster.NodeID
	roomID       string
}

var _ gameComponent = (*comLandlord)(nil)

// newComLandlord 创建每连接独立的游戏接入组件，构造时不调用注入能力。
func newComLandlord(deps componentDependencies) *comLandlord {
	return &comLandlord{deps: deps}
}

// Name 返回用于接入互斥与日志的游戏名称。
func (landlord *comLandlord) Name() string {
	return "landlord"
}

// Entered 从本游戏路由判断是否已进入，不另存状态。
func (landlord *comLandlord) Entered() bool {
	return landlord.tableID != ""
}

func (landlord *comLandlord) ClearTableRoute() {
	landlord.tableID, landlord.tableService, landlord.tableNode, landlord.roomID = "", "", "", ""
}

func (landlord *comLandlord) EnterTable(self gsr.CommandContext, entry gameEntry) (*demopb.TableSnapshot, error) {
	identity := landlord.deps.Identity()
	route, value, err := joinNamedTable(self, landlord.deps, identity, tableEntryRPC{
		node: entry.node, directory: landlordrpc.ServiceName,
		resolve: landlordrpc.ResolveCommand, resume: landlordrpc.ResumeCommand, discard: landlordrpc.DiscardCommand, join: landlordattack.TableJoinGameCommand,
	}, entry)
	if route.id != "" {
		landlord.tableID, landlord.tableService, landlord.tableNode, landlord.roomID = route.id, route.service, entry.node, entry.roomID
	}
	if err != nil {
		return nil, err
	}
	snapshot, err := landlordSnapshot(value)
	if err != nil {
		return nil, err
	}
	if table.ID(snapshot.TableId) != route.id {
		return nil, errInvalidBackendReply
	}
	snapshot.RoomId = landlord.roomID
	return snapshot, nil
}

func (landlord *comLandlord) callTable(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	identity := landlord.deps.Identity()
	if err := identity.RequireLogin(); err != nil {
		return nil, err
	}
	if !landlord.Entered() {
		return nil, errEnterRequired
	}
	return landlord.deps.Call(self, landlord.tableNode, landlord.tableService, command, append([]any{identity.UserID, identity.LoginID}, args...)...)
}

func (landlord *comLandlord) ReadyTable(self gsr.CommandContext) error {
	value, err := landlord.callTable(self, landlordattack.TableReadyCommand)
	return actionResult(value, err)
}

func (landlord *comLandlord) onPlay(self gsr.CommandContext, reply protocol.Context, request *demopb.LandlordPlayRequest) error {
	cards := make([]any, len(request.Cards))
	for i, c := range request.Cards {
		cards[i] = c
	}
	value, err := landlord.callTable(self, landlordattack.TablePlayCommand, request.Turn, cards)
	return replyActionAck(reply, actionResult(value, err))
}

func (landlord *comLandlord) onTrustee(self gsr.CommandContext, reply protocol.Context, request *demopb.LandlordTrusteeRequest) error {
	value, err := landlord.callTable(self, landlordattack.TableTrusteeCommand, request.Enabled)
	return replyActionAck(reply, actionResult(value, err))
}

func (landlord *comLandlord) TableSnapshot(self gsr.CommandContext) (*demopb.TableSnapshot, error) {
	value, err := landlord.callTable(self, landlordattack.TableSnapshotCommand)
	if err != nil {
		return nil, err
	}
	snapshot, err := landlordSnapshot(value)
	if err != nil || table.ID(snapshot.TableId) != landlord.tableID {
		return nil, errInvalidBackendReply
	}
	snapshot.RoomId = landlord.roomID
	return snapshot, nil
}

func (landlord *comLandlord) LeaveTable(self gsr.CommandContext) error {
	value, err := landlord.callTable(self, landlordattack.TableLeaveCommand)
	if err := leaveTableResult(value, err); err != nil {
		return err
	}
	landlord.ClearTableRoute()
	return nil
}

func landlordSnapshot(value any) (*demopb.TableSnapshot, error) {
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errInvalidBackendReply
	}
	header, _ := tableSnapshotFields(fields, "landlord")
	if raw, exists := header["players"]; exists {
		players, ok := raw.([]any)
		if !ok {
			return nil, errInvalidBackendReply
		}
		members := make([]any, 0, len(players))
		for _, rawPlayer := range players {
			player, ok := rawPlayer.(map[string]any)
			if !ok {
				return nil, errInvalidBackendReply
			}
			members = append(members, map[string]any{
				"user_id": player["user_id"], "seat": player["seat"], "ready": player["ready"],
				"landlord": map[string]any{
					"remaining": player["remaining"], "call_choice": player["call_choice"],
					"rob_choice": player["rob_choice"], "trustee": player["trustee"],
				},
			})
		}
		header["players"] = members
	}
	snapshot := &demopb.TableSnapshot{}
	if err := clientMessage(header, snapshot); err != nil {
		return nil, err
	}
	if snapshot.TableId == "" {
		return nil, errInvalidBackendReply
	}
	return snapshot, nil
}

func (landlord *comLandlord) onCall(self gsr.CommandContext, reply protocol.Context, request *demopb.LandlordCallRequest) error {
	value, err := landlord.callTable(self, landlordattack.TableBidCommand, request.Turn, request.Yes)
	return replyActionAck(reply, actionResult(value, err))
}

func (landlord *comLandlord) onRob(self gsr.CommandContext, reply protocol.Context, request *demopb.LandlordRobRequest) error {
	value, err := landlord.callTable(self, landlordattack.TableRobCommand, request.Turn, request.Yes)
	return replyActionAck(reply, actionResult(value, err))
}

// ProtocolHandlers 返回本游戏的客户端协议入口。
func (landlord *comLandlord) ProtocolHandlers() map[uint32]any {
	return map[uint32]any{
		uint32(demopb.MsgId_C2S_LANDLORD_CALL):    landlord.onCall,
		uint32(demopb.MsgId_C2S_LANDLORD_ROB):     landlord.onRob,
		uint32(demopb.MsgId_C2S_LANDLORD_PLAY):    landlord.onPlay,
		uint32(demopb.MsgId_C2S_LANDLORD_TRUSTEE): landlord.onTrustee,
	}
}

// CommandHandlers 返回本游戏的节点推送入口。
func (landlord *comLandlord) CommandHandlers() map[runtime.CommandID]any {
	return map[runtime.CommandID]any{
		landlordSeatPushCommand:       landlord.handleSeatPush,
		landlordReadyPushCommand:      landlord.handleReadyPush,
		landlordDealPushCommand:       landlord.handleDealPush,
		landlordBidPushCommand:        landlord.handleBidPush,
		landlordPlayPushCommand:       landlord.handlePlayPush,
		landlordSettlementPushCommand: landlord.handleSettlementPush,
		landlordTrusteePushCommand:    landlord.handleTrusteePush,
		landlordTurnPushCommand:       landlord.handleTurnPush,
	}
}

// Disconnect 尽力离开并清空路由；失败由所属 Agent 记录，组件不关闭连接。
func (landlord *comLandlord) Disconnect(self gsr.ServiceContext) error {
	defer landlord.ClearTableRoute()
	if !landlord.Entered() {
		return nil
	}
	identity := landlord.deps.Identity()
	_, err := landlord.deps.Call(self, landlord.tableNode, landlord.tableService, landlordattack.TableLeaveCommand, identity.UserID, identity.LoginID)
	return err
}
