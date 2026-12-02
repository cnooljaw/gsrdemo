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
	call("online", onlinerpc.ServiceName, onlinerpc.ClaimGameCommand, uid, "old", "mole", "mole", claim)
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
	waitMoleOperation(t, routes, uid, hit["hit_id"].(string), "committed")
	call("online", onlinerpc.ServiceName, 98, false)
	if _, err := enter("current", claim, true); !errors.Is(err, errMoleOriginalTableGone) {
		t.Fatalf("已离桌的地鼠被当作恢复进了新桌：%v", err)
	}
	if call("online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "current") != nil {
		t.Fatal("已确认离桌，原占用未释放")
	}
}
