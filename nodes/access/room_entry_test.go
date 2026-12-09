package main

import (
	"errors"
	"reflect"
	"testing"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsr/runtime"
	dhmjrpc "github.com/cnooljaw/gsrdemo/common/rpc/dhmj"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

type roomEntryFixture struct {
	game                         string
	directory                    cluster.ServiceName
	resolve, resume              runtime.CommandID
	join, snapshot, ready, leave runtime.CommandID
	component                    func(componentDependencies) gameComponent
}

// TestAccessRoomKeepsActualNode 保护房间切换后新玩家走新节点，原玩家重登和桌内操作继续走原节点。
func TestAccessRoomKeepsActualNode(t *testing.T) {
	for _, fixture := range []roomEntryFixture{
		{
			game: "landlord", directory: landlordrpc.ServiceName,
			resolve: landlordrpc.ResolveCommand, resume: landlordrpc.ResumeCommand,
			join: landlordattack.TableJoinGameCommand, snapshot: landlordattack.TableSnapshotCommand,
			ready: landlordattack.TableReadyCommand, leave: landlordattack.TableLeaveCommand,
			component: func(deps componentDependencies) gameComponent { return newComLandlord(deps) },
		},
		{
			game: "dhmj", directory: dhmjrpc.ServiceName,
			resolve: dhmjrpc.ResolveCommand, resume: dhmjrpc.ResumeCommand,
			join: dhmjattack.TableJoinGameCommand, snapshot: dhmjattack.TableSnapshotCommand,
			ready: dhmjattack.TableReadyCommand, leave: dhmjattack.TableLeaveCommand,
			component: func(deps componentDependencies) gameComponent { return newComDhmj(deps) },
		},
	} {
		t.Run(fixture.game, func(t *testing.T) { verifyRoomEntryRouting(t, fixture) })
	}
}

func verifyRoomEntryRouting(t *testing.T, fixture roomEntryFixture) {
	t.Helper()
	const room = "1001"
	oldNode, newNode := fixture.game+"-old", fixture.game+"-new"
	admission := oldNode
	claims := map[uint64]map[string]any{}
	newAgent := func(uid uint64, login string) *agent {
		candidate := &agent{session: agentSession{userID: uid, loginID: login, node: "access-01", name: "agent"}}
		candidate.call = func(_ gsr.ServiceContext, node cluster.NodeID, name cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
			if node == "online" && name == onlinerpc.ServiceName {
				switch command {
				case onlinerpc.ClaimRoomGameCommand:
					if len(args) != 5 || args[0] != uid || args[1] != login || args[2] != fixture.game {
						t.Fatalf("申请房间参数: %v", args)
					}
					if claims[uid] == nil {
						claims[uid] = map[string]any{"game": fixture.game, "game_node": admission, "room_id": room, "claim_id": args[4]}
					}
					return claims[uid], nil
				case onlinerpc.GetGameCommand:
					return claims[uid], nil
				}
			}
			if string(node) != claims[uid]["game_node"] {
				t.Fatalf("调用未走占用记录中的节点: %s / %s / %d", node, name, command)
			}
			if name == fixture.directory {
				want := fixture.resolve
				if login == "login-after-switch" {
					want = fixture.resume
				}
				if command != want {
					t.Fatalf("入桌目录命令不符: %d，期望 %d", command, want)
				}
				return map[string]any{"table_id": string(node), "service_name": "room-service", "membership": "seat"}, nil
			}
			switch command {
			case fixture.join, fixture.snapshot:
				return map[string]any{"table_id": string(node), "phase": "waiting", "seat": int64(0), "players": []any{
					map[string]any{"user_id": uid, "seat": int64(0), "ready": false},
				}}, nil
			case fixture.ready, fixture.leave:
				return true, nil
			default:
				t.Fatalf("意外调用: %s/%s/%d", node, name, command)
				return nil, nil
			}
		}
		candidate.games = []gameComponent{fixture.component(componentDependencies{Identity: candidate.session.snapshot, Call: candidate.call})}
		return candidate
	}
	enter := func(agent *agent, request *demopb.EnterTableRequest, want string) {
		t.Helper()
		reply, err := requestWithHandlers(t, agent.protocolHandlers(), demopb.MsgId_C2S_ENTER_TABLE, request)
		var response demopb.EnterTableResponse
		if err != nil || reply.GetMsgId() != uint32(demopb.MsgId_S2C_ENTER_TABLE) || proto.Unmarshal(reply.Payload, &response) != nil ||
			response.GetSnapshot().GetTableId() != want || response.GetSnapshot().GetRoomId() != room {
			t.Fatalf("进桌回包: %v %v", reply, err)
		}
	}
	first := newAgent(1, "login-before-switch")
	enter(first, &demopb.EnterTableRequest{Game: fixture.game, RoomId: room}, oldNode)
	admission = newNode
	resumed := newAgent(1, "login-after-switch")
	enter(resumed, &demopb.EnterTableRequest{Game: fixture.game, ResumeOnly: true}, oldNode)
	enter(resumed, &demopb.EnterTableRequest{Game: fixture.game, RoomId: "2002"}, oldNode)
	enter(newAgent(2, "new-player"), &demopb.EnterTableRequest{Game: fixture.game}, newNode)
	if reply, err := requestWithHandlers(t, resumed.protocolHandlers(), demopb.MsgId_C2S_READY_TABLE, &demopb.ReadyTableRequest{}); err != nil ||
		reply.GetMsgId() != uint32(demopb.MsgId_S2C_ACTION_ACK) {
		t.Fatalf("准备失败: %v %v", reply, err)
	}
	snapshot, err := resumed.games[0].TableSnapshot(nil)
	if err != nil || snapshot.GetTableId() != oldNode || snapshot.GetRoomId() != room {
		t.Fatalf("重登后的快照错误: %v %v", snapshot, err)
	}
	if err := resumed.games[0].Disconnect(nil); err != nil {
		t.Fatal(err)
	}
}

// TestAccessRejectsOriginalClaimWithoutRoom 保护缺房号的原占用在进入游戏前被拒绝，且不会被当作本次候选释放。
func TestAccessRejectsOriginalClaimWithoutRoom(t *testing.T) {
	for _, test := range []struct {
		name       string
		resumeOnly bool
		want       []runtime.CommandID
	}{
		{"显式恢复", true, []runtime.CommandID{onlinerpc.GetGameCommand}},
		{"普通入桌遇到原占用", false, []runtime.CommandID{onlinerpc.ClaimRoomGameCommand, onlinerpc.GetGameCommand}},
	} {
		t.Run(test.name, func(t *testing.T) {
			game := &fixtureGame{name: "landlord"}
			agent := &agent{session: agentSession{userID: 7, loginID: "login"}, games: []gameComponent{game}}
			var calls []runtime.CommandID
			agent.call = func(_ gsr.ServiceContext, node cluster.NodeID, name cluster.ServiceName, command runtime.CommandID, _ ...any) (any, error) {
				if node != "online" || name != onlinerpc.ServiceName {
					t.Fatalf("无效的原占用被转发到 %s/%s", node, name)
				}
				calls = append(calls, command)
				return map[string]any{"game": "landlord", "game_node": "landlord-02", "claim_id": "original-claim"}, nil
			}
			reply, err := requestWithHandlers(t, agent.protocolHandlers(), demopb.MsgId_C2S_ENTER_TABLE,
				&demopb.EnterTableRequest{Game: game.Name(), ResumeOnly: test.resumeOnly})
			if !errors.Is(err, errInvalidBackendReply) || reply.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) || game.Entered() {
				t.Fatalf("缺房号的原占用未被拒绝: %v %v", reply, err)
			}
			if !reflect.DeepEqual(calls, test.want) {
				t.Fatalf("处理异常回包时发出了意外调用: %v", calls)
			}
		})
	}
}

// TestAccessUnconfirmedRoomClaimReleasesActualNode 保护丢失房间申请回执后只清理匹配的候选占用。
func TestAccessUnconfirmedRoomClaimReleasesActualNode(t *testing.T) {
	for _, isCandidate := range []bool{true, false} {
		agent := &agent{session: agentSession{userID: 7, loginID: "login"}, games: []gameComponent{&fixtureGame{name: "landlord"}}}
		const room, actualNode = "1001", "landlord-02"
		var candidate string
		var released []any
		agent.call = func(_ gsr.ServiceContext, node cluster.NodeID, name cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
			if node != "online" || name != onlinerpc.ServiceName {
				t.Fatalf("未确认占用却转发入桌: %s/%s", node, name)
			}
			switch command {
			case onlinerpc.ClaimRoomGameCommand:
				if args[3] != "" {
					t.Fatalf("默认房间请求传了房号: %v", args)
				}
				candidate = args[4].(string)
				return nil, runtime.ErrCallTimeout
			case onlinerpc.GetGameCommand:
				id := "existing"
				if isCandidate {
					id = candidate
				}
				return map[string]any{"game": "landlord", "game_node": actualNode, "room_id": room, "claim_id": id}, nil
			case onlinerpc.ReleaseGameCommand:
				released = args
				return true, nil
			default:
				t.Fatalf("意外命令: %d", command)
				return nil, nil
			}
		}
		reply, err := requestWithHandlers(t, agent.protocolHandlers(), demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "landlord"})
		if !errors.Is(err, runtime.ErrCallTimeout) || reply.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
			t.Fatalf("未保留申请错误: %v %v", reply, err)
		}
		if isCandidate && !reflect.DeepEqual(released, []any{uint64(7), "landlord", actualNode, candidate}) || !isCandidate && released != nil {
			t.Fatalf("清理了错误的占用: %v", released)
		}
	}
}
