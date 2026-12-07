package main

import (
	"errors"
	"testing"

	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/moleentry"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

// TestMoleClaimedLeaveDoesNotHoldTableOrSettlement 保护只有 Entry 的正式入口能管理成员，释放超时不影响已接纳的命中入账。
func TestMoleClaimedLeaveDoesNotHoldTableOrSettlement(t *testing.T) {
	const uid, claim = uint64(1), "claim-1"
	routes, _ := prepareMoleCluster(t, newSettlementFixture())
	waitMoleReady(t, routes)
	call := func(node, name string, cmd runtime.CommandID, args ...any) any {
		t.Helper()
		result, err := moleRPC(t, routes, node, name, cmd, args...)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	enter := func(login, id string, resume bool) (any, error) {
		return callMoleEnter(t, routes, uid, login, "access-01", id, resume)
	}
	leave := func(login string) (any, error) {
		return moleRPC(t, routes, "mole", moleentry.ServiceName, moleentry.MoleLeaveGameCommand, uid, login, claim)
	}
	call("online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, "old", "access-01", "agent")
	call("online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "old", "mole", "other-room", "wrong-room-claim")
	if _, err := enter("old", "wrong-room-claim", false); !errors.Is(err, errMoleClaimMismatch) {
		t.Fatalf("未拒绝房号不符的占用：%v", err)
	}
	if call("online", onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand, uid, "mole", "mole", "wrong-room-claim") != true {
		t.Fatal("测试占用未释放")
	}
	call("online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "old", "mole", moleTestRoom, claim)
	// 两个下线编号分属 Entry 和桌内 Service。
	const removedEnterCommand, removedLeaveCommand runtime.CommandID = 1, 4
	call("online", onlinerpc.ServiceName, onlinerpc.BindCommand, uint64(2), "unclaimed", "access-01", "agent")
	if _, err := moleRPC(t, routes, "mole", moleentry.ServiceName, removedEnterCommand, uint64(2), "unclaimed", "access-01", "agent"); !errors.Is(err, runtime.ErrUnknownCommand) {
		t.Fatalf("旧入桌命令仍可绕过占用：%v", err)
	}
	if _, err := enter("old", "wrong-claim", false); !errors.Is(err, errMoleClaimMismatch) {
		t.Fatalf("未拒绝错误占用：%v", err)
	}
	original, err := enter("old", claim, false)
	if err != nil {
		t.Fatal(err)
	}
	call("online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, "current", "access-01", "agent")
	current, err := enter("current", claim, true)
	if err != nil {
		t.Fatal(err)
	}
	view := current.(map[string]any)
	if view["table_id"] != original.(map[string]any)["table_id"] {
		t.Fatal("仍有原座却换桌")
	}
	if _, err := moleRPC(t, routes, "mole", moleServiceName, removedLeaveCommand, uid, "current"); !errors.Is(err, runtime.ErrUnknownCommand) {
		t.Fatalf("桌内 Service 仍接受旧离桌命令：%v", err)
	}
	if _, err := leave("old"); !errors.Is(err, errMoleStaleLogin) {
		t.Fatalf("迟到的旧连接离开影响了新连接：%v", err)
	}
	hit := testHitTarget(t, routes, view, uid, "current", "before-leave")
	waitMoleOperation(t, routes, uid, hit["hit_id"].(string), "committed")
	call("online", onlinerpc.ServiceName, 98, true)
	if _, err := leave("current"); !errors.Is(err, runtime.ErrCallTimeout) {
		t.Fatalf("释放结果不明却确认离桌：%v", err)
	}
	if _, err := moleRPC(t, routes, "mole", moleServiceName, moleSnapshotCommand, uid, "current", view["table_id"]); !errors.Is(err, errMoleStaleLogin) {
		t.Fatalf("离桌后仍能操作：%v", err)
	}
	if call("online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "current") == nil {
		t.Fatal("释放超时却丢失占用")
	}
	if _, err := enter("current", claim, true); !errors.Is(err, errMoleSettlementPending) {
		t.Fatalf("占用未确认释放时恢复请求应继续等待：%v", err)
	}
	call("online", onlinerpc.ServiceName, 98, false)
	waitMoleClaimReleased(t, routes, uid, "current")
	reentered := enterMoleTestUser(t, routes, uid, "current", "access-01")
	if reentered["table_id"] == view["table_id"] {
		t.Fatal("重新入桌恢复了已释放的空桌")
	}
}

// TestMoleLeaveHoldsClaimUntilReceipt 保护离桌即时生效，旧命中待确认时账号仍不能进入其他游戏。
func TestMoleLeaveHoldsClaimUntilReceipt(t *testing.T) {
	const uid, claim = uint64(1), "claim-1"
	fixture := newSettlementFixture()
	fixture.hideReceipts = true
	routes, _ := prepareMoleCluster(t, fixture)
	waitMoleReady(t, routes)
	call := func(node, name string, cmd runtime.CommandID, args ...any) any {
		t.Helper()
		value, err := moleRPC(t, routes, node, name, cmd, args...)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	call("online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, "login", "access-01", "agent")
	call("online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "login", "mole", moleTestRoom, claim)
	view, err := callMoleEnter(t, routes, uid, "login", "access-01", claim, false)
	if err != nil {
		t.Fatal(err)
	}
	scene := view.(map[string]any)
	hit := testHitTarget(t, routes, scene, uid, "login", "pending-hit")
	for range 2 {
		if call("mole", moleentry.ServiceName, moleentry.MoleLeaveGameCommand, uid, "login", claim) != true {
			t.Fatal("有待结算时未确认离桌")
		}
	}
	if _, err := moleRPC(t, routes, "mole", moleServiceName, moleSnapshotCommand, uid, "login", scene["table_id"]); !errors.Is(err, errMoleStaleLogin) {
		t.Fatalf("离桌后仍可读取原桌：%v", err)
	}
	competing := call("online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "login", "landlord", "1001", "new")
	if competing.(map[string]any)["claim_id"] != claim {
		t.Fatalf("原命中未确认时获得了另一款游戏的占用：%v", competing)
	}
	_, err = callMoleEnter(t, routes, uid, "login", "access-01", claim, true)
	var status *runtime.StatusError
	if !errors.As(err, &status) || status.Code != "mole.settlement_pending" {
		t.Fatalf("恢复请求未明确告知原占用待结算：%v", err)
	}
	call("online", onlinerpc.ServiceName, 98, true)
	call("settlement", "settlement-write", 997, false)
	waitMoleOperation(t, routes, uid, hit["hit_id"].(string), "committed")
	if call("online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "login") == nil {
		t.Fatal("Online 未确认释放却丢失原占用")
	}
	call("online", onlinerpc.ServiceName, 98, false)
	waitMoleClaimReleased(t, routes, uid, "login")
}
