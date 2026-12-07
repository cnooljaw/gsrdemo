package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	"github.com/cnooljaw/gsrdemo/common/table"
)

const reservationClaimID = "reservation-claim"

// reservationDirectoryProbe 只在目录回调内缩短尚未确认的预留期限。
type reservationDirectoryProbe struct {
	*landlordService
	members []table.Member
}

var _ gsr.Service = (*reservationDirectoryProbe)(nil)

func (probe *reservationDirectoryProbe) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == 98 || cmd == 99 {
		id := table.ID(args[0].(string))
		_, exists := probe.tables.Address(id)
		now := time.Now()
		confirmed := int64(0)
		for _, member := range probe.members {
			if probe.tables.Check(id, member, now.Add(reservationTimeout)) {
				confirmed++
			} else if cmd == 99 && probe.tables.TableFor(member.UserID) == id {
				probe.tables.Reserve(id, member, now.Add(-time.Second))
			}
		}
		return map[string]any{"exists": exists, "confirmed": confirmed}, nil
	}
	return probe.landlordService.Handle(self, cmd, args...)
}

type reservationTableProbe struct {
	*attackService
	joinDelay time.Duration
	joined    chan struct{}
}

var _ gsr.Service = (*reservationTableProbe)(nil)

func (*reservationTableProbe) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	_, err := self.CreateService(ctx, &landlordPulse{target: self.Self()})
	return err
}

func (probe *reservationTableProbe) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	value, err := probe.attackService.Handle(self, cmd, args...)
	if cmd == landlordattack.TableJoinGameCommand && err == nil && probe.joinDelay != 0 {
		close(probe.joined)
		time.Sleep(probe.joinDelay)
	}
	return value, err
}

// startReservationTable 先建立有效预留再启动牌桌，使首次 Pulse 与测试网络启动耗时无关。
func startReservationTable(t *testing.T, users int, login string, delay time.Duration) (map[cluster.NodeID]string, string, map[uint64]string, <-chan struct{}) {
	t.Helper()
	const room = "reservation-table"
	directory := newLandlordTestDirectory("settlement")
	probe := &reservationDirectoryProbe{landlordService: directory}
	memberships := make(map[uint64]string)
	claims := make(map[uint64]string)
	for uid := uint64(1); uid <= uint64(users); uid++ {
		membership, err := identifier("seat-")
		if err != nil {
			t.Fatal(err)
		}
		memberships[uid] = membership
		claims[uid] = reservationClaimID
		probe.members = append(probe.members, table.Member{UserID: uid, LoginID: login, Membership: membership})
	}
	fixture := &landlordTestDirectory{Service: probe, bind: func(ids map[string]runtime.ServiceID) {
		directory.tables.Add(room, ids[room])
		for _, member := range probe.members {
			directory.tables.Reserve(room, member, time.Now().Add(reservationTimeout))
		}
	}}
	joined := make(chan struct{})
	table := &reservationTableProbe{attackService: newAttackService(room, landlordJournal{}, nil, "settlement"), joinDelay: delay, joined: joined}
	table.roomID, table.instance = landlordTestRoom, landlordTestInstance
	routes := make(map[cluster.NodeID]string)
	startClaimTestOnline(t, routes, claims)
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: fixture, room: table})
	return routes, room, memberships, joined
}

// TestUnjoinedReservationReclaimsLiveTable 保护明确拒绝和完全未发 Join 的预留到期后释放目录与空桌，迟到 Join 不能复活旧预留。
func TestUnjoinedReservationReclaimsLiveTable(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		name, login := "join_never_sent", "login"
		if rejected {
			name, login = "join_rejected", "old-login"
		}
		t.Run(name, func(t *testing.T) {
			routes, room, memberships, _ := startReservationTable(t, 3, login, 0)
			if rejected {
				for uid := uint64(1); uid <= 3; uid++ {
					_, err := landlordTestRPC(t, routes, "landlord", room, landlordattack.TableJoinGameCommand, uid, login, "access-01", "agent", memberships[uid], reservationClaimID, false)
					if !errors.Is(err, errLandlordStale) {
						t.Fatalf("未明确拒绝旧登录: %v", err)
					}
				}
			}
			landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, 99, room)
			if !rejected {
				_, err := landlordTestRPC(t, routes, "landlord", room, landlordattack.TableJoinGameCommand, uint64(1), login, "access-01", "agent", memberships[1], reservationClaimID, false)
				if !errors.Is(err, errLandlordStale) && !errors.Is(err, runtime.ErrServiceNotFound) && !errors.Is(err, runtime.ErrServiceClosed) {
					t.Fatalf("迟到 Join 没有被拒绝: %v", err)
				}
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				_, err := landlordTestRPC(t, routes, "landlord", room, landlordattack.TableSnapshotCommand, uint64(1), login)
				if errors.Is(err, runtime.ErrServiceNotFound) || errors.Is(err, runtime.ErrServiceClosed) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("过期空桌未退出: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			view := landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, 98, room).(map[string]any)
			if view["exists"] != false || view["confirmed"] != int64(0) {
				t.Fatal("空桌退出却残留目录预留")
			}
			landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, landlordrpc.ResolveCommand, uint64(4), "login")
		})
	}
}

// TestTimedOutJoinKeepsActualMember 保护 Join 已执行但真实 Call 超时后，Pulse 仍依据实际成员确认入座，不按过期预留删除。
func TestTimedOutJoinKeepsActualMember(t *testing.T) {
	routes, room, memberships, joined := startReservationTable(t, 1, "login", 1500*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	caller := &landlordTestCaller{ctx: ctx, cancel: cancel, node: "landlord", name: room, cmd: landlordattack.TableJoinGameCommand,
		args: []any{uint64(1), "login", "access-01", "agent", memberships[1], reservationClaimID, false}}
	if err := gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}, caller); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(caller.err, context.DeadlineExceeded) {
		t.Fatalf("Join 没有发生真实等待超时: %v", caller.err)
	}
	select {
	case <-joined:
	default:
		t.Fatal("测试 Join 未在超时前实际完成")
	}
	landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, 99, room)
	view := landlordTestValue(t, routes, "landlord", room, landlordattack.TableSnapshotCommand, uint64(1), "login").(map[string]any)
	if len(view["players"].([]any)) != 1 {
		t.Fatal("Call 超时后的真实成员被删除")
	}
	directory := landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, 98, room).(map[string]any)
	if directory["exists"] != true || directory["confirmed"] != int64(1) {
		t.Fatal("实际入座没有解除预留期限")
	}
}
