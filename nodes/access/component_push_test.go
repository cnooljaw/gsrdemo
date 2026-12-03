package main

import (
	"errors"
	"maps"
	"testing"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

// TestGamePushCommands 保护推送命令独立分发，按登录和桌号过滤迟到事件，并拒绝缺失玩法字段的当前事件。
func TestGamePushCommands(t *testing.T) {
	for _, test := range []struct {
		name          string
		command       runtime.CommandID
		response      demopb.MsgId
		landlord      bool
		payload       map[string]any
		requiredField string
	}{
		{name: "mole snapshot", command: accessagent.MoleSnapshotPushCommand, response: demopb.MsgId_S2C_SNAPSHOT_PUSH, payload: map[string]any{"table_id": "mole-room"}},
		{name: "mole balance correction", command: accessagent.MoleBalanceCorrectionPushCommand, response: demopb.MsgId_S2C_BALANCE_PUSH, requiredField: "table_id", payload: map[string]any{"table_id": "mole-room", "balance": int64(900), "available": int64(900), "revision": uint64(2)}},
		{name: "landlord play", command: accessagent.LandlordPlayPushCommand, response: demopb.MsgId_S2C_LANDLORD_PLAY_PUSH, landlord: true, requiredField: "user_id", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "user_id": uint64(7)}},
		{name: "landlord seat", command: accessagent.LandlordSeatPushCommand, response: demopb.MsgId_S2C_LANDLORD_SEAT_PUSH, landlord: true, requiredField: "user_id", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "user_id": uint64(7)}},
		{name: "landlord ready", command: accessagent.LandlordReadyPushCommand, response: demopb.MsgId_S2C_LANDLORD_READY_PUSH, landlord: true, requiredField: "user_id", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "user_id": uint64(7)}},
		{name: "landlord deal", command: accessagent.LandlordDealPushCommand, response: demopb.MsgId_S2C_LANDLORD_DEAL_PUSH, landlord: true, requiredField: "hand", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "hand": []any{int64(1), int64(2), int64(3), int64(4), int64(5), int64(6), int64(7), int64(8), int64(9), int64(10), int64(11), int64(12), int64(13), int64(17), int64(18), int64(19), int64(20)}}},
		{name: "landlord bid", command: accessagent.LandlordBidPushCommand, response: demopb.MsgId_S2C_LANDLORD_BID_PUSH, landlord: true, requiredField: "user_id", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "user_id": uint64(7)}},
		{name: "landlord settlement", command: accessagent.LandlordSettlementPushCommand, response: demopb.MsgId_S2C_LANDLORD_SETTLEMENT_PUSH, landlord: true, requiredField: "settlement", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "settlement": map[string]any{"operation_id": "round", "status": "committed"}}},
		{name: "landlord trustee", command: accessagent.LandlordTrusteePushCommand, response: demopb.MsgId_S2C_LANDLORD_TRUSTEE_PUSH, landlord: true, requiredField: "user_id", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "user_id": uint64(7), "trustee": true}},
		{name: "landlord turn", command: accessagent.LandlordTurnPushCommand, response: demopb.MsgId_S2C_LANDLORD_TURN_PUSH, landlord: true, requiredField: "turn", payload: map[string]any{"table_id": "landlord-room", "revision": uint64(1), "turn": uint64(1)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := agentIdentity{UserID: 7, LoginID: "current-login"}
			pushes := 0
			deps := componentDependencies{Identity: func() agentIdentity { return identity }, Push: func(id uint32, _ proto.Message) error {
				pushes++
				if id != uint32(test.response) {
					t.Fatalf("错误客户端推送编号: %d", id)
				}
				return nil
			}}
			mole, landlord := newComMole(deps), newComLandlord(deps)
			mole.tableID, landlord.tableID, landlord.tableService = "mole-room", "landlord-room", "landlord-service"
			var component gameComponent = mole
			if test.landlord {
				component = landlord
			}
			handler, ok := component.CommandHandlers()[test.command].(func(gsr.CommandContext, string, map[string]any) error)
			if !ok {
				t.Fatalf("命令 %d 未直接绑定推送处理方法", test.command)
			}
			if err := handler(nil, "old-login", nil); err != nil {
				t.Fatal(err)
			}
			identity.UserID = 0
			if err := handler(nil, identity.LoginID, nil); err != nil {
				t.Fatal(err)
			}
			identity.UserID = 7
			mole.tableID, landlord.tableID, landlord.tableService = "", "", ""
			if err := handler(nil, identity.LoginID, nil); err != nil {
				t.Fatal(err)
			}
			mole.tableID, landlord.tableID, landlord.tableService = "mole-room", "landlord-room", "landlord-service"
			if _, hasTableID := test.payload["table_id"]; hasTableID {
				previous := maps.Clone(test.payload)
				previous["table_id"] = "previous-room"
				if err := handler(nil, identity.LoginID, previous); err != nil {
					t.Fatal(err)
				}
			}
			if pushes != 0 {
				t.Fatalf("陈旧或无效路由推送未被忽略: %d", pushes)
			}
			if err := handler(nil, identity.LoginID, test.payload); err != nil {
				t.Fatal(err)
			}
			if pushes != 1 {
				t.Fatalf("当前推送次数: %d", pushes)
			}
			if err := handler(nil, identity.LoginID, nil); !errors.Is(err, errInvalidBackendReply) {
				t.Fatalf("未拒绝损坏响应: %v", err)
			}
			if test.requiredField != "" {
				incomplete := maps.Clone(test.payload)
				delete(incomplete, test.requiredField)
				if err := handler(nil, identity.LoginID, incomplete); !errors.Is(err, errInvalidBackendReply) || pushes != 1 {
					t.Fatalf("缺少 %s 的事件被接纳：err=%v pushes=%d", test.requiredField, err, pushes)
				}
			}
		})
	}
}
