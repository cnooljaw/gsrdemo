package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
)

// TestTableSnapshotClonesSeatTiles 保护跨 Service 快照的花牌、副露及副露中的牌不引用牌桌状态。
func TestTableSnapshotClonesSeatTiles(t *testing.T) {
	table := &attackService{}
	table.game.hands[1] = []byte{0x12}
	table.game.flowers[0] = []byte{0x41}
	table.game.melds[0] = []meld{{action: concealedKong, source: 0, tiles: []byte{5, 5, 5, 5}}}
	view, err := table.handleSnapshot(nil, 1)
	if err != nil || !slices.Equal(view.Hand, []byte{0x12}) ||
		!slices.Equal(view.Flowers[0], []byte{0x41}) || len(view.Melds[0]) != 1 ||
		!slices.Equal(view.Melds[0][0].tiles, []byte{5, 5, 5, 5}) {
		t.Fatalf("快照未返回本人的暗手和其他座位的公开牌：%+v %v", view, err)
	}
	view.Flowers[0][0] = 0
	view.Melds[0][0].tiles[0] = 0
	view.Melds[0][0].action = pong
	got := table.game.melds[0][0]
	if table.game.flowers[0][0] != 0x41 || got.tiles[0] != 5 || got.action != concealedKong {
		t.Fatal("修改快照改变了牌桌里的花牌或副露")
	}
}

const (
	testObserveCommand runtime.CommandID = iota + 1
	testEnableTrusteeCommand
)

type rejoinTestContext struct{ gsr.CommandContext }

func (rejoinTestContext) Source() runtime.ServiceID { return 1 }
func (rejoinTestContext) Send(runtime.ServiceID, runtime.CommandID, ...any) error {
	return nil
}

// TestResumeManualControlRespectsDeadline 保护重登和主动取消托管都按人工截止时间恢复操作。
func TestResumeManualControlRespectsDeadline(t *testing.T) {
	for _, path := range []string{"重登", "主动取消"} {
		for _, tc := range []struct {
			name   string
			period time.Duration
		}{
			{"原人工轮次仍有效", time.Minute},
			{"原人工轮次已到期", -time.Minute},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				now := time.Now()
				deadline := now.Add(tc.period)
				table := &attackService{directory: 1, game: round{
					turn: 1, deadline: deadline, lastDraw: 5, wall: []byte{8},
					hands: [seatCount][]byte{{5, 9}, {0x31}},
				}}
				table.game.setTrustee(0, true, now.Add(-time.Second))
				self := rejoinTestContext{}
				var view tableView
				var err error
				if path == "重登" {
					view, err = table.handleRejoin(self, 0, "new-login")
				} else {
					if ok, err := table.handleTrustee(self, 0, false); !ok || err != nil {
						t.Fatalf("主动取消未确认：%v %v", ok, err)
					}
					view, err = table.handleSnapshot(self, 0)
					if ok, err := table.handleTrustee(self, 0, false); !ok || err != nil || table.game.revision != view.Revision {
						t.Fatalf("重复取消未幂等：%v %v", ok, err)
					}
				}
				if err != nil || view.Trustees[0] || view.Finished {
					t.Fatalf("未解除托管：%+v %v", view, err)
				}
				if tc.period > 0 {
					if !view.CanDiscard || view.Turn != 1 || view.Active != 0 || !view.Deadline.Equal(deadline) || len(view.Out[0]) != 0 {
						t.Fatalf("未到期时没有交回原轮次：%+v", view)
					}
				} else if view.CanDiscard || view.Turn != 2 || view.Active != 1 || !slices.Equal(view.Out[0], []byte{5}) ||
					!view.Deadline.After(now) {
					t.Fatalf("已到期的轮次未在解除托管前推进：%+v", view)
				}
			})
		}
	}
}

type tableTestMain struct {
	table           *attackService
	id              runtime.ServiceID
	done            chan error
	discard         roundEvent
	trustee         roundEvent
	initialRevision uint64
	turnEvent       roundEvent
	discardTurn     uint64
}

func (m *tableTestMain) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	m.table.directory = self.Self()
	id, err := self.CreateService(ctx, m.table)
	if err != nil {
		return err
	}
	m.id = id
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	first, err := self.Call(ctx, id, tableSnapshotCommand, 0)
	if err != nil {
		return err
	}
	view := first.(tableView)
	if len(view.Hand) != 14 || view.HandCounts[1] != 13 || view.Active != 0 || view.Turn == 0 {
		return errors.New("庄家没有正确开局")
	}
	m.discardTurn = view.Turn
	m.initialRevision = view.Revision
	if view.SelfAction {
		m.discardTurn++ // 托管放弃自选窗口后才进入出牌轮次。
	}
	view.Hand[0] = 0xff
	second, err := self.Call(ctx, id, tableSnapshotCommand, 0)
	if err != nil {
		return err
	}
	if second.(tableView).Hand[0] == 0xff {
		return errors.New("快照泄漏暗手引用")
	}
	_, err = self.After(0, testEnableTrusteeCommand)
	return err
}

func (m *tableTestMain) OnStop(context.Context) error { return nil }

func (m *tableTestMain) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == tableEventCommand && self.Source() == m.id {
		event := args[1].(roundEvent)
		switch event.kind {
		case trusteeEvent:
			m.trustee = event
		case discardEvent:
			m.discard = event
		case turnEvent:
			m.turnEvent = event
		}
		return nil, nil
	}
	if cmd == testEnableTrusteeCommand {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := self.Call(ctx, m.id, tableTrusteeCommand, uint64(7), "login", true); err != nil {
			return nil, err
		}
		_, err := self.After(100*time.Millisecond, testObserveCommand)
		return nil, err
	}
	if cmd != testObserveCommand {
		return nil, runtime.ErrUnknownCommand
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	value, err := self.Call(ctx, m.id, tableSnapshotCommand, 1)
	if err != nil {
		return nil, err
	}
	view := value.(tableView)
	if len(view.Out[0]) == 0 || m.discard.revision == 0 || m.turnEvent.revision <= m.discard.revision {
		_, err := self.After(100*time.Millisecond, testObserveCommand)
		return nil, err
	}
	if view.Out[0][0] != 0x37 || !view.Trustees[0] || len(view.Hand) != view.HandCounts[1] ||
		view.Revision != m.turnEvent.revision || m.turnEvent.operation.state.phase != view.OperationPhase ||
		m.discard.revision <= m.initialRevision ||
		m.discard.turn != m.discardTurn || m.discard.seat != 0 || m.discard.tile != 0x37 {
		m.done <- errors.New("Pulse 未用托管推进，或快照含错误座位的手牌")
	} else if m.trustee.revision != m.initialRevision+1 || m.trustee.revision >= m.discard.revision ||
		m.trustee.seat != 0 || !m.trustee.trustee {
		m.done <- fmt.Errorf("错误的托管事件：%+v，开局序号 %d，出牌序号 %d", m.trustee, m.initialRevision, m.discard.revision)
	} else {
		m.done <- nil
	}
	self.Exit()
	return nil, nil
}

// TestAttackServiceRunsOwnTable 保护真实 GSR 邮箱、Timer 托管推进及快照所有权。
func TestAttackServiceRunsOwnTable(t *testing.T) {
	wall := wallWith(t, map[int]byte{52: 0x37})
	table, err := newAttackService(wall, 0, 0x31)
	if err != nil {
		t.Fatal(err)
	}
	table.users[0], table.logins[0] = 7, "login"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	run := make(chan error, 1)
	go func() {
		run <- gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}}, &tableTestMain{table: table, done: done})
	}()
	select {
	case err := <-done:
		cancel()
		<-run
		if err != nil {
			t.Fatal(err)
		}
	case err := <-run:
		t.Fatalf("牌桌提前退出：%v", err)
	case <-ctx.Done():
		cancel()
		t.Fatalf("牌桌未按时推进：%v", ctx.Err())
	}
}
