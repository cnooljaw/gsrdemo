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
	claimID     string
	failRelease bool
}

func (backend *claimTestOnline) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	switch cmd {
	case onlinerpc.GetGameCommand:
		if backend.logins[args[0].(uint64)] != args[1] {
			return nil, errLandlordStale
		}
		if backend.claimID != "" {
			return map[string]any{"game": "landlord", "game_node": "landlord", "claim_id": backend.claimID}, nil
		}
		return nil, nil
	case onlinerpc.ReleaseGameCommand:
		if backend.failRelease {
			return nil, runtime.ErrCallTimeout
		}
		if args[0] != uint64(1) || args[1] != "landlord" || args[2] != "landlord" || args[3] != backend.claimID {
			return false, nil
		}
		backend.claimID = ""
		return true, nil
	case 90:
		backend.failRelease = args[1].(bool)
		return nil, nil
	case 91:
		backend.claimID = args[1].(string)
		return nil, nil
	}
	return backend.landlordTestBackend.Handle(self, cmd, args...)
}

func startClaimTestOnline(t *testing.T, routes map[cluster.NodeID]string, uid uint64, claimID string) {
	t.Helper()
	startLandlordTestNode(t, routes, "online", map[string]gsr.Service{onlinerpc.ServiceName: &claimTestOnline{
		landlordTestBackend: landlordTestBackend{logins: map[uint64]string{uid: "login"}}, claimID: claimID,
	}})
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

// TestLandlordClaimFollowsSeatAcrossReconnect 保护局中保留占用、原桌交接后旧登录失效、终局回收按占用 ID 重试。
func TestLandlordClaimFollowsSeatAcrossReconnect(t *testing.T) {
	const gameClaim = "claim-1"
	uid := uint64(1)
	table, _ := occupiedLandlordTable()
	table.game.Phase = "playing"
	directory := directoryForLandlordClusterTables(table)
	name := string(tableServiceName(table.game.tableID))
	routes := map[cluster.NodeID]string{}
	startClaimTestOnline(t, routes, uid, gameClaim)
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
	startClaimTestOnline(t, routes, uid, "lost-table")
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: newLandlordService(landlordJournal{}, "settlement")})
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
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, 91, uid, "seat-pending")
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
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, 91, uid, "new-join")
	if _, err := join(resolve(), "new-join", false); err != nil {
		t.Fatalf("核对原占用后的首次入座失败：%v", err)
	}
}
