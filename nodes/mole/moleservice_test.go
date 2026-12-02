package main

import (
	"errors"
	"testing"

	"github.com/cnooljaw/gsrdemo/common/table"
)

func readyMole() *moleService {
	service := newMoleService()
	service.accounting.ready = true
	return service
}

func enterMemory(t *testing.T, service *moleService, uid uint64, login string) map[string]any {
	t.Helper()
	view, err := service.enter(uid, login, "access-01", "agent", silverBalance{Amount: 10000, Version: 1}.snapshot(), "claim", false)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// TestMoleEnterCommitsTogether 保护缺余额和非法余额不留下桌、成员或账户，成功后一次返回入座与余额。
func TestMoleEnterCommitsTogether(t *testing.T) {
	service := readyMole()
	for _, seed := range []map[string]any{nil, {"amount": int64(-1), "version": uint64(1)}} {
		if _, err := service.enter(1, "login", "access-01", "agent", seed, "claim", false); err == nil {
			t.Fatal("无有效余额却入座")
		}
		if len(service.tables) != 0 || len(service.users) != 0 || len(service.accounting.accounts) != 0 {
			t.Fatal("失败留下中间状态")
		}
	}
	view := enterMemory(t, service, 1, "login")
	if len(service.tables) != 1 || len(service.users) != 1 || len(service.accounting.accounts) != 1 || view["silver"] == nil {
		t.Fatal("入场与余额没有一起完成")
	}
}

// TestMoleTablesFillAndLeaveAtomically 保护按三人补桌、离开直接释放座位和闲置余额，空桌直接回收。
func TestMoleTablesFillAndLeaveAtomically(t *testing.T) {
	service := readyMole()
	first := enterMemory(t, service, 1, "one")
	for _, uid := range []uint64{2, 3} {
		if enterMemory(t, service, uid, "other")["table_id"] != first["table_id"] {
			t.Fatal("未补满原桌")
		}
	}
	fourth := enterMemory(t, service, 4, "four")
	if fourth["table_id"] == first["table_id"] {
		t.Fatal("超过三人")
	}
	if _, err := service.leave(1, "one", "claim"); err != nil {
		t.Fatal(err)
	}
	if service.accounting.accounts[1] != nil || service.users[1] != "" {
		t.Fatal("离开未直接回收")
	}
	if enterMemory(t, service, 5, "five")["table_id"] != first["table_id"] {
		t.Fatal("未补空位")
	}
	if _, err := service.leave(4, "four", "claim"); err != nil {
		t.Fatal(err)
	}
	if service.tables[table.ID(fourth["table_id"].(string))] != nil {
		t.Fatal("空桌未回收")
	}
}

// TestMoleReenterKeepsSeatAndCurrentLedger 保护重进保留原桌座位、不用查询快照覆盖待扣，旧登录无法离开新身份。
func TestMoleReenterKeepsSeatAndCurrentLedger(t *testing.T) {
	service := readyMole()
	first := enterMemory(t, service, 7, "old")
	if _, err := service.accounting.accept(exampleHit("pending", 7), false); err != nil {
		t.Fatal(err)
	}
	again, err := service.enter(7, "new", "access-02", "agent", silverBalance{Amount: 99999, Version: 9}.snapshot(), "claim", false)
	if err != nil || again["table_id"] != first["table_id"] || again["seat"] != first["seat"] {
		t.Fatal("重进改变组或座位", err)
	}
	if again["silver"].(map[string]any)["available"] != int64(9900) {
		t.Fatal("查询覆盖待扣")
	}
	if _, err := service.leave(7, "old", "claim"); !errors.Is(err, errMoleStaleLogin) {
		t.Fatal("旧身份移除了新成员", err)
	}
	if _, err := service.leave(7, "new", "claim"); err != nil {
		t.Fatal(err)
	}
	if service.accounting.accounts[7] == nil || !service.accounting.hasPending(7) {
		t.Fatal("离开丢失待结算操作")
	}
	service.accounting.applyReceipt(batchReceipt{BatchID: "batch", Results: []operationResult{{HitID: "pending", Status: "committed", OriginBatch: "batch"}}, Balances: map[uint64]silverBalance{7: {Amount: 9900, Version: 2}}})
	service.releaseAccount(7)
	if service.accounting.accounts[7] != nil {
		t.Fatal("结清后未释放离开账户")
	}
}

// TestMoleLeaveWithoutTableIsIdempotent 保护固定入口按用户和登录身份离开，无需 access 已知桌 ID。
func TestMoleLeaveWithoutTableIsIdempotent(t *testing.T) {
	service := readyMole()
	if _, err := service.leave(7, "login", "claim"); err != nil {
		t.Fatal(err)
	}
	enterMemory(t, service, 7, "login")
	for range 2 {
		if _, err := service.leave(7, "login", "claim"); err != nil {
			t.Fatal(err)
		}
	}
	if len(service.users) != 0 || len(service.tables) != 0 {
		t.Fatal("离开残留状态")
	}
}

// TestMoleFillsMostOccupiedTable 保护优先补两人桌，其次补一人桌；补满和清空的桌不会继续被选中。
func TestMoleFillsMostOccupiedTable(t *testing.T) {
	service := readyMole()
	first := enterMemory(t, service, 1, "login")
	enterMemory(t, service, 2, "login")
	enterMemory(t, service, 3, "login")
	second := enterMemory(t, service, 4, "login")
	enterMemory(t, service, 5, "login")
	enterMemory(t, service, 6, "login")
	for _, uid := range []uint64{1, 4, 5} {
		if _, err := service.leave(uid, "login", "claim"); err != nil {
			t.Fatal(err)
		}
	}
	// 同人数的重进不改变可补位状态，旧身份离开也不能影响它。
	if _, err := service.enter(2, "new-login", "access-02", "agent", nil, "claim", false); err != nil {
		t.Fatal(err)
	}
	if _, err := service.leave(2, "login", "claim"); !errors.Is(err, errMoleStaleLogin) {
		t.Fatal("旧身份离开未拒绝", err)
	}
	if enterMemory(t, service, 7, "login")["table_id"] != first["table_id"] {
		t.Fatal("未优先补两人桌")
	}
	for _, uid := range []uint64{8, 9} {
		if enterMemory(t, service, uid, "login")["table_id"] != second["table_id"] {
			t.Fatal("一人桌未连续补满")
		}
	}
	third := enterMemory(t, service, 10, "login")
	if third["table_id"] == first["table_id"] || third["table_id"] == second["table_id"] {
		t.Fatal("满桌仍被选中")
	}
	if _, err := service.leave(10, "login", "claim"); err != nil {
		t.Fatal(err)
	}
	fourth := enterMemory(t, service, 11, "login")
	if fourth["table_id"] == third["table_id"] {
		t.Fatal("空桌已回收却仍被选中")
	}
}
