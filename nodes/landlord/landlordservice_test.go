package main

import (
	"testing"
	"time"

	"github.com/cnooljaw/gsrdemo/common/table"
)

func seedLandlordTable(t testing.TB, service *landlordService, id table.ID, firstUID uint64, count int) {
	t.Helper()
	service.tables.Add(id, 1)
	now := time.Now()
	members := make([]table.Member, 0, count)
	for offset := range count {
		member := table.Member{UserID: firstUID + uint64(offset), LoginID: "login", Membership: "member"}
		if !service.tables.Reserve(id, member, now.Add(reservationTimeout)) {
			t.Fatalf("无法给 %s 预留测试座位：%d", id, member.UserID)
		}
		members = append(members, member)
	}
	if count != 0 {
		service.tables.Reconcile(id, members, now)
	}
}

// TestLandlordFillsAvailableTables 保护优先填满可入座桌、跳过封桌及重登保留原桌。
func TestLandlordFillsAvailableTables(t *testing.T) {
	service := newLandlordService(landlordJournal{}, "settlement")
	seedLandlordTable(t, service, "one", 10, 1)
	seedLandlordTable(t, service, "two", 20, 2)
	seedLandlordTable(t, service, "sealed", 30, 2)
	seedLandlordTable(t, service, "full", 40, 3)
	service.tables.SetSealed("sealed", true)

	route, err := service.handleResolve(nil, 1, "first-login")
	if err != nil || route["table_id"] != "two" || route["service_name"] != "landlord-two" {
		t.Fatalf("没有优先填满两人桌：%v %v", route, err)
	}
	membership := route["membership"].(string)
	rejoined, err := service.handleResolve(nil, 1, "new-login")
	if err != nil || rejoined["table_id"] != "two" || rejoined["membership"] == membership {
		t.Fatalf("重登没有更新原桌预留：%v %v", rejoined, err)
	}
	if released, err := service.handleRelease(&tableCleanupContext{}, 1, "first-login", "two", membership, true); err != nil || released {
		t.Fatalf("旧成员被允许移除：%v %v", released, err)
	}
	next, err := service.handleResolve(nil, 2, "another-login")
	if err != nil || next["table_id"] != "one" {
		t.Fatalf("新成员没有跳过满桌和封桌：%v %v", next, err)
	}
}

// TestLandlordReleaseIsIdempotent 保护重复释放及旧桌清理不影响原桌和新桌的其他成员。
func TestLandlordReleaseIsIdempotent(t *testing.T) {
	service := newLandlordService(landlordJournal{}, "settlement")
	seedLandlordTable(t, service, "table", 1, 2)
	for range 2 {
		released, err := service.handleRelease(&tableCleanupContext{}, 1, "login", "table", "member", true)
		if err != nil || !released || service.tables.TableFor(1) != "" || service.tables.TableFor(2) != "table" {
			t.Fatalf("重复释放影响了同桌成员：%v %v", released, err)
		}
	}
	seedLandlordTable(t, service, "another-table", 1, 1)
	released, err := service.handleRelease(&tableCleanupContext{}, 1, "login", "table", "member", false)
	if err != nil || !released || service.tables.TableFor(1) != "another-table" {
		t.Fatal("旧桌回收影响了其他桌的成员")
	}
}

// TestLandlordWaitingReleaseReopensTable 保护回到等待阶段后释放座位才恢复补位。
func TestLandlordWaitingReleaseReopensTable(t *testing.T) {
	service := newLandlordService(landlordJournal{}, "settlement")
	seedLandlordTable(t, service, "table", 1, 3)
	if err := service.handleSeal(&tableCleanupContext{}, "table", true); err != nil {
		t.Fatal(err)
	}
	if released, err := service.handleRelease(&tableCleanupContext{}, 1, "login", "table", "member", false); err != nil || !released || service.tables.Pick(4) != "" {
		t.Fatalf("已结束的牌桌释放座位后意外开放补位：%v %v", released, err)
	}
	if released, err := service.handleRelease(&tableCleanupContext{}, 2, "login", "table", "member", true); err != nil || !released || service.tables.Pick(4) != "table" {
		t.Fatalf("等待桌释放座位后未开放补位：%v %v", released, err)
	}
	route, err := service.handleResolve(nil, 4, "login")
	if err != nil || route["table_id"] != "table" {
		t.Fatalf("开放补位后没能分配到原桌：%v %v", route, err)
	}
	if err := service.handleDiscard(nil, "table"); err != nil || service.tables.Pick(4) != "" || service.tables.TableFor(3) != "" {
		t.Fatalf("Discard 后残留成员路由或可选桌：%v", err)
	}
}
