package main

import (
	"context"
	"errors"
	"testing"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

type claimTestOnline struct {
	landlordTestBackend
	claims      map[uint64]string
	failRelease bool
	roomError   error
}

func (backend *claimTestOnline) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == onlinerpc.GetRoomNodeCommand {
		if err := backend.roomError; err != nil {
			backend.roomError = nil
			return nil, err
		}
		if args[0] != landlordName || args[1] != landlordTestRoom {
			return nil, nil
		}
		return map[string]any{"game_node": landlordName, "revision": uint64(1)}, nil
	}
	uid := args[0].(uint64)
	switch cmd {
	case onlinerpc.GetGameCommand, onlinerpc.ClaimRoomGameCommand:
		if backend.currentLogin(uid) != args[1] {
			return nil, errLandlordStale
		}
		if cmd == onlinerpc.ClaimRoomGameCommand && backend.claims[uid] == "" {
			backend.claims[uid] = args[4].(string)
		}
		if id := backend.claims[uid]; id != "" {
			return map[string]any{"game": landlordName, "game_node": landlordName, "claim_id": id,
				"room_id": landlordTestRoom, "instance_id": landlordTestInstance}, nil
		}
		return nil, nil
	case onlinerpc.ReleaseGameCommand:
		if backend.failRelease {
			return nil, runtime.ErrCallTimeout
		}
		if args[1] != "landlord" || args[2] != "landlord" || args[3] != backend.claims[uid] {
			return false, nil
		}
		delete(backend.claims, uid)
		return true, nil
	case 90:
		backend.failRelease = args[1].(bool)
		return nil, nil
	}
	return backend.landlordTestBackend.Handle(self, cmd, args...)
}

func startClaimTestOnline(t *testing.T, routes map[cluster.NodeID]string, claims map[uint64]string) {
	t.Helper()
	if claims == nil {
		claims = make(map[uint64]string)
	}
	startLandlordTestNode(t, routes, "online", map[string]gsr.Service{onlinerpc.ServiceName: &claimTestOnline{
		landlordTestBackend: landlordTestBackend{logins: make(map[uint64]string)}, claims: claims,
	}})
}

// TestLandlordDrainingWaitingTableReleasesReconnect 保护排空中的等待桌确认原座离开，重登产生的新预留不会阻塞释放。
func TestLandlordDrainingWaitingTableReleasesReconnect(t *testing.T) {
	const uid, claimID, newLogin = uint64(1), "claim-1", "new-login"
	table, _ := occupiedLandlordTable()
	table.game.Phase, table.draining = "waiting", true
	table.game.Players[0].ClaimID = claimID
	name := string(tableServiceName(table.game.tableID))
	routes := map[cluster.NodeID]string{}
	startClaimTestOnline(t, routes, map[uint64]string{uid: claimID})
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{
		landlordrpc.ServiceName: directoryForLandlordClusterTables(table),
		name:                    &claimTestTable{attackService: table},
	})
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, newLogin)
	route := landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, landlordrpc.ResumeCommand, uid, newLogin, claimID).(map[string]any)
	if _, err := landlordTestRPC(t, routes, "landlord", name, landlordattack.TableJoinGameCommand,
		uid, newLogin, "access-01", "agent", route["membership"], claimID, true); !errors.Is(err, errLandlordOriginalTableGone) {
		t.Fatalf("等待桌恢复未确认释放: %v", err)
	}
	if claim := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, newLogin); claim != nil {
		t.Fatalf("排空的等待桌仍保留原占用: %v", claim)
	}
}

type claimTestTable struct{ *attackService }

// 测试宿主已经登记牌桌名，不启动会推进测试牌局的 Pulse。
func (*claimTestTable) OnStart(context.Context, gsr.ServiceContext) error { return nil }

func (probe *claimTestTable) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == 90 {
		probe.game.Phase, probe.game.Landlord, probe.game.Winner = "finished", 0, 0
		probe.settlement.prepareOperation(probe.game)
		probe.settlement.operation.Status = "committed"
		return nil, nil
	}
	return probe.attackService.Handle(self, cmd, args...)
}

// TestLandlordJoinRequiresAccountClaim 保护只有携当前账号占用的正式命令可以入座。
func TestLandlordJoinRequiresAccountClaim(t *testing.T) {
	const uid, claimID = uint64(1), "claim-new"
	const removedJoinCommand runtime.CommandID = 1
	routes := map[cluster.NodeID]string{}
	startClaimTestOnline(t, routes, nil)
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: newLandlordTestDirectory("settlement")})
	route := landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, landlordrpc.ResolveCommand, uid, "login").(map[string]any)
	name := route["service_name"].(string)
	args := []any{uid, "login", "access-01", "agent", route["membership"]}
	if _, err := landlordTestRPC(t, routes, "landlord", name, removedJoinCommand, args...); !errors.Is(err, runtime.ErrUnknownCommand) {
		t.Fatalf("旧 Join 仍能绕过占用：%v", err)
	}
	if _, err := landlordTestRPC(t, routes, "landlord", name, landlordattack.TableJoinGameCommand, append(args, "", false)...); !errors.Is(err, errLandlordInput) {
		t.Fatalf("空占用 ID 未被拒绝：%v", err)
	}
	if _, err := landlordTestRPC(t, routes, "landlord", name, landlordattack.TableJoinGameCommand, append(args, claimID, false)...); !errors.Is(err, errLandlordClaimMismatch) {
		t.Fatalf("账号没有占用却能入座：%v", err)
	}
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "login", "landlord", "1001", claimID)
	if _, err := landlordTestRPC(t, routes, "landlord", name, landlordattack.TableJoinGameCommand, append(args, claimID, false)...); err != nil {
		t.Fatalf("正确的占用不能入座：%v", err)
	}
}

// TestLandlordClaimFollowsSeatAcrossReconnect 保护局中保留占用、原桌交接后旧登录失效、终局回收按占用 ID 重试。
func TestLandlordClaimFollowsSeatAcrossReconnect(t *testing.T) {
	const gameClaim = "claim-1"
	uid := uint64(1)
	table, _ := occupiedLandlordTable()
	table.game.Phase = "playing"
	table.game.Players[0].ClaimID = gameClaim
	directory := directoryForLandlordClusterTables(table)
	name := string(tableServiceName(table.game.tableID))
	routes := map[cluster.NodeID]string{}
	startClaimTestOnline(t, routes, map[uint64]string{uid: gameClaim})
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{
		landlordrpc.ServiceName: directory, name: &claimTestTable{attackService: table},
	})
	resolve := func(login string) map[string]any {
		return landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, landlordrpc.ResumeCommand, uid, login, gameClaim).(map[string]any)
	}
	attach := func(login string) map[string]any {
		route := resolve(login)
		if route["service_name"] != name {
			t.Fatalf("恢复地址不是原桌：%v", route)
		}
		return landlordTestValue(t, routes, "landlord", name, landlordattack.TableJoinGameCommand,
			uid, login, "access-01", "agent", route["membership"], gameClaim, true).(map[string]any)
	}
	attach("login")
	landlordTestValue(t, routes, "landlord", name, landlordattack.TableLeaveCommand, uid, "login")
	if got := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "login"); got == nil {
		t.Fatal("局中断线释放了占用")
	}
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, "new-login")
	view := attach("new-login")
	if view["phase"] != "playing" || view["players"].([]any)[0].(map[string]any)["trustee"] != false {
		t.Fatalf("新连接未恢复原局手动操作：%v", view)
	}
	if _, err := landlordTestRPC(t, routes, "landlord", name, landlordattack.TableLeaveCommand, uid, "login"); !errors.Is(err, errLandlordStale) {
		t.Fatalf("旧登录仍能离座：%v", err)
	}
	landlordTestValue(t, routes, "landlord", name, 90)
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, 90, uid, true)
	landlordTestValue(t, routes, "landlord", name, landlordattack.TableLeaveCommand, uid, "new-login")
	if got := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "new-login"); got == nil {
		t.Fatal("释放结果未知却丢掉占用")
	}
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, 90, uid, false)
	landlordTestValue(t, routes, "landlord", name, landlordattack.TableLeaveCommand, uid, "new-login")
	if got := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "new-login"); got != nil {
		t.Fatalf("终局离座没有释放原占用：%v", got)
	}
}

// TestLandlordResumeDoesNotCreateSeat 保护没有原路由、或只有未入座的预留时，恢复请求不会安排新座位。
func TestLandlordResumeDoesNotCreateSeat(t *testing.T) {
	uid := uint64(1)
	routes := map[cluster.NodeID]string{}
	startClaimTestOnline(t, routes, map[uint64]string{uid: "lost-table"})
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: newLandlordTestDirectory("settlement")})
	if _, err := landlordTestRPC(t, routes, "landlord", landlordrpc.ServiceName, landlordrpc.ResumeCommand, uid, "login", "lost-table"); !errors.Is(err, errLandlordOriginalTableGone) {
		t.Fatalf("找不到原桌仍然恢复：%v", err)
	}
	if got := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "login"); got != nil {
		t.Fatalf("原桌已不存在，仍残留占用：%v", got)
	}
	resolve := func() map[string]any {
		return landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, landlordrpc.ResolveCommand, uid, "login").(map[string]any)
	}
	join := func(route map[string]any, id string, resume bool) (any, error) {
		return landlordTestRPC(t, routes, "landlord", route["service_name"].(string), landlordattack.TableJoinGameCommand,
			uid, "login", "access-01", "agent", route["membership"], id, resume)
	}
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "login", "landlord", "1001", "seat-pending")
	route := resolve()
	if _, err := join(route, "wrong-claim", true); !errors.Is(err, errLandlordClaimMismatch) {
		t.Fatalf("不匹配的占用没有拒绝：%v", err)
	}
	if _, err := join(route, "seat-pending", true); !errors.Is(err, errLandlordOriginalTableGone) {
		t.Fatalf("把预留当作已有座位恢复：%v", err)
	}
	if got := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "login"); got != nil {
		t.Fatalf("未完成的预留仍然占用：%v", got)
	}
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "login", "landlord", "1001", "new-join")
	if _, err := join(resolve(), "new-join", false); err != nil {
		t.Fatalf("核对原占用后的首次入座失败：%v", err)
	}
}
