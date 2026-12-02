package main

import (
	"errors"
	"testing"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/moleentry"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

type moleClaimOnline struct {
	*onlineFixture
	claims      map[uint64]string
	failRelease bool
}

func (service *moleClaimOnline) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	switch command {
	case onlinerpc.GetGameCommand:
		uid := args[0].(uint64)
		if service.locations[uid]["login_id"] != args[1] {
			return nil, errMoleStaleLogin
		}
		if id := service.claims[uid]; id != "" {
			return map[string]any{"game": "mole", "game_node": "mole", "claim_id": id}, nil
		}
		return nil, nil
	case onlinerpc.ReleaseGameCommand:
		if service.failRelease {
			return nil, runtime.ErrCallTimeout
		}
		uid := args[0].(uint64)
		if args[1] != "mole" || args[2] != "mole" || args[3] != service.claims[uid] {
			return false, nil
		}
		delete(service.claims, uid)
		return true, nil
	case 98:
		service.failRelease = args[0].(bool)
		return nil, nil
	}
	return service.onlineFixture.Handle(self, command, args...)
}

// TestMoleClaimedLeaveDoesNotHoldTableOrSettlement 保护地鼠离桌立即撤销操作权，释放失败也不影响已接纳的命中入账。
func TestMoleClaimedLeaveDoesNotHoldTableOrSettlement(t *testing.T) {
	const uid, claim = uint64(1), "claim-1"
	fixture := newSettlementFixture()
	settlement, _ := startMoleTestNode(t, "settlement", nil, &moleTestPeer{node: "settlement", name: "settlement", service: fixture})
	online := &moleClaimOnline{onlineFixture: newOnlineFixture(), claims: map[uint64]string{uid: claim}}
	address, _ := startMoleTestNode(t, "online", nil, &moleTestPeer{node: "online", name: onlinerpc.ServiceName, service: online})
	routes := map[cluster.NodeID]string{"online": address, "settlement": settlement}
	mole, _ := startMoleTestNode(t, "mole", routes, newMoleTestMain(t, fixture))
	routes["mole"] = mole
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
		return moleRPC(t, routes, "mole", moleentry.ServiceName, moleentry.MoleEnterGameCommand, uid, login, "access-01", "agent", id, resume)
	}
	leave := func(login string) (any, error) {
		return moleRPC(t, routes, "mole", moleentry.ServiceName, moleentry.MoleLeaveGameCommand, uid, login, claim)
	}
	call("online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, "old", "access-01", "agent")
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
