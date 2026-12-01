package main

import (
	"testing"
	"time"

	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

// TestReconcileTableReservations 保护入座确认、预留超时回收，以及新登录未入座时恢复原成员路由。
func TestReconcileTableReservations(t *testing.T) {
	now := time.Now()
	d := newDirectory(defaultRoomRules, settlementJournal{})
	const tableID = gametable.ID("sample")
	d.setTable(tableID, tableEntry{Count: 3, Pending: map[uint64]time.Time{
		1: now.Add(time.Second), 2: now, 3: now,
	}})
	d.routes[1] = tableRoute{tableID, "one", "joined"}
	d.routes[2] = tableRoute{tableID, "new", "unconfirmed"}
	d.routes[3] = tableRoute{tableID, "three", "empty"}
	members := [seatCount]tableMember{{1, "one", "joined"}, {2, "old", "original"}}
	if !d.reconcileReservations(tableID, members, now) {
		t.Fatal("还有成员时删除了牌桌")
	}
	got := d.tables[tableID]
	if got.Count != 2 || len(got.Pending) != 0 || d.routes[2] != (tableRoute{tableID, "old", "original"}) || d.routes[3].TableID != "" {
		t.Fatalf("预留未正确确认、回退或清理：%+v，%+v", got, d.routes)
	}
}

// TestReconcileEmptyTable 保护未入座的空桌在预留到期后释放。
func TestReconcileEmptyTable(t *testing.T) {
	now := time.Now()
	d := newDirectory(defaultRoomRules, settlementJournal{})
	const tableID = gametable.ID("sample")
	d.setTable(tableID, tableEntry{Count: 1, Pending: map[uint64]time.Time{1: now}})
	d.routes[1] = tableRoute{tableID, "login", "pending"}
	if !d.reconcileReservations(tableID, [seatCount]tableMember{}, now.Add(-time.Millisecond)) {
		t.Fatal("预留未到期时删除了牌桌")
	}
	if d.reconcileReservations(tableID, [seatCount]tableMember{}, now) ||
		len(d.tables) != 0 || len(d.routes) != 0 || d.availableTables.Pick() != "" {
		t.Fatal("过期后仍保留空桌或路由")
	}
}
