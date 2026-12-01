package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

const testReadOfflineTableCommand runtime.CommandID = 100

type reclaimTable struct{ *attackService }

func (table reclaimTable) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == testReadOfflineTableCommand {
		return table.snapshot(0), nil
	}
	return table.attackService.Handle(self, cmd, args...)
}

func startReclaimTable(ctx context.Context, self gsr.ServiceContext, table *attackService) (runtime.ServiceID, error) {
	d := newDirectory(defaultRoomRules, settlementJournal{})
	var members [seatCount]gametable.Member
	for seat, player := range table.players {
		members[seat] = player.Member
	}
	id, err := self.CreateService(ctx, reclaimTable{table})
	if err != nil {
		return 0, err
	}
	d.tables.Add(table.tableID, id)
	for _, member := range members {
		d.tables.Reserve(table.tableID, member, time.Now().Add(reservationTimeout))
	}
	d.tables.Reconcile(table.tableID, members[:], time.Now())
	d.tables.SetSealed(table.tableID, true)
	directoryID, err := self.CreateService(ctx, d)
	if err != nil {
		return 0, err
	}
	return id, self.Node().RegisterService(directoryName, directoryID)
}

func rejoinFixtureSeat(ctx context.Context, self gsr.ServiceContext, id runtime.ServiceID, uid uint64) (map[string]any, error) {
	value, err := self.CallName(ctx, directoryName, resolveCommand, uid, "new")
	if err != nil {
		return nil, err
	}
	route := value.(map[string]any)
	value, err = self.Call(ctx, id, tableJoinCommand, uid, "new", "access-01", "agent", route["membership"])
	if err != nil {
		return nil, err
	}
	return value.(map[string]any), nil
}

// TestAllOfflineTableContinuesToRoundEnd 保护四人局中离开后牌桌仍由 Pulse 推进，并保留原桌成员。
func TestAllOfflineTableContinuesToRoundEnd(t *testing.T) {
	routes := make(map[cluster.NodeID]string)
	startDirectoryFixture(t, routes, "online", onlinerpc.ServiceName, &claimDirectoryBackend{
		directoryBackend: directoryBackend{logins: map[uint64]string{1: "new"}},
		claims:           map[uint64]string{1: "in-round"},
	})
	attack := newAttackService("original", defaultRoomRules, settlementJournal{})
	attack.started = true
	for seat := range attack.players {
		attack.players[seat] = tablePlayer{Member: gametable.Member{UserID: uint64(seat + 1), LoginID: "old", Membership: fmt.Sprintf("seat-%d", seat)}, access: "access-01", agent: "agent"}
	}
	attack.players[0].claimID = "in-round"
	// 下一次摸牌耗尽牌墙，终局必须由离线后的自动出牌触发。
	attack.game = round{
		turn: 1, deadline: time.Now().Add(discardPeriod), lastDraw: 5,
		hands: [seatCount][]byte{{5, 9}, {0x31}, {0x32}, {0x33}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}
	verified := false
	err := gsr.Run(ctx, cfg, fixtureMain{onStart: func(ctx context.Context, self gsr.ServiceContext) error {
		id, err := startReclaimTable(ctx, self, attack)
		if err != nil {
			return err
		}
		for uid := uint64(1); uid <= seatCount; uid++ {
			if left, err := self.Call(ctx, id, tableLeaveCommand, uid, "old"); err != nil || left != true {
				return fmt.Errorf("玩家 %d 离开未确认：%v %v", uid, left, err)
			}
		}
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			value, err := self.Call(ctx, id, testReadOfflineTableCommand)
			if err != nil {
				return err
			}
			view := value.(map[string]any)
			if !reflect.DeepEqual(view["trustees"], []any{true, true, true, true}) {
				return fmt.Errorf("四个离线座位未进入托管：%v", view["trustees"])
			}
			if view["phase"] == "finished" {
				if view["round_end"].(map[string]any)["kind"] != "draw" || !reflect.DeepEqual(view["discards"].([]any)[0], []any{int64(5)}) {
					return fmt.Errorf("未由托管出牌推进至流局：%+v", view)
				}
				break
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		scene, err := resumeClaimedDhmjSeat(ctx, self, id, 1, "in-round")
		if err != nil {
			return err
		}
		if scene["table_id"] != string(attack.tableID) || scene["phase"] != "finished" || len(scene["players"].([]any)) != seatCount {
			return fmt.Errorf("全员离线后丢失原桌成员：%v", scene)
		}
		verified = true
		self.Exit()
		cancel()
		return nil
	}})
	if !verified || (err != nil && !errors.Is(err, context.Canceled)) {
		t.Fatalf("全员离线联调未通过：%v", err)
	}
}

// TestSettledTableClosesAfterRejoinAndLeave 保护在线玩家收到本人回执、离线玩家重登恢复及空桌退出。
func TestSettledTableClosesAfterRejoinAndLeave(t *testing.T) {
	routes := make(map[cluster.NodeID]string)
	startDirectoryFixture(t, routes, "online", onlinerpc.ServiceName, &claimDirectoryBackend{
		directoryBackend: directoryBackend{logins: map[uint64]string{1: "new", 2: "new", 3: "new", 4: "new"}},
		claims:           map[uint64]string{2: "read-result"},
	})
	pushes := make(chan []any, seatCount)
	startDirectoryFixture(t, routes, "access-01", "agent", agentPushSink{command: accessagent.DhmjSettlementPushCommand, received: pushes, includeRoundEnd: true})
	attack := newAttackService("original", defaultRoomRules, settlementJournal{})
	attack.started = true
	var users [seatCount]uint64
	for seat := range users {
		uid := uint64(seat + 1)
		users[seat] = uid
		player := &attack.players[seat]
		player.Member = gametable.Member{UserID: uid, LoginID: "old", Membership: fmt.Sprintf("seat-%d", seat)}
		if seat == 0 || seat == seatCount-1 {
			player.access, player.agent = "access-01", "agent"
			player.LoginID = fmt.Sprintf("current-%d", uid)
		}
	}
	attack.players[1].claimID = "read-result"
	end := roundEnd{kind: draw, dealer: 0}
	op, err := newRoundOperation(users, defaultRoomRules, end)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := op.receipt(drawReceipt(op))
	if err != nil {
		t.Fatal(err)
	}
	attack.game.end = &end
	attack.game.flowers[0] = []byte{0x41, 0x42}
	attack.game.melds[0] = []meld{{action: concealedKong, source: 0, tiles: []byte{5, 5, 5, 5}}}
	seatZeroTiles := map[string]any{
		"flowers": []any{int64(0x41), int64(0x42)},
		"melds": []any{map[string]any{
			"kind": "concealed_kong", "source_seat": int64(0), "tiles": []any{int64(5), int64(5), int64(5), int64(5)},
		}},
	}
	attack.settlement = &roundSettlement{operation: op, receipt: &receipt, cleared: true}
	oldID := attack.tableID
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var verified bool
	err = gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}, fixtureMain{
		onStart: func(ctx context.Context, self gsr.ServiceContext) error {
			id, err := startReclaimTable(ctx, self, attack)
			if err != nil {
				return err
			}
			for _, seat := range []int{0, seatCount - 1} {
				want := []any{fmt.Sprintf("current-%d", users[seat]), map[string]any{
					"table_id": string(oldID), "revision": uint64(1), "round_end": end.wire(),
				}}
				select {
				case got := <-pushes:
					if !reflect.DeepEqual(got, want) {
						return fmt.Errorf("终局裁决没有先于资金回执发出：%v", got)
					}
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			for _, seat := range []int{0, seatCount - 1} {
				want := []any{fmt.Sprintf("current-%d", users[seat]), map[string]any{
					"table_id":   string(oldID),
					"settlement": receipt[seat].wire(op.ID),
				}}
				select {
				case got := <-pushes:
					if !reflect.DeepEqual(got, want) {
						return fmt.Errorf("定海麻将结算推送错误：%v，预期 %v", got, want)
					}
				case <-ctx.Done():
					return fmt.Errorf("座位 %d 未收到结算推送：%w", seat, ctx.Err())
				}
			}
			for _, uid := range users {
				var snapshot map[string]any
				if uid == 2 {
					snapshot, err = resumeClaimedDhmjSeat(ctx, self, id, uid, "read-result")
				} else {
					snapshot, err = rejoinFixtureSeat(ctx, self, id, uid)
				}
				if err != nil {
					return err
				}
				silver, _ := snapshot["settlement"].(map[string]any)
				if snapshot["table_id"] != string(oldID) || silver["status"] != "committed" || silver["user_id"] != uid {
					return fmt.Errorf("重登未返回原桌的本人结算：%v", snapshot)
				}
				if !reflect.DeepEqual(snapshot["round_end"], end.wire()) {
					return fmt.Errorf("重登未恢复终局裁决：%v", snapshot["round_end"])
				}
				// 第一座离开后，其副露和花牌仍是本局的公开牌面。
				areas, _ := snapshot["seat_tiles"].([]any)
				if len(areas) != seatCount || !reflect.DeepEqual(areas[0], seatZeroTiles) {
					return fmt.Errorf("重登未恢复四个座位的公开牌面：%v", areas)
				}
				if _, err := self.Call(ctx, id, tableLeaveCommand, uid, "old"); !errors.Is(err, errStaleLogin) {
					return fmt.Errorf("旧登录未被拒绝：%v", err)
				}
				if uid == 2 {
					if _, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, 90, uid, true); err != nil {
						return err
					}
					if _, err := self.Call(ctx, id, tableLeaveCommand, uid, "new"); !errors.Is(err, runtime.ErrCallTimeout) {
						return fmt.Errorf("释放结果未知却返回离桌成功：%v", err)
					}
					if _, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, 90, uid, false); err != nil {
						return err
					}
				}
				if _, err := self.Call(ctx, id, tableLeaveCommand, uid, "new"); err != nil {
					return err
				}
				if uid == 2 {
					value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "new")
					if err != nil || value != nil {
						return fmt.Errorf("查看回执后离桌未释放游戏占用：%v %v", value, err)
					}
				}
			}
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for {
				_, err := self.Call(ctx, id, testReadOfflineTableCommand)
				if errors.Is(err, runtime.ErrServiceNotFound) || errors.Is(err, runtime.ErrServiceClosed) ||
					errors.Is(err, runtime.ErrServiceStopping) {
					break
				}
				if err != nil {
					return err
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					return fmt.Errorf("最后一人离开后牌桌仍可调用：%w", ctx.Err())
				}
			}
			route, err := self.CallName(ctx, directoryName, resolveCommand, users[0], "new")
			if err != nil {
				return err
			}
			if route.(map[string]any)["table_id"] == string(oldID) {
				return fmt.Errorf("释放后仍分配到原桌：%v", route)
			}
			verified = true
			self.Exit()
			cancel()
			return nil
		},
	})
	if !verified || (err != nil && !errors.Is(err, context.Canceled)) {
		t.Fatalf("麻将空桌回收联调未通过：%v", err)
	}
}

// TestDisconnectedSeatExpiryStartsAtReceipt 保护结算前保留离线成员，回执确认满 30 秒才回收。
func TestDisconnectedSeatExpiryStartsAtReceipt(t *testing.T) {
	service := &attackService{started: true, game: round{end: &roundEnd{kind: draw}}}
	now := time.Now()
	player := tablePlayer{Member: gametable.Member{UserID: 1}}
	if service.seatExpired(player, now.Add(time.Hour)) {
		t.Fatal("终局尚未结算就回收了离线座位")
	}
	service.settledAt = now
	if service.seatExpired(player, now.Add(rejoinGrace-time.Nanosecond)) ||
		!service.seatExpired(player, now.Add(rejoinGrace)) {
		t.Fatal("离线座位的重登窗口边界错误")
	}
	player.access = "access-01"
	if service.seatExpired(player, now.Add(time.Hour)) {
		t.Fatal("回收了在线座位")
	}
}
