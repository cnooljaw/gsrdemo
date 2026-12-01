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
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

// TestTableSnapshotOwnsWireValues 保护快照公开牌面和本人暗手不引用牌桌状态。
func TestTableSnapshotOwnsWireValues(t *testing.T) {
	table := &attackService{started: true}
	table.game.hands[0] = []byte{0x11}
	table.game.hands[1] = []byte{0x12}
	table.game.flowers[0] = []byte{0x41}
	table.game.melds[0] = []meld{{action: concealedKong, source: 0, tiles: []byte{5, 5, 5, 5}}}
	view := table.snapshot(1)
	hand := view["hand"].([]any)
	area := view["seat_tiles"].([]any)[0].(map[string]any)
	flowers := area["flowers"].([]any)
	tiles := area["melds"].([]any)[0].(map[string]any)["tiles"].([]any)
	if len(hand) != 1 || hand[0] != int64(0x12) || flowers[0] != int64(0x41) || tiles[0] != int64(5) {
		t.Fatalf("快照未返回本人的暗手和其他座位的公开牌：%v", view)
	}
	hand[0], flowers[0], tiles[0] = int64(0), int64(0), int64(0)
	if table.game.hands[1][0] != 0x12 || table.game.flowers[0][0] != 0x41 || table.game.melds[0][0].tiles[0] != 5 {
		t.Fatal("修改快照改变了牌桌状态")
	}
}

// TestResumeManualControlRespectsDeadline 保护解除托管时遵循原人工轮次截止时间。
func TestResumeManualControlRespectsDeadline(t *testing.T) {
	for _, path := range []string{"恢复人工操作", "主动取消"} {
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
				table := &attackService{started: true, game: round{
					turn: 1, deadline: deadline, lastDraw: 5, wall: []byte{8},
					hands: [seatCount][]byte{{5, 9}, {0x31}},
				}}
				table.game.setTrustee(0, true, now.Add(-time.Second))
				if path == "恢复人工操作" {
					table.game.resumeManualControl(0, now)
				} else {
					if ok, err := table.handleTrustee(nil, 0, false); !ok || err != nil {
						t.Fatalf("主动取消未确认：%v %v", ok, err)
					}
					revision := table.game.revision
					if ok, err := table.handleTrustee(nil, 0, false); !ok || err != nil || table.game.revision != revision {
						t.Fatalf("重复取消未幂等：%v %v", ok, err)
					}
				}
				game := &table.game
				turn := game.currentTurn()
				if game.trustees[0] || game.end != nil {
					t.Fatalf("未解除托管：%+v", turn)
				}
				if tc.period > 0 {
					if !turn.discard || turn.turn != 1 || turn.active != 0 || !turn.deadline.Equal(deadline) || len(game.out[0]) != 0 {
						t.Fatalf("未到期时没有交回原轮次：%+v", turn)
					}
				} else if turn.turn != 2 || turn.active != 1 || !slices.Equal(game.out[0], []byte{5}) || !turn.deadline.After(now) {
					t.Fatalf("已到期的轮次未在解除托管前推进：%+v", turn)
				}
			})
		}
	}
}

// TestAttackServicePulsePlaysForTrustee 保护命令进入真实邮箱后，由 Pulse 代打并更新可读取的快照。
func TestAttackServicePulsePlaysForTrustee(t *testing.T) {
	table := newAttackService("", defaultRoomRules, settlementJournal{})
	game, err := dealRound(wallWith(t, map[int]byte{52: 0x37}), 0, 0x31)
	if err != nil {
		t.Fatal(err)
	}
	table.game, table.started = game, true
	table.game.startPlay(time.Now())
	table.players[0] = tablePlayer{Member: gametable.Member{UserID: 7, LoginID: "login"}, access: "access-01"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	verified := false
	err = gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}}, fixtureMain{onStart: func(ctx context.Context, self gsr.ServiceContext) error {
		id, err := self.CreateService(ctx, table)
		if err != nil {
			return err
		}
		if _, err := self.Call(ctx, id, tableTrusteeCommand, uint64(7), "login", true); err != nil {
			return err
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			value, err := self.Call(ctx, id, tableSnapshotCommand, uint64(7), "login")
			if err != nil {
				return err
			}
			view := value.(map[string]any)
			if out := view["discards"].([]any)[0].([]any); len(out) != 0 {
				if out[0] != int64(0x37) || view["trustees"].([]any)[0] != true {
					return fmt.Errorf("托管未按预期出牌：%v", view)
				}
				verified = true
				self.Exit()
				cancel()
				return nil
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}})
	if !verified || (err != nil && !errors.Is(err, context.Canceled)) {
		t.Fatalf("托管 Pulse 验证失败：%v", err)
	}
}
