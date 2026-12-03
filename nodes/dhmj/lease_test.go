package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
)

type leaseTestContext struct {
	gsr.CommandContext
	source   runtime.ServiceID
	deadline time.Time
}

func (self leaseTestContext) Source() runtime.ServiceID { return self.source }

func (self leaseTestContext) CallName(_ context.Context, name cluster.ServiceName, command runtime.CommandID, _ ...any) (any, error) {
	if name != directoryName || command != reconcileReservationsCommand {
		return nil, runtime.ErrUnknownCommand
	}
	if !leaseValid(self.deadline, time.Now()) {
		return nil, errNodeLeaseExpired
	}
	return reservationReconciliation{occupied: true, deadline: self.deadline}, nil
}

// TestExpiredLeaseStopsDhmjTable 保护过期牌桌不接受操作、不推进托管，也不发起新的结算。
func TestExpiredLeaseStopsDhmjTable(t *testing.T) {
	expired := time.Now().Add(-time.Second)
	table := newAttackService("table-old", defaultRoomRules, settlementJournal{})
	table.leaseDeadline, table.pulse, table.started = expired, 1, true
	table.game = round{
		turn: 1, deadline: expired, lastDraw: 5, trustees: [seatCount]bool{true},
		hands: [seatCount][]byte{{5, 9}, {0x31}, {0x32}, {0x33}},
	}
	self := leaseTestContext{source: table.pulse, deadline: expired}
	for _, cmd := range []runtime.CommandID{tableReadyCommand, tableDiscardCommand, tableTickCommand} {
		if _, err := table.Handle(self, cmd); !errors.Is(err, errNodeLeaseExpired) {
			t.Fatalf("租约过期仍处理命令 %d：%v", cmd, err)
		}
	}
	if table.game.turn != 1 || table.game.end != nil || len(table.game.hands[0]) != 2 {
		t.Fatal("过期 Tick 推进了原牌局")
	}
	if err := (&roundSettlement{}).deliver(nil, settlementJournal{}, expired); !errors.Is(err, errNodeLeaseExpired) {
		t.Fatalf("过期结算仍尝试访问存储：%v", err)
	}
	renewed := time.Now().Add(time.Minute)
	table.nextDirectoryCheck = time.Time{}
	self.deadline = renewed
	if _, err := table.Handle(self, tableTickCommand); err != nil || table.leaseDeadline != renewed {
		t.Fatalf("牌桌没能从同进程目录取得已确认的续约：%v", err)
	}
}

// TestDhmjDirectoryLeaseUpdatesRequireCurrentMain 保护其他本地 Service 和已过期的目录无法续期。
func TestDhmjDirectoryLeaseUpdatesRequireCurrentMain(t *testing.T) {
	directory := newDirectory(defaultRoomRules, settlementJournal{})
	directory.leaseOwner = 1
	directory.leaseDeadline = time.Now().Add(time.Minute)
	newDeadline := directory.leaseDeadline.Add(time.Minute)
	if _, err := directory.Handle(leaseTestContext{source: 2}, updateNodeLeaseCommand, newDeadline); !errors.Is(err, runtime.ErrUnknownCommand) {
		t.Fatalf("其他 Service 更新了目录租约：%v", err)
	}
	owner := leaseTestContext{source: 1}
	if _, err := directory.Handle(owner, updateNodeLeaseCommand, newDeadline); err != nil || directory.leaseDeadline != newDeadline {
		t.Fatalf("MainService 未能确认续约：%v", err)
	}
	directory.leaseDeadline = time.Now().Add(-time.Second)
	if _, err := directory.Handle(owner, updateNodeLeaseCommand, newDeadline); !errors.Is(err, errNodeLeaseExpired) {
		t.Fatalf("迟到的更新重新开放已过期的目录：%v", err)
	}
	if _, err := directory.Handle(owner, resolveCommand, uint64(1), "login"); !errors.Is(err, errNodeLeaseExpired) {
		t.Fatalf("已过期的目录仍可选桌：%v", err)
	}
}
