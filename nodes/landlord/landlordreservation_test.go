package main

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	"github.com/cnooljaw/gsrdemo/common/table"
)

type remoteReservationContext struct{ *tableCleanupContext }

var _ gsr.CommandContext = (*remoteReservationContext)(nil)

func (*remoteReservationContext) Source() runtime.ServiceID { return 0 }

type tableSweepContext struct {
	tableCleanupContext
	sendErr error
}

func (self *tableSweepContext) Send(runtime.ServiceID, runtime.CommandID, ...any) error {
	return self.sendErr
}

// TestRoomDrainRequiresTableCleanupBeforeExit 保护清理完成且服务已退出才可确认排空，邮箱满时继续跟踪。
func TestRoomDrainRequiresTableCleanupBeforeExit(t *testing.T) {
	for _, test := range []struct {
		stage    table.Stage
		sendErr  error
		revision uint64
		mode     string
	}{
		{table.Cleared, runtime.ErrServiceClosed, 7, "draining"},
		{table.Settling, runtime.ErrServiceClosed, 0, "unavailable"},
		{table.Cleared, runtime.ErrMailboxFull, 0, "draining"},
	} {
		self := &tableSweepContext{sendErr: test.sendErr}
		directory := newLandlordService(landlordJournal{}, "settlement")
		directory.room.ID, directory.room.Mode, directory.room.DrainRevision = "1001", gamenode.Draining, 7
		directory.leaseOwner = self.Source()
		directory.liveTables.Track("table", 2)
		directory.liveTables.Report("table", test.stage, false)
		revision, err := directory.handleRefreshRoomRoute(self)
		if err != nil || revision != test.revision {
			t.Fatalf("牌桌阶段 %d，Tick 返回 %v，得到错误修订号: %d %v", test.stage, test.sendErr, revision, err)
		}
		status, err := directory.handleGetRoomStatus(self, "1001")
		if err != nil || status["mode"] != test.mode {
			t.Fatalf("牌桌退出状态 %d 显示错误: %v %v", test.stage, status, err)
		}
	}
}

// TestReservationReconcileRejectsInvalidSourceOrRoster 保护零来源和重复成员快照不能驱动目录回收。
func TestReservationReconcileRejectsInvalidSourceOrRoster(t *testing.T) {
	service := newLandlordService(landlordJournal{}, "settlement")
	service.tables.Add("table", 1)
	service.tables.Reserve("table", table.Member{UserID: 1, LoginID: "login", Membership: "member"}, time.Now().Add(-time.Second))
	if _, err := service.handleReconcileReservations(&remoteReservationContext{}, "table", [3]table.Member{}, table.Waiting); err != runtime.ErrUnknownCommand {
		t.Fatalf("零来源未被拒绝: %v", err)
	}
	duplicate := table.Member{UserID: 1, LoginID: "login", Membership: "member"}
	if _, err := service.handleReconcileReservations(&tableCleanupContext{}, "table", [3]table.Member{duplicate, duplicate}, table.Waiting); err != errLandlordInput {
		t.Fatalf("重复成员未被拒绝: %v", err)
	}
	if service.tables.TableFor(1) != "table" {
		t.Fatal("拒绝的核对仍然改变目录")
	}
}

// TestRoomStatusCountsTableAfterRouteRemoval 保护已移除目录路由的存活桌仍显示待结算或清理中。
func TestRoomStatusCountsTableAfterRouteRemoval(t *testing.T) {
	attack := newAttackService("draining-table", landlordJournal{}, nil, "settlement")
	directory := newLandlordService(landlordJournal{}, "settlement")
	directory.room.ID, directory.room.Mode = "1001", gamenode.Draining
	directory.liveTables.Track(attack.game.tableID, 1)
	self := &tableCleanupContext{directory: directory}

	attack.game.Phase = "finished"
	attack.settlement.operation = &landlordOperation{Status: "pending"}
	if occupied, err := attack.reconcileReservations(self); err != nil || occupied {
		t.Fatalf("空目录应继续接收存活牌桌的核对: %v %v", occupied, err)
	}
	pending, err := directory.handleGetRoomStatus(nil, "1001")
	if err != nil || pending["settling_tables"] != uint64(1) || pending["cleaning_tables"] != uint64(0) {
		t.Fatalf("待结算桌统计不符: %v %v", pending, err)
	}

	attack.settlement.operation.Status = "committed"
	attack.settlement.cleanupPending = true
	if _, err := attack.reconcileReservations(self); err != nil {
		t.Fatal(err)
	}
	cleaning, err := directory.handleGetRoomStatus(nil, "1001")
	if err != nil || cleaning["settling_tables"] != uint64(0) || cleaning["cleaning_tables"] != uint64(1) {
		t.Fatalf("待清理桌被提前移出统计: %v %v", cleaning, err)
	}
}

// TestReservationReconcileFailureKeepsEmptyTable 保护目录核对失败时空桌保留原预留，积压 Tick 退避，成功确认无预留后才退出。
func TestReservationReconcileFailureKeepsEmptyTable(t *testing.T) {
	service := newAttackService("table", landlordJournal{}, nil, "settlement")
	directory := newLandlordService(landlordJournal{}, "settlement")
	directory.tables.Add("table", 1)
	directory.tables.Reserve("table", table.Member{UserID: 1, LoginID: "login", Membership: "member"}, time.Now().Add(-time.Second))
	self := &tableCleanupContext{directory: directory, reconcileError: context.DeadlineExceeded}
	if err := service.handleTick(self); err != context.DeadlineExceeded || self.exited || directory.tables.TableFor(1) != "table" {
		t.Fatalf("核对未知时提前退出或释放预留: %v", err)
	}
	for range 8 {
		if err := service.handleTick(self); err != nil {
			t.Fatal(err)
		}
	}
	if self.reconcileCalls != 1 {
		t.Fatal("积压 Tick 重复等待目录")
	}
	self.reconcileError = nil
	service.reservationCheckAt = time.Time{}
	if err := service.handleTick(self); err != nil || !self.exited || directory.tables.TableFor(1) != "" || directory.tables.Len() != 0 || self.reconcileCalls != 2 {
		t.Fatalf("目录恢复后空桌没有退出: %v", err)
	}
}

// TestResolveRefreshesReservation 保护续期后的 Join 使用新身份，旧期限到期不释放新预留。
func TestResolveRefreshesReservation(t *testing.T) {
	service := newLandlordService(landlordJournal{}, "settlement")
	service.tables.Add("table", 1)
	now := time.Now()
	old := table.Member{UserID: 1, LoginID: "old-login", Membership: "old-member"}
	service.tables.Reserve("table", old, now.Add(-time.Second))
	if allowed, err := service.handleCheck(&tableCleanupContext{}, 1, old.LoginID, "table", old.Membership); err != nil || allowed {
		t.Fatal("过期 Join 未被拒绝")
	}
	reply, err := service.handleResolve(nil, 1, "new-login")
	if err != nil || reply["table_id"] != "table" {
		t.Fatalf("续期未返回原桌：%v %v", reply, err)
	}
	member := table.Member{UserID: 1, LoginID: "new-login", Membership: reply["membership"].(string)}
	soon, expired := now.Add(29*time.Second), time.Now().Add(reservationTimeout)
	if !service.tables.Reconcile("table", nil, soon) || !service.tables.Check("table", member, soon) {
		t.Fatal("旧预留期限影响了续期后的预留")
	}
	if service.tables.Reconcile("table", nil, expired) || service.tables.TableFor(1) != "" {
		t.Fatal("续期后的空座未在三十秒到期后回收")
	}
}

// TestReservationExpiryPreservesGameAndPendingSettlement 保护新登录预留过期时，进行中手牌及待结算三人身份不被回收。
func TestReservationExpiryPreservesGameAndPendingSettlement(t *testing.T) {
	for _, phase := range []string{"playing", "finished"} {
		t.Run(phase, func(t *testing.T) {
			service := newAttackService("table-test", landlordJournal{}, nil, "settlement")
			service.game = *testLandlordGame(t)
			service.game.Phase = phase
			if phase == "finished" {
				service.game.Winner = 0
				service.settlement.prepareOperation(service.game)
				service.settlement.retryAt = time.Now().Add(time.Hour)
			}
			directory := directoryForLandlordTables(service)
			player := service.game.Players[0]
			original := table.Member{UserID: player.UserID, LoginID: player.LoginID, Membership: player.Membership}
			replacement := table.Member{UserID: player.UserID, LoginID: "new-login", Membership: "new-member"}
			directory.tables.Reserve(service.game.tableID, replacement, time.Now().Add(-time.Second))
			before := service.game.view(1)
			self := &tableCleanupContext{directory: directory}
			if err := service.handleTick(self); err != nil {
				t.Fatal(err)
			}
			if self.exited || self.releaseCalls != 0 || !reflect.DeepEqual(before, service.game.view(1)) || !directory.tables.Check(service.game.tableID, original, time.Now()) || directory.tables.TableFor(2) != service.game.tableID || directory.tables.TableFor(3) != service.game.tableID {
				t.Fatal("过期回收改变了真实成员、手牌或原目录")
			}
			if phase == "finished" && !service.settlement.pending() {
				t.Fatal("待结算身份被当作过期预留清理")
			}
		})
	}
}
