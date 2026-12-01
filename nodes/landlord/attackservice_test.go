package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/table"
)

type tableCleanupContext struct {
	gsr.CommandContext
	directory         *landlordService
	exited            bool
	releaseError      error
	errorAfterRelease bool
	releaseCalls      int
	reconcileError    error
	reconcileCalls    int
}

var _ gsr.CommandContext = (*tableCleanupContext)(nil)

func (*tableCleanupContext) Source() runtime.ServiceID      { return 1 }
func (self *tableCleanupContext) Exit()                     { self.exited = true }
func (*tableCleanupContext) Logger() *logging.ServiceLogger { return nil }

// 单元上下文不连接远端；零值 Cluster 的推送失败不影响成员回收，实际推送由通信测试观察。
func (*tableCleanupContext) Cluster() *gsr.Cluster { return &gsr.Cluster{} }

func (self *tableCleanupContext) CallName(_ context.Context, name cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
	if name != landlordrpc.ServiceName {
		return nil, runtime.ErrUnknownCommand
	}
	if command == reconcileReservationsCommand {
		self.reconcileCalls++
		if self.reconcileError != nil {
			return nil, self.reconcileError
		}
		return self.directory.Handle(self, command, args...)
	}
	if command != landlordrpc.ReleaseCommand {
		return nil, runtime.ErrUnknownCommand
	}
	self.releaseCalls++
	if self.releaseError != nil && !self.errorAfterRelease {
		return nil, self.releaseError
	}
	value, err := self.directory.Handle(self, command, args...)
	if err == nil && self.releaseError != nil {
		return nil, self.releaseError
	}
	return value, err
}

func occupiedLandlordTable() (*attackService, *landlordService) {
	service := newAttackService("table-cleanup", landlordJournal{}, nil, "settlement")
	for i := range service.game.Players {
		uid, membership := uint64(i+1), fmt.Sprintf("member-%d", i)
		service.game.Players[i] = landlordPlayer{UserID: uid, LoginID: "login", AccessNode: "access", AgentName: "agent", Membership: membership}
	}
	return service, directoryForLandlordTables(service)
}

// directoryForLandlordTables 为直接创建的牌桌配套真实目录，不用通用后端冒充目录命令。
func directoryForLandlordTables(tables ...*attackService) *landlordService {
	directory := newLandlordService(landlordJournal{}, "settlement")
	for _, service := range tables {
		id := service.game.tableID
		directory.tables.Add(id, 0)
		members := make([]table.Member, 0, len(service.game.Players))
		now := time.Now()
		for _, player := range service.game.Players {
			if player.UserID == 0 {
				continue
			}
			member := table.Member{UserID: player.UserID, LoginID: player.LoginID, Membership: player.Membership}
			directory.tables.Reserve(id, member, now.Add(reservationTimeout))
			members = append(members, member)
		}
		if len(members) != 0 {
			directory.tables.Reconcile(id, members, now)
		}
		directory.tables.SetSealed(id, service.game.Phase != "waiting")
	}
	return directory
}

func detachedTable(t *testing.T) (*attackService, *tableCleanupContext) {
	t.Helper()
	service, directory := occupiedLandlordTable()
	service.game.Phase, service.game.Landlord = "playing", 0
	directory.tables.SetSealed(service.game.tableID, true)
	self := &tableCleanupContext{directory: directory}
	for _, player := range service.game.Players {
		if left, err := service.handleLeave(self, player.UserID, "login"); err != nil || !left {
			t.Fatalf("leave: %v %v", left, err)
		}
	}
	return service, self
}

// TestDetachedPlayerRequiresJoinToAct 保护离桌立即托管、旧连接失去操作权和重复离开幂等。
func TestDetachedPlayerRequiresJoinToAct(t *testing.T) {
	service, directory := occupiedLandlordTable()
	self := &tableCleanupContext{directory: directory}
	service.game.Phase = "playing"
	service.game.Players[0].Hand = []int64{3, 4}
	service.game.startTurn(time.Now())
	manualDeadline := service.game.Deadline
	if left, err := service.handleLeave(self, 1, "login"); err != nil || !left {
		t.Fatalf("离开失败：%v %v", left, err)
	}
	autoAt, revision := service.game.AutoAt, service.revision
	if !service.game.Players[0].Trustee || autoAt.IsZero() || !autoAt.Before(manualDeadline) || revision == 0 || self.releaseCalls != 0 {
		t.Fatal("离桌应立即托管并保留原座位")
	}
	if ok, err := service.handlePlay(self, 1, "login", service.game.Turn, []any{int64(3)}); ok || !errors.Is(err, errLandlordStale) {
		t.Fatalf("离桌后仍可出牌：%v %v", ok, err)
	}
	if ok, err := service.handleTrustee(self, 1, "login", true); ok || !errors.Is(err, errLandlordStale) {
		t.Fatalf("离桌后仍可切换托管：%v %v", ok, err)
	}
	if view, err := service.handleSnapshot(self, 1, "login"); view != nil || !errors.Is(err, errLandlordStale) {
		t.Fatalf("离桌后仍可读取手牌：%v %v", view, err)
	}
	if left, err := service.handleLeave(self, 1, "login"); err != nil || !left {
		t.Fatalf("离桌后重试失败：%v %v", left, err)
	}
	if service.game.AutoAt != autoAt || service.revision != revision {
		t.Fatal("重复离开刷新了托管时间或重复推送事件")
	}
}

// TestLeaveIsIdempotentForReleasedSeat 保护同桌仍在时重复离开成功，旧登录无法移除新登录。
func TestLeaveIsIdempotentForReleasedSeat(t *testing.T) {
	service, directory := occupiedLandlordTable()
	self := &tableCleanupContext{directory: directory}
	if left, err := service.handleLeave(self, 1, "login"); err != nil || !left {
		t.Fatalf("首次离开失败：%v %v", left, err)
	}
	if service.game.Players[0].UserID != 0 || directory.tables.TableFor(1) != "" || directory.tables.TableFor(2) != service.game.tableID || directory.tables.TableFor(3) != service.game.tableID {
		t.Fatal("首次离开未释放原座位或影响了同桌玩家")
	}
	revision := service.revision
	if left, err := service.handleLeave(self, 1, "login"); err != nil || !left {
		t.Fatalf("原座位已释放，重复离开应成功：%v %v", left, err)
	}
	if self.releaseCalls != 1 || service.revision != revision {
		t.Fatal("重复离开再次释放座位或生成事件")
	}

	if err := service.game.join(1, "new-login", "access", "new-agent", "new-member"); err != nil {
		t.Fatal(err)
	}
	before := service.game.Players[0]
	if left, err := service.handleLeave(self, 1, "login"); left || !errors.Is(err, errLandlordStale) {
		t.Fatalf("旧登录离开应被拒绝：%v %v", left, err)
	}
	after := service.game.Players[0]
	if after.LoginID != before.LoginID || after.AccessNode != before.AccessNode || after.AgentName != before.AgentName ||
		self.releaseCalls != 1 || service.revision != revision {
		t.Fatal("旧登录离开影响了新登录的座位")
	}
}

// TestLeaveFailureIsRetriedByPulse 保护释放未执行或回执丢失时已接纳离开、停止推送与准备，Pulse 退避后回收原成员。
func TestLeaveFailureIsRetriedByPulse(t *testing.T) {
	for _, afterRelease := range []bool{false, true} {
		name := "request_not_executed"
		if afterRelease {
			name = "reply_lost"
		}
		t.Run(name, func(t *testing.T) {
			service, directory := occupiedLandlordTable()
			for i := range service.game.Players {
				service.game.Players[i].Ready = true
			}
			self := &tableCleanupContext{directory: directory, releaseError: context.DeadlineExceeded, errorAfterRelease: afterRelease}
			if left, err := service.handleLeave(self, 1, "login"); err != nil || !left {
				t.Fatalf("本桌未接纳离开: left=%v err=%v", left, err)
			}
			ended := time.Now()
			player := service.game.Players[0]
			if player.UserID != 1 || player.AccessNode != "" || player.AgentName != "" || self.exited {
				t.Fatal("失败后未保留待回收成员或仍保留推送路由")
			}
			if service.game.markReady(1) {
				t.Fatal("已离开玩家的 Ready 仍触发发牌")
			}
			self.releaseError = nil
			for range 8 {
				if err := service.handleTick(self); err != nil {
					t.Fatal(err)
				}
			}
			if self.releaseCalls != 1 {
				t.Fatal("积压的 Pulse 未遵守回收退避")
			}
			time.Sleep(time.Until(ended.Add(1050 * time.Millisecond)))
			if err := service.handleTick(self); err != nil {
				t.Fatal(err)
			}
			if self.releaseCalls != 2 || service.game.Players[0].UserID != 0 || directory.tables.TableFor(1) != "" || directory.tables.TableFor(2) != service.game.tableID || directory.tables.TableFor(3) != service.game.tableID {
				t.Fatal("Pulse 未回收原成员，或重复减了目录人数")
			}
		})
	}
}

// TestDetachedTableReleasesMembersAtTerminal 保护进行中离开的成员在结算完成或全不叫回到等待后释放目录和空桌。
func TestDetachedTableReleasesMembersAtTerminal(t *testing.T) {
	for _, phase := range []string{"finished", "waiting"} {
		t.Run(phase, func(t *testing.T) {
			service, self := detachedTable(t)
			service.game.Phase = phase
			if phase == "finished" {
				service.game.Winner = 0
				service.settlement.prepareOperation(service.game)
				service.settlement.operation.Status = "committed"
			}
			if err := service.handleTick(self); err != nil {
				t.Fatal(err)
			}
			if !self.exited || self.directory.tables.Len() != 0 || self.directory.tables.TableFor(1) != "" || self.directory.tables.TableFor(2) != "" || self.directory.tables.TableFor(3) != "" {
				t.Fatalf("空桌未回收: exited=%v tables=%d", self.exited, self.directory.tables.Len())
			}
		})
	}
}

// TestDetachedMemberWaitsForNewJoin 保护新登录已经预留但尚未 Join 时，旧成员回收不删除新座位或提前退出桌。
func TestDetachedMemberWaitsForNewJoin(t *testing.T) {
	service, self := detachedTable(t)
	service.game.Phase, service.game.Winner = "finished", 0
	service.settlement.prepareOperation(service.game)
	service.settlement.operation.Status = "committed"
	newMember := table.Member{UserID: 1, LoginID: "new-login", Membership: "new-membership"}
	self.directory.tables.Reserve(service.game.tableID, newMember, time.Now().Add(reservationTimeout))
	if err := service.handleTick(self); err != nil {
		t.Fatal(err)
	}
	if self.exited || service.game.Players[0].UserID != 1 || !self.directory.tables.Check(service.game.tableID, newMember, time.Now()) || self.directory.tables.TableFor(2) != "" || self.directory.tables.TableFor(3) != "" {
		t.Fatal("旧清理影响了待加入的新成员")
	}
}

// TestDetachedTableKeepsPendingParticipants 保护成员提前离开后仍保留待确认结算的三人身份，确认后才能释放。
func TestDetachedTableKeepsPendingParticipants(t *testing.T) {
	service, self := detachedTable(t)
	service.game.Phase, service.game.Winner = "finished", 0
	service.settlement.prepareOperation(service.game)
	service.settlement.retryAt = time.Now().Add(time.Hour)
	if err := service.handleTick(self); err != nil {
		t.Fatal(err)
	}
	if self.exited || self.directory.tables.TableFor(1) != service.game.tableID || self.directory.tables.TableFor(2) != service.game.tableID || self.directory.tables.TableFor(3) != service.game.tableID || service.game.Players[0].UserID != 1 {
		t.Fatal("待确认结算的成员被提前回收")
	}
}

// TestEmptyTableWaitsOnlyForValidReservations 保护首次 Join 前或最后成员离开后的空桌等待有效预留，预留过期后一起回收。
func TestEmptyTableWaitsOnlyForValidReservations(t *testing.T) {
	service := newAttackService("new-table", landlordJournal{}, nil, "settlement")
	directory := newLandlordService(landlordJournal{}, "settlement")
	directory.tables.Add(service.game.tableID, 0)
	unjoined, err := directory.handleResolve(nil, 1, "login")
	if err != nil {
		t.Fatal(err)
	}
	self := &tableCleanupContext{directory: directory}
	if err := service.handleTick(self); err != nil || self.exited {
		t.Fatalf("首次 Join 前桌已退出: %v", err)
	}
	route, err := directory.handleResolve(nil, 2, "login")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.game.join(2, "login", "access", "agent", route["membership"].(string)); err != nil {
		t.Fatal(err)
	}
	if left, err := service.handleLeave(self, 2, "login"); err != nil || !left || self.exited {
		t.Fatalf("最后成员离开时忽略了其他预留: %v", err)
	}
	if err := service.handleTick(self); err != nil || self.exited {
		t.Fatalf("有效预留仍在时空桌退出: %v", err)
	}
	directory.tables.Reserve(service.game.tableID, table.Member{UserID: 1, LoginID: "login", Membership: unjoined["membership"].(string)}, time.Now().Add(-time.Second))
	service.reservationCheckAt = time.Time{}
	if err := service.handleTick(self); err != nil || !self.exited || directory.tables.TableFor(1) != "" || directory.tables.TableFor(2) != "" || directory.tables.Len() != 0 {
		t.Fatalf("过期预留没有释放空桌: %v", err)
	}
}
