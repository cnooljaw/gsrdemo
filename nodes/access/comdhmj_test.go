package main

import (
	"errors"
	"reflect"
	"testing"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	dhmjrpc "github.com/cnooljaw/gsrdemo/common/rpc/dhmj"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

// TestDhmjComponentLifecycle 保护定海麻将请求使用当前连接身份，恢复快照只包含本人暗手，确认离开才清路由。
func TestDhmjComponentLifecycle(t *testing.T) {
	identity := agentIdentity{UserID: 7, LoginID: "current", AccessNode: "access-01", AgentName: "agent-7"}
	snapshot := map[string]any{
		"table_id": "dhmj-1", "seat": int64(1), "phase": "playing",
		"dealer_seat": int64(0), "remaining": int64(0),
		"players": []any{
			map[string]any{"user_id": uint64(5), "seat": int64(0)},
			map[string]any{"user_id": uint64(7), "seat": int64(1), "ready": true},
		},
		"hand": []any{int64(1), int64(3)}, "discards": []any{[]any{int64(4)}, []any{}, []any{}, []any{}},
		"other_hands": []any{[]any{int64(9)}},
		"seat_tiles": []any{
			map[string]any{
				"flowers": []any{int64(0x41)},
				"melds": []any{map[string]any{
					"kind": "added_kong", "source_seat": int64(2), "tiles": []any{int64(7), int64(7), int64(7), int64(7)},
				}},
			},
			map[string]any{}, map[string]any{}, map[string]any{},
		},
	}
	var calls []runtime.CommandID
	leaveOK := false
	game := newComDhmj(componentDependencies{
		Identity: func() agentIdentity { return identity },
		Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, cmd runtime.CommandID, args ...any) (any, error) {
			want := []any{identity.UserID, identity.LoginID}
			destination := cluster.ServiceName("dhmj-table-dhmj-1")
			if service == dhmjrpc.ServiceName && cmd == dhmjrpc.ResolveCommand {
				destination = dhmjrpc.ServiceName
			} else if cmd == dhmjattack.TableJoinGameCommand {
				if len(args) != 7 || args[5] == "" {
					t.Fatalf("没有传游戏占用：%v", args)
				}
				want = append(want, string(identity.AccessNode), string(identity.AgentName), "seat-dhmj", args[5], false)
			}
			if node != "dhmj" || service != destination || !reflect.DeepEqual(args, want) {
				t.Fatalf("错误麻将路由：%s/%s/%d %v", node, service, cmd, args)
			}
			calls = append(calls, cmd)
			if service == dhmjrpc.ServiceName {
				return map[string]any{"table_id": "dhmj-1", "service_name": "dhmj-table-dhmj-1", "membership": "seat-dhmj"}, nil
			}
			switch cmd {
			case dhmjattack.TableJoinGameCommand, dhmjattack.TableSnapshotCommand:
				return snapshot, nil
			case dhmjattack.TableReadyCommand:
				return true, nil
			case dhmjattack.TableLeaveCommand:
				return leaveOK, nil
			default:
				t.Fatalf("意外麻将命令：%d", cmd)
				return nil, nil
			}
		},
	})

	agent := &agent{games: []gameComponent{game}, call: fixtureClaimCall}
	handlers := agent.protocolHandlers()
	enter := &demopb.EnterTableRequest{Game: "dhmj"}
	if _, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_ENTER_TABLE, enter); !errors.Is(err, errLoginRequired) {
		t.Fatalf("未登录可以入桌：%v", err)
	}
	agent.session.userID = identity.UserID
	if _, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "unknown"}); !errors.Is(err, errTableGameUnavailable) {
		t.Fatalf("未知游戏未拒绝：%v", err)
	}
	if _, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_READY_TABLE, nil); !errors.Is(err, errEnterRequired) {
		t.Fatalf("没有桌路由可以准备：%v", err)
	}
	for _, step := range []struct {
		request, response demopb.MsgId
	}{
		{demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE},
		{demopb.MsgId_C2S_READY_TABLE, demopb.MsgId_S2C_ACTION_ACK},
		{demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT},
	} {
		var request proto.Message
		if step.request == demopb.MsgId_C2S_ENTER_TABLE {
			request = enter
		}
		response, err := requestWithHandlers(t, handlers, step.request, request)
		if err != nil || response.MsgId != uint32(step.response) || !game.Entered() {
			t.Fatalf("麻将请求 %s：%v %v", step.request, response, err)
		}
		if step.request == demopb.MsgId_C2S_GET_TABLE_SNAPSHOT {
			var body demopb.GetTableSnapshotResponse
			if err := proto.Unmarshal(response.Payload, &body); err != nil {
				t.Fatal(err)
			}
			header := body.GetSnapshot()
			got := header.GetDhmj()
			if got.DealerSeat == nil || got.GetDealerSeat() != 0 || got.Remaining == nil || got.GetRemaining() != 0 {
				t.Fatalf("庄家座位或零张余牌在转换时丢失：%v", got)
			}
			if header.GetTableId() != "dhmj-1" || header.GetSeat() != 1 || header.GetPhase() != "playing" || !reflect.DeepEqual(got.GetHand(), []int64{1, 3}) ||
				len(got.GetDiscards()) != 4 || !reflect.DeepEqual(got.GetDiscards()[0].GetTiles(), []int64{4}) {
				t.Fatalf("快照内容错误：%v", got)
			}
			areas := got.GetSeatTiles()
			if len(areas) != 4 || !reflect.DeepEqual(areas[0].GetFlowers(), []int64{0x41}) || len(areas[0].GetMelds()) != 1 {
				t.Fatalf("快照未转出公开花牌与副露：%v", areas)
			}
			meld := areas[0].GetMelds()[0]
			if meld.GetKind() != "added_kong" || meld.GetSourceSeat() != 2 || !reflect.DeepEqual(meld.GetTiles(), []int64{7, 7, 7, 7}) {
				t.Fatalf("快照副露字段错误：%v", meld)
			}
		}
	}
	if _, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_LEAVE_TABLE, nil); !errors.Is(err, errInvalidBackendReply) || !game.Entered() {
		t.Fatalf("未确认离开时丢失路由：%v", err)
	}
	leaveOK = true
	response, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_LEAVE_TABLE, nil)
	if err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ACTION_ACK) || game.Entered() {
		t.Fatalf("确认离开后没有清理路由：%v %v", response, err)
	}
	if want := []runtime.CommandID{dhmjrpc.ResolveCommand, dhmjattack.TableJoinGameCommand, dhmjattack.TableReadyCommand, dhmjattack.TableSnapshotCommand, dhmjattack.TableLeaveCommand, dhmjattack.TableLeaveCommand}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("麻将调用链错误：%v", calls)
	}
}

// TestDhmjUnconfirmedEntryDisconnects 保护进桌超时后按已解析的牌桌地址和原登录清理。
func TestDhmjUnconfirmedEntryDisconnects(t *testing.T) {
	calls := 0
	game := newComDhmj(componentDependencies{
		Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "original"} },
		Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, cmd runtime.CommandID, args ...any) (any, error) {
			calls++
			if service == dhmjrpc.ServiceName && cmd == dhmjrpc.ResolveCommand {
				return map[string]any{"table_id": "dhmj-1", "service_name": "dhmj-table-dhmj-1", "membership": "seat-dhmj"}, nil
			}
			if service == "dhmj-table-dhmj-1" && cmd == dhmjattack.TableJoinGameCommand {
				return nil, runtime.ErrCallTimeout
			}
			if node != "dhmj" || service != "dhmj-table-dhmj-1" || cmd != dhmjattack.TableLeaveCommand ||
				!reflect.DeepEqual(args, []any{uint64(7), "original"}) {
				t.Fatalf("断线没有按原身份清理：%d %v", cmd, args)
			}
			return true, nil
		},
	})
	agent := &agent{games: []gameComponent{game}, session: agentSession{userID: 7}, call: fixtureClaimCall}
	_, err := requestWithHandlers(t, agent.protocolHandlers(), demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"})
	var unknown *unknownEnterError
	if !errors.As(err, &unknown) {
		t.Fatalf("未走未知进桌结果的关闭策略：%v", err)
	}
	for range 2 {
		if err := game.Disconnect(nil); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 || game.Entered() {
		t.Fatalf("断线清理未收口：calls=%d entered=%v", calls, game.Entered())
	}
}

// TestDhmjReentersAfterSeatExpires 保护只有本人原座过期时重新选桌，原桌仍保留其他成员。
func TestDhmjReentersAfterSeatExpires(t *testing.T) {
	resolved, joined := 0, 0
	game := newComDhmj(componentDependencies{
		Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} },
		Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, cmd runtime.CommandID, args ...any) (any, error) {
			switch {
			case node == dhmjNode && service == dhmjrpc.ServiceName && cmd == dhmjrpc.ResolveCommand:
				resolved++
				if resolved == 1 {
					return map[string]any{"table_id": "old", "service_name": "old-table", "membership": "old-seat"}, nil
				}
				return map[string]any{"table_id": "new", "service_name": "new-table", "membership": "new-seat"}, nil
			case node == dhmjNode && service == "old-table" && cmd == dhmjattack.TableJoinGameCommand && len(args) == 7 && args[4] == "old-seat":
				joined++
				return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.seat_expired", "原座已经回收")
			case node == dhmjNode && service == "new-table" && cmd == dhmjattack.TableJoinGameCommand && len(args) == 7 && args[4] == "new-seat":
				joined++
				return map[string]any{"table_id": "new", "phase": "waiting", "seat": int64(0), "players": []any{
					map[string]any{"user_id": uint64(7), "seat": int64(0)},
				}}, nil
			default:
				t.Fatalf("原座过期时收到意外命令：%s/%s/%d %v", node, service, cmd, args)
				return nil, nil
			}
		},
	})
	reply, err := componentRequest(t, game, demopb.MsgId_C2S_ENTER_TABLE)
	if err != nil || reply.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) ||
		resolved != 2 || joined != 2 || game.tableID != "new" || game.tableService != "new-table" {
		t.Fatalf("原座过期后未进入新桌：%v %v，Resolve=%d Join=%d", reply, err, resolved, joined)
	}
}
