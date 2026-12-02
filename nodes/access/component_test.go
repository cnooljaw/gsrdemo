package main

import (
	"errors"
	"math"
	"testing"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/protocol"
	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	molerpc "github.com/cnooljaw/gsrdemo/common/rpc/mole"
	"github.com/cnooljaw/gsrdemo/common/rpc/moleentry"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

// TestAgentRequiresLoginBeforeGame 保护未登录连接不能调用任何游戏入口，不触发下游请求。
func TestAgentRequiresLoginBeforeGame(t *testing.T) {
	deps := componentDependencies{Identity: func() agentIdentity { return agentIdentity{} }}
	mole, landlord := newComMole(deps), newComLandlord(deps)
	agent := &agent{games: []gameComponent{mole, landlord}}
	calls := []func() error{
		func() error {
			return agent.onEnterTable(nil, protocol.Context{}, &demopb.EnterTableRequest{Game: "mole"})
		},
		func() error { return mole.onHit(nil, protocol.Context{}, &demopb.HitRequest{}) },
		func() error {
			return agent.onEnterTable(nil, protocol.Context{}, &demopb.EnterTableRequest{Game: "landlord"})
		},
		func() error { return agent.onReadyTable(nil, protocol.Context{}, &demopb.ReadyTableRequest{}) },
		func() error { return landlord.onCall(nil, protocol.Context{}, &demopb.LandlordCallRequest{}) },
		func() error { return landlord.onRob(nil, protocol.Context{}, &demopb.LandlordRobRequest{}) },
		func() error { return landlord.onPlay(nil, protocol.Context{}, &demopb.LandlordPlayRequest{}) },
		func() error {
			return agent.onGetTableSnapshot(nil, protocol.Context{}, &demopb.GetTableSnapshotRequest{})
		},
		func() error { return agent.onLeaveTable(nil, protocol.Context{}, &demopb.LeaveTableRequest{}) },
	}
	for index, call := range calls {
		if err := call(); !errors.Is(err, errLoginRequired) {
			t.Fatalf("入口 %d: %v", index, err)
		}
	}
}

// TestMoleLeaveRequiresConfirmation 保护只有 Leave 明确返回 true 才清路由，拒绝和未知结果保留原路由供清理。
func TestMoleLeaveRequiresConfirmation(t *testing.T) {
	for _, test := range []struct {
		name  string
		value any
		err   error
		want  error
	}{
		{name: "confirmed", value: true},
		{name: "not confirmed", value: false, want: errInvalidBackendReply},
		{name: "invalid type", value: "true", want: errInvalidBackendReply},
		{name: "unknown outcome", err: runtime.ErrCallTimeout, want: runtime.ErrCallTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			mole := newComMole(componentDependencies{
				Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} },
				Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
					if node != "mole" || service != moleentry.ServiceName || command != moleentry.MoleLeaveGameCommand ||
						len(args) != 3 || args[0] != uint64(7) || args[1] != "current" || args[2] != "claim" {
						t.Fatalf("离开请求未使用当前路由和身份: %s/%s/%d %v", node, service, command, args)
					}
					return test.value, test.err
				},
			})
			mole.tableID, mole.claimID = "attack", "claim"
			response, err := componentRequest(t, mole, demopb.MsgId_C2S_LEAVE_TABLE)
			if !errors.Is(err, test.want) || mole.Entered() != (test.want != nil) {
				t.Fatalf("离开确认错误: entered=%v err=%v want=%v", mole.Entered(), err, test.want)
			}
			if test.want == nil {
				if response.MsgId != uint32(demopb.MsgId_S2C_ACTION_ACK) || response.RequestId != 1 || len(response.Payload) != 0 {
					t.Fatalf("未返回离开确认: %v", response)
				}
			} else if response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
				t.Fatalf("未确认离开却返回成功: %v", response)
			}
		})
	}
}

// TestLandlordEnterDiscardsMissingTableByID 保护已消失牌桌按桌 ID 清理，重选后使用新地址入桌。
func TestLandlordEnterDiscardsMissingTableByID(t *testing.T) {
	steps := []struct {
		service cluster.ServiceName
		command runtime.CommandID
		result  any
		err     error
	}{
		{landlordrpc.ServiceName, landlordrpc.ResolveCommand, map[string]any{"table_id": "table-a", "service_name": "service-a", "membership": "seat-a"}, nil},
		{"service-a", landlordattack.TableJoinGameCommand, nil, runtime.ErrServiceNotFound},
		{landlordrpc.ServiceName, landlordrpc.DiscardCommand, nil, nil},
		{landlordrpc.ServiceName, landlordrpc.ResolveCommand, map[string]any{"table_id": "table-b", "service_name": "service-b", "membership": "seat-b"}, nil},
		{"service-b", landlordattack.TableJoinGameCommand, map[string]any{"table_id": "table-b"}, nil},
	}
	calls := 0
	game := newComLandlord(componentDependencies{
		Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} },
		Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
			if calls >= len(steps) {
				t.Fatalf("意外调用 %s/%s/%d", node, service, command)
			}
			step := steps[calls]
			calls++
			if node != "landlord" || service != step.service || command != step.command {
				t.Fatalf("第 %d 次调用寻址错误：%s/%s/%d", calls, node, service, command)
			}
			if command == landlordrpc.DiscardCommand && service == landlordrpc.ServiceName && (len(args) != 1 || args[0] != "table-a") {
				t.Fatalf("清理目录应按旧桌 ID：%v", args)
			}
			return step.result, step.err
		},
	})
	response, err := componentRequest(t, game, demopb.MsgId_C2S_ENTER_TABLE)
	if err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) || calls != len(steps) ||
		game.tableID != "table-b" || game.tableService != "service-b" {
		t.Fatalf("未成功切到新桌：%v %v，调用次数 %d", response, err, calls)
	}
}

// TestLeaveAllowsGameSwitchOnlyAfterConfirmation 保护离桌未确认时保留连接路由；地鼠须等明确释放回执。
func TestLeaveAllowsGameSwitchOnlyAfterConfirmation(t *testing.T) {
	for _, test := range []struct {
		game, next string
		service    cluster.ServiceName
		command    runtime.CommandID
	}{
		{"mole", "landlord", moleentry.ServiceName, moleentry.MoleLeaveGameCommand},
		{"landlord", "dhmj", "old-table-service", landlordattack.TableLeaveCommand},
		{"dhmj", "mole", "old-table-service", dhmjattack.TableLeaveCommand},
	} {
		t.Run(test.game, func(t *testing.T) {
			var callErr error
			calls := 0
			agent := &agent{session: agentSession{userID: 7, loginID: "current"}, call: fixtureClaimCall}
			deps := componentDependencies{
				Identity: agent.session.snapshot,
				Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, cmd runtime.CommandID, args ...any) (any, error) {
					if string(node) != test.game || service != test.service || cmd != test.command ||
						len(args) < 2 || args[0] != uint64(7) || args[1] != "current" ||
						(test.game == "mole" && (len(args) != 3 || args[2] != "claim")) {
						t.Fatalf("离桌未使用原路由和当前登录：%s/%s/%d %v", node, service, cmd, args)
					}
					calls++
					return true, callErr
				},
			}
			mole := newComMole(deps)
			mole.tableID, mole.claimID = "old-table", "claim"
			landlord := newComLandlord(deps)
			landlord.tableID, landlord.tableService, landlord.tableNode = "old-table", "old-table-service", "landlord"
			dhmj := newComDhmj(deps)
			dhmj.tableID, dhmj.tableService = "old-table", "old-table-service"
			game := map[string]gameComponent{"mole": mole, "landlord": landlord, "dhmj": dhmj}[test.game]
			next := &fixtureGame{name: test.next}
			agent.games = []gameComponent{game, next}
			handlers := agent.protocolHandlers()
			enter := &demopb.EnterTableRequest{Game: test.next}
			for _, failure := range []error{
				runtime.ErrCallTimeout,
				errors.New("连接中断"),
				runtime.NewStatusError(runtime.ErrorClassDomain, runtime.ErrorCode(test.game+".stale_login"), "当前登录无效"),
			} {
				callErr = failure
				response, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_LEAVE_TABLE, nil)
				blocked, enterErr := requestWithHandlers(t, handlers, demopb.MsgId_C2S_ENTER_TABLE, enter)
				var entry demopb.EnterTableResponse
				if enterErr != nil || blocked.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) || proto.Unmarshal(blocked.Payload, &entry) != nil || entry.GetResumeGame() != test.game {
					t.Fatalf("离桌未确认后应提示原游戏：%v %v", blocked, enterErr)
				}
				if !errors.Is(err, failure) || !game.Entered() ||
					next.Entered() || response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
					t.Fatalf("离桌未确认却解除互斥：%v %v", response, err)
				}
			}
			callErr = runtime.ErrServiceNotFound
			if test.game == "mole" {
				callErr = nil
			}
			response, err := requestWithHandlers(t, handlers, demopb.MsgId_C2S_LEAVE_TABLE, nil)
			if err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ACTION_ACK) || response.RequestId != 1 ||
				game.Entered() || calls != 4 {
				t.Fatalf("原服务已消失却未确认离桌：%v %v，调用次数 %d", response, err, calls)
			}
			response, err = requestWithHandlers(t, handlers, demopb.MsgId_C2S_ENTER_TABLE, enter)
			if err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) || !next.Entered() {
				t.Fatalf("离桌后无法进入另一游戏：%v %v", response, err)
			}
		})
	}
}

// TestGameSnapshotRepliesMatchCurrentRoute 保护主动快照拒绝其他组/桌的回包，匹配路由时正常返回。
func TestGameSnapshotRepliesMatchCurrentRoute(t *testing.T) {
	for _, gameName := range []string{"mole", "landlord"} {
		t.Run(gameName, func(t *testing.T) {
			for _, route := range []string{"other-room", "current-room"} {
				t.Run(route, func(t *testing.T) {
					deps := componentDependencies{
						Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} },
						Call: func(_ gsr.ServiceContext, _ cluster.NodeID, service cluster.ServiceName, _ runtime.CommandID, args ...any) (any, error) {
							expectedService := cluster.ServiceName("current-service")
							if gameName == "mole" {
								expectedService = molerpc.ServiceName
								if len(args) != 3 || args[2] != "current-room" {
									t.Fatalf("逻辑组参数错误: %v", args)
								}
							}
							if service != expectedService || len(args) < 2 || args[0] != uint64(7) || args[1] != "current" {
								t.Fatalf("请求未使用当前路由和身份: %s %v", service, args)
							}
							return map[string]any{"table_id": route}, nil
						},
					}
					mole, landlord := newComMole(deps), newComLandlord(deps)
					mole.tableID, landlord.tableID, landlord.tableService = "current-room", "current-room", "current-service"
					landlord.tableNode = "landlord"
					var game gameComponent = landlord
					if gameName == "mole" {
						game = mole
					}
					response, err := componentRequest(t, game, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT)
					if route == "other-room" {
						if !errors.Is(err, errInvalidBackendReply) || response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
							t.Fatalf("其他房间快照未被拒绝: %v %v", response, err)
						}
					} else if err != nil || response.MsgId != uint32(demopb.MsgId_S2C_GET_TABLE_SNAPSHOT) || response.RequestId != 1 {
						t.Fatalf("当前房间快照未正常返回: %v %v", response, err)
					}
					if mole.tableID != "current-room" || landlord.tableID != "current-room" || landlord.tableService != "current-service" {
						t.Fatal("回包替换了当前路由")
					}
				})
			}
		})
	}
}

// TestLandlordActionsRequireConfirmation 保护桌内操作只有明确成功才能返回成功响应。
func TestLandlordActionsRequireConfirmation(t *testing.T) {
	for _, id := range []demopb.MsgId{demopb.MsgId_C2S_READY_TABLE, demopb.MsgId_C2S_LANDLORD_PLAY, demopb.MsgId_C2S_LANDLORD_CALL, demopb.MsgId_C2S_LANDLORD_ROB, demopb.MsgId_C2S_LANDLORD_TRUSTEE, demopb.MsgId_C2S_LEAVE_TABLE} {
		for _, value := range []any{true, false, "invalid"} {
			landlord := newComLandlord(componentDependencies{
				Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} },
				Call: func(_ gsr.ServiceContext, _ cluster.NodeID, service cluster.ServiceName, _ runtime.CommandID, args ...any) (any, error) {
					if service != "current-service" || args[0] != uint64(7) || args[1] != "current" {
						t.Fatalf("错误身份或房间: %s %v", service, args)
					}
					return value, nil
				},
			})
			landlord.tableID, landlord.tableService, landlord.tableNode = "current-room", "current-service", "landlord"
			response, err := componentRequest(t, landlord, id)
			if value == true {
				if err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ACTION_ACK) || response.RequestId != 1 || len(response.Payload) != 0 {
					t.Fatalf("已确认动作没有成功响应: %v %v", response, err)
				}
			} else if !errors.Is(err, errInvalidBackendReply) {
				t.Fatalf("未确认动作返回成功: %v %v", response, err)
			}
		}
	}
}

// componentRequest 通过真实协议分发器调用组件，并读取唯一的成功或错误响应。
func componentRequest(t *testing.T, game gameComponent, id demopb.MsgId) (*commonv1.Envelope, error) {
	t.Helper()
	handlers := game.ProtocolHandlers()
	var request proto.Message
	switch id {
	case demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_C2S_READY_TABLE, demopb.MsgId_C2S_LEAVE_TABLE, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT:
		agent := &agent{games: []gameComponent{game}, session: agentSession{userID: 7}, call: fixtureClaimCall}
		handlers = agent.protocolHandlers()
		if id == demopb.MsgId_C2S_ENTER_TABLE {
			request = &demopb.EnterTableRequest{Game: game.Name()}
		}
	}
	return requestWithHandlers(t, handlers, id, request)
}

func fixtureClaimCall(_ gsr.ServiceContext, node cluster.NodeID, name cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
	if node == "online" && name == onlinerpc.ServiceName && command == onlinerpc.ClaimGameCommand && len(args) == 5 {
		return map[string]any{"game": args[2], "game_node": args[3], "claim_id": args[4]}, nil
	}
	return nil, runtime.ErrUnknownCommand
}

func requestWithHandlers(t *testing.T, handlers map[uint32]any, id demopb.MsgId, request proto.Message) (*commonv1.Envelope, error) {
	t.Helper()
	registry, err := protocol.NewRegistry(demopb.MessageCatalogDemoV1Game)
	if err != nil {
		t.Fatal(err)
	}
	client := &accessPushClient{frames: make(chan []byte, 1)}
	dispatcher := protocol.MustDispatcher[gsr.CommandContext](registry, client, handlers)
	payload, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := proto.Marshal(&commonv1.Envelope{MsgId: uint32(id), RequestId: 1, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	handleErr := dispatcher.HandleFrame(nil, frame)
	if len(client.frames) != 1 {
		t.Fatalf("需要唯一响应: frames=%d err=%v", len(client.frames), handleErr)
	}
	var response commonv1.Envelope
	if err := proto.Unmarshal(<-client.frames, &response); err != nil {
		t.Fatal(err)
	}
	return &response, handleErr
}

// TestAgentBalanceConversionKeepsInt64 保护协议转换保留超过 JS 安全整数范围的余额，不经过 float64。
func TestAgentBalanceConversionKeepsInt64(t *testing.T) {
	balance, err := clientBalance(map[string]any{
		"balance": int64(math.MaxInt64), "available": int64(7), "revision": uint64(8),
	})
	if err != nil || balance.Balance != math.MaxInt64 || balance.Available != 7 || balance.Revision != 8 {
		t.Fatalf("balance=%v err=%v", balance, err)
	}
	if _, err := clientBalance(map[string]any{"balance": float64(10)}); !errors.Is(err, errInvalidBackendReply) {
		t.Fatalf("不允许浮点金额: %v", err)
	}
	confirmed, err := clientBalance(map[string]any{"balance": int64(10), "available": int64(10), "revision": uint64(1), "confirmed_balance": int64(20), "version": uint64(math.MaxUint64)})
	if err != nil || confirmed.GetConfirmed().GetAmount() != 20 || confirmed.GetConfirmed().GetVersion() != math.MaxUint64 {
		t.Fatalf("确认金额与版本必须成对保留: %v %v", confirmed, err)
	}
}

// TestAgentBalanceRejectsIncompleteReplies 保护缺少可用余额、修订号或确认字段不成对时不向客户端伪造默认值。
func TestAgentBalanceRejectsIncompleteReplies(t *testing.T) {
	for name, value := range map[string]map[string]any{
		"missing_available":         {"balance": int64(10), "revision": uint64(1)},
		"missing_revision":          {"balance": int64(10), "available": int64(10)},
		"wrong_available_type":      {"balance": int64(10), "available": uint64(10), "revision": uint64(1)},
		"wrong_revision_type":       {"balance": int64(10), "available": int64(10), "revision": int64(1)},
		"zero_revision":             {"balance": int64(10), "available": int64(10), "revision": uint64(0)},
		"negative_balance":          {"balance": int64(-1), "available": int64(0), "revision": uint64(1)},
		"negative_available":        {"balance": int64(10), "available": int64(-1), "revision": uint64(1)},
		"missing_confirmed_version": {"balance": int64(10), "available": int64(10), "revision": uint64(1), "confirmed_balance": int64(10)},
		"missing_confirmed_amount":  {"balance": int64(10), "available": int64(10), "revision": uint64(1), "version": uint64(1)},
		"negative_confirmed_amount": {"balance": int64(10), "available": int64(10), "revision": uint64(1), "confirmed_balance": int64(-1), "version": uint64(1)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := clientBalance(value); !errors.Is(err, errInvalidBackendReply) {
				t.Fatalf("不完整余额未被拒绝: %v", err)
			}
		})
	}
	if _, err := clientBalance(map[string]any{"balance": int64(0), "available": int64(0), "revision": uint64(1)}); err != nil {
		t.Fatalf("零余额应当有效: %v", err)
	}
}

// TestGameReadsCurrentIdentity 保护组件不缓存构造时身份，登录和身份清理立即生效，RPC 使用当前 UserID/LoginID。
func TestGameReadsCurrentIdentity(t *testing.T) {
	for _, name := range []string{"mole", "landlord"} {
		t.Run(name, func(t *testing.T) {
			current := agentIdentity{}
			calls := 0
			deps := componentDependencies{Identity: func() agentIdentity { return current }, Call: func(_ gsr.ServiceContext, _ cluster.NodeID, _ cluster.ServiceName, _ runtime.CommandID, args ...any) (any, error) {
				calls++
				if args[0] != current.UserID || args[1] != current.LoginID {
					t.Fatalf("使用过期身份: %v", args)
				}
				return nil, runtime.ErrCallTimeout
			}}
			mole, landlord := newComMole(deps), newComLandlord(deps)
			mole.tableID, landlord.tableID, landlord.tableService = "mole-room", "landlord-room", "landlord-service"
			landlord.tableNode = "landlord"
			snapshot := func() error { _, err := mole.TableSnapshot(nil); return err }
			if name == "landlord" {
				snapshot = func() error { _, err := landlord.TableSnapshot(nil); return err }
			}
			if err := snapshot(); !errors.Is(err, errLoginRequired) {
				t.Fatal(err)
			}
			for _, identity := range []agentIdentity{{UserID: 7, LoginID: "first"}, {UserID: 9, LoginID: "second"}} {
				current = identity
				if err := snapshot(); !errors.Is(err, runtime.ErrCallTimeout) {
					t.Fatal(err)
				}
			}
			current = agentIdentity{}
			if err := snapshot(); !errors.Is(err, errLoginRequired) {
				t.Fatal(err)
			}
			if calls != 2 {
				t.Fatalf("未登录时调用下游: %d", calls)
			}
		})
	}
}

// TestGameDisconnectClearsRouteOnFailure 保护断线清理失败也收口连接状态，关闭后不再从旧连接重发。
func TestGameDisconnectClearsRouteOnFailure(t *testing.T) {
	calls := 0
	deps := componentDependencies{Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} }, Call: func(_ gsr.ServiceContext, _ cluster.NodeID, _ cluster.ServiceName, _ runtime.CommandID, _ ...any) (any, error) {
		calls++
		return nil, runtime.ErrCallTimeout
	}}
	mole, landlord := newComMole(deps), newComLandlord(deps)
	mole.tableID, landlord.tableID, landlord.tableService = "attack", "room", "room-service"
	landlord.tableNode = "landlord"
	mole.claimID = "claim"
	for _, game := range []gameComponent{mole, landlord} {
		if !game.Entered() {
			t.Fatal("缺少测试路由")
		}
		if err := game.Disconnect(nil); !errors.Is(err, runtime.ErrCallTimeout) {
			t.Fatal(err)
		}
		if game.Entered() {
			t.Fatalf("%s 失败后仍持有路由", game.Name())
		}
		if err := game.Disconnect(nil); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("清理失败后再次调用了下游: calls=%d", calls)
	}
}

// TestMoleDisconnectWithoutGroup 保护入场回包未知、未取得组标识时仍按当前身份调用固定入口清理。
func TestMoleDisconnectWithoutGroup(t *testing.T) {
	calls := 0
	mole := newComMole(componentDependencies{
		Identity: func() agentIdentity { return agentIdentity{UserID: 7, LoginID: "current"} },
		Call: func(_ gsr.ServiceContext, node cluster.NodeID, service cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
			calls++
			if node != "mole" || service != moleentry.ServiceName || command != moleentry.MoleLeaveGameCommand || len(args) != 3 || args[0] != uint64(7) || args[1] != "current" || args[2] != "claim" {
				t.Fatalf("无组标识清理错误: %s/%s/%d %v", node, service, command, args)
			}
			return true, nil
		},
	})
	mole.claimID = "claim"
	if mole.Entered() {
		t.Fatal("不应伪造已进入状态")
	}
	if err := mole.Disconnect(nil); err != nil || calls != 1 {
		t.Fatal("未按身份清理", calls, err)
	}
}
