package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	dhmjrpc "github.com/cnooljaw/gsrdemo/common/rpc/dhmj"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/rpc/settlementread"
)

const dhmjTestRoom, dhmjTestInstance = "2001", "fixture"

func newTestRoomService() *roomService {
	return newRoomService(defaultRoomRules, settlementJournal{}, "dhmj", dhmjTestRoom, dhmjTestInstance)
}

type fixtureMain struct {
	onStart func(context.Context, gsr.ServiceContext) error
}

func (m fixtureMain) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	return m.onStart(ctx, self)
}

func (fixtureMain) Handle(gsr.CommandContext, runtime.CommandID, ...any) (any, error) {
	return nil, runtime.ErrUnknownCommand
}

func (fixtureMain) OnStop(context.Context) error { return nil }

type directoryBackend struct{ logins map[uint64]string }

func (directoryBackend) OnStart(context.Context, gsr.ServiceContext) error { return nil }
func (directoryBackend) OnStop(context.Context) error                      { return nil }

func (b directoryBackend) Handle(_ gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	uid := args[0].(uint64)
	if b.logins == nil && cmd == settlementread.GetBalanceCommand {
		return map[string]any{"user_id": uid, "amount": int64(3000)}, nil
	}
	switch cmd {
	case onlinerpc.BindCommand:
		b.logins[uid] = args[1].(string)
		return nil, nil
	case onlinerpc.LookupCommand:
		return map[string]any{"login_id": b.logins[uid], "access_node": "access-01", "agent_name": "agent"}, nil
	default:
		return nil, runtime.ErrUnknownCommand
	}
}

func startDirectoryFixture(t *testing.T, routes map[cluster.NodeID]string, node cluster.NodeID, name cluster.ServiceName, service gsr.Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	address := make(chan string, 1)
	nodes := map[cluster.NodeID]string{node: "127.0.0.1:0"}
	for id, addr := range routes {
		nodes[id] = addr
	}
	cfg := gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: nodes}}
	go func() {
		done <- gsr.Run(ctx, cfg, fixtureMain{onStart: func(ctx context.Context, self gsr.ServiceContext) error {
			id, err := self.CreateService(ctx, service)
			if err != nil {
				return err
			}
			if err := self.Node().RegisterService(name, id); err != nil {
				return err
			}
			if err := self.Node().OpenCluster(node); err != nil {
				return err
			}
			address <- self.Node().ClusterListenAddress()
			self.Exit()
			return nil
		}})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("节点未退出")
		}
	})
	select {
	case addr := <-address:
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatal(err)
		}
		routes[node] = net.JoinHostPort("127.0.0.1", port)
	case err := <-done:
		done <- err
		t.Fatalf("节点未启动：%v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("节点启动超时")
	}
}

type agentPushSink struct {
	directoryBackend
	command         runtime.CommandID
	received        chan []any
	deals           chan []any
	seats           chan []any
	includeRoundEnd bool
}

func (s agentPushSink) Handle(_ gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == accessagent.DhmjDealPushCommand && s.deals != nil {
		s.deals <- args
		return nil, nil
	}
	if cmd == accessagent.DhmjSeatPushCommand && s.seats != nil {
		s.seats <- args
		return nil, nil
	}
	if cmd != s.command && !(s.includeRoundEnd && cmd == accessagent.DhmjRoundEndPushCommand) {
		return nil, runtime.ErrUnknownCommand
	}
	s.received <- args
	return nil, nil
}

// TestRoomServiceClusterJoinReadyAndReconnect 保护等待区事件、开局前核对接客分配、重连及同桌出牌广播。
func TestRoomServiceClusterJoinReadyAndReconnect(t *testing.T) {
	routes := make(map[cluster.NodeID]string)
	pushes := make(chan []any, 8)
	deals := make(chan []any, seatCount)
	seats := make(chan []any, seatCount)
	startDirectoryFixture(t, routes, "access-01", "agent", agentPushSink{
		command: accessagent.DhmjDiscardPushCommand, received: pushes, deals: deals, seats: seats,
	})
	startDirectoryFixture(t, routes, "online", onlinerpc.ServiceName, &claimDirectoryBackend{
		directoryBackend: directoryBackend{logins: make(map[uint64]string)},
		claims:           make(map[uint64]string),
	})
	startDirectoryFixture(t, routes, "settlement", settlementread.ServiceName, directoryBackend{})
	startDirectoryFixture(t, routes, "dhmj", dhmjrpc.ServiceName, newTestRoomService())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var verified bool
	cfg := gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}
	err := gsr.Run(ctx, cfg, fixtureMain{onStart: func(ctx context.Context, self gsr.ServiceContext) error {
		var serviceName cluster.ServiceName
		callTable := func(cmd runtime.CommandID, args ...any) (any, error) {
			return self.Cluster().Call(ctx, "dhmj", serviceName, cmd, args...)
		}
		join := func(uid uint64, login string) (any, error) {
			candidate, err := identifier("claim-")
			if err != nil {
				return nil, err
			}
			value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, login, gameName, dhmjTestRoom, candidate)
			if err != nil {
				return nil, err
			}
			claimID := value.(map[string]any)["claim_id"].(string)
			resume := claimID != candidate
			command, args := runtime.CommandID(dhmjrpc.ResolveCommand), []any{uid, login}
			if resume {
				command, args = dhmjrpc.ResumeCommand, append(args, claimID)
			}
			value, err = self.Cluster().Call(ctx, "dhmj", dhmjrpc.ServiceName, command, args...)
			if err != nil {
				return nil, err
			}
			route := value.(map[string]any)
			address := cluster.ServiceName(route["service_name"].(string))
			if serviceName != "" && serviceName != address {
				return nil, fmt.Errorf("应当留在同桌：已有 %s，返回 %s", serviceName, address)
			}
			serviceName = address
			return callTable(dhmjattack.TableJoinGameCommand, uid, login, "access-01", "agent", route["membership"], claimID, resume)
		}
		bind := func(uid uint64, login string) error {
			_, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, login)
			if err != nil {
				return fmt.Errorf("绑定在线位置，玩家 %d：%w", uid, err)
			}
			return nil
		}
		var tableID string
		var revision uint64
		checkSeats := func(uid uint64, joined, ready bool, recipients int) error {
			revision++
			want := map[string]any{
				"table_id": tableID, "revision": revision, "seat": int64(uid - 1),
				"user_id": uid, "joined": joined, "ready": ready,
			}
			for received := range recipients {
				select {
				case args := <-seats:
					if !reflect.DeepEqual(args[1], want) {
						return fmt.Errorf("座位推送=%v，期望 %v", args[1], want)
					}
				case <-ctx.Done():
					return fmt.Errorf("等待座位推送，期望 %v，已收到 %d/%d：%w", want, received, recipients, ctx.Err())
				}
			}
			return nil
		}
		for uid := uint64(1); uid <= 4; uid++ {
			if err := bind(uid, "login"); err != nil {
				return err
			}
			result, err := join(uid, "login")
			if err != nil {
				return err
			}
			scene := result.(map[string]any)
			if uid == 1 {
				tableID = scene["table_id"].(string)
			}
			if err := checkSeats(uid, true, false, int(uid-1)); err != nil {
				return err
			}
			if scene["table_id"] != tableID || scene["seat"] != int64(uid-1) || scene["phase"] != "waiting" ||
				scene["revision"] != revision {
				return errors.New("四人未依序入同一张等待桌")
			}
			if uid == 2 {
				if _, err := callTable(dhmjattack.TableLeaveCommand, uid, "login"); err != nil {
					return err
				}
				if err := checkSeats(uid, false, false, 1); err != nil {
					return err
				}
				if _, err := join(uid, "login"); err != nil {
					return err
				}
				if err := checkSeats(uid, true, false, 1); err != nil {
					return err
				}
			}
			if _, err := callTable(dhmjattack.TableDiscardCommand, uid, "login", uint64(1), int64(5)); err == nil {
				return errors.New("等待中的牌桌接受了出牌")
			}
			if uid == seatCount {
				if _, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, failNextDhmjRoomLookup); err != nil {
					return err
				}
				if _, err := callTable(dhmjattack.TableReadyCommand, uid, "login"); !errors.Is(err, runtime.ErrCallTimeout) {
					return fmt.Errorf("接客分配查询超时后应拒绝开局：%v", err)
				}
				value, err := callTable(dhmjattack.TableSnapshotCommand, uid, "login")
				if err != nil {
					return err
				}
				waiting := value.(map[string]any)
				if waiting["phase"] != "waiting" || waiting["revision"] != revision {
					return fmt.Errorf("封桌失败改变了等待区：%v", waiting)
				}
			}
			if _, err := callTable(dhmjattack.TableReadyCommand, uid, "login"); err != nil {
				return err
			}
			if err := checkSeats(uid, true, true, int(uid)); err != nil {
				return err
			}
			if uid == 1 {
				if _, err := callTable(dhmjattack.TableReadyCommand, uid, "login"); err != nil {
					return err
				}
			}
		}
		for seat := range seatCount {
			var deal map[string]any
			select {
			case args := <-deals:
				deal = args[1].(map[string]any)
			case <-ctx.Done():
				return fmt.Errorf("等待发牌，已收到 %d/%d，期望序号 %d：%w", seat, seatCount, revision+1, ctx.Err())
			}
			hand, _ := deal["hand"].([]any)
			wantUsers := []any{uint64(1), uint64(2), uint64(3), uint64(4)}
			if deal["table_id"] != tableID || deal["seat"] != int64(seat) || deal["revision"] != revision+1 ||
				deal["dealer_seat"] != int64(0) || deal["remaining"] != int64(92) ||
				len(hand) != openingHandSize || !reflect.DeepEqual(deal["player_ids"], wantUsers) {
				return fmt.Errorf("错误的开局发牌：%v", deal)
			}
			if seat != 0 { // 开局至此只有庄家会补花或摸牌。
				value, err := callTable(dhmjattack.TableSnapshotCommand, uint64(seat+1), "login")
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(hand, value.(map[string]any)["hand"]) {
					return fmt.Errorf("座位 %d 收到了其他人的起手牌", seat)
				}
			}
		}
		if _, err := callTable(dhmjattack.TableLeaveCommand, uint64(1), "login"); err != nil {
			return err
		}
		if _, err := callTable(dhmjattack.TableTrusteeCommand, uint64(1), "login", false); !errors.Is(err, errStaleLogin) {
			return fmt.Errorf("离桌后的旧登录可操作直呼牌桌：%v", err)
		}
		if _, err := self.Cluster().Call(ctx, "dhmj", dhmjrpc.ServiceName, checkRouteCommand, uint64(1), "login", tableID, "membership"); !errors.Is(err, runtime.ErrUnknownCommand) {
			return fmt.Errorf("跨节点可调用目录内部命令：%v", err)
		}
		offline, err := callTable(dhmjattack.TableSnapshotCommand, uint64(2), "login")
		if err != nil {
			return err
		}
		if offline.(map[string]any)["trustees"].([]any)[0] != true {
			return errors.New("离桌未触发托管")
		}
		if err := bind(1, "new-login"); err != nil {
			return err
		}
		if _, err := join(uint64(1), "login"); err == nil {
			return errors.New("在线目录已替换的旧登录仍可进入")
		}
		result, err := join(uint64(1), "new-login")
		if err != nil {
			return err
		}
		scene := result.(map[string]any)
		if scene["trustees"].([]any)[0] != false {
			return errors.New("重登的快照仍为托管")
		}
		hand, ok := scene["hand"].([]any)
		if scene["table_id"] != tableID || scene["seat"] != int64(0) || scene["phase"] != "playing" || !ok || len(hand) != 14 {
			return errors.New("重连未恢复原牌桌和本人暗手")
		}
		flowers := scene["seat_tiles"].([]any)[0].(map[string]any)["flowers"].([]any)
		if scene["dealer_seat"] != int64(0) || scene["remaining"] != int64(wallSize-seatCount*openingHandSize-1-len(flowers)) {
			return fmt.Errorf("快照未恢复庄家或首摸后的牌墙余量：%v", scene)
		}
		if _, err := callTable(dhmjattack.TableSnapshotCommand, uint64(1), "login"); err == nil {
			return errors.New("旧登录仍可读取重连后的暗手")
		}
		if _, err := callTable(dhmjattack.TableSnapshotCommand, uint64(1), "new-login"); err != nil {
			return err
		}
		turn := scene["turn"].(uint64)
		tile := hand[0].(int64)
		for _, attempt := range []struct {
			uid   uint64
			login string
			turn  uint64
			tile  int64
		}{
			{1, "login", turn, tile},
			{2, "login", turn, tile},
			{1, "new-login", turn - 1, tile},
			{1, "new-login", turn, tile + 256},
		} {
			if _, err := callTable(dhmjattack.TableDiscardCommand, attempt.uid, attempt.login, attempt.turn, attempt.tile); err == nil {
				return errors.New("非法远程出牌被接受")
			}
		}
		if value, err := callTable(dhmjattack.TableDiscardCommand, uint64(1), "new-login", turn, tile); err != nil || value != true {
			return fmt.Errorf("当前座位出牌未执行：%v %w", value, err)
		}
		discardRevision := scene["revision"].(uint64) + 1
		event := map[string]any{"table_id": tableID, "revision": discardRevision, "seat": int64(0), "turn": turn, "tile": tile}
		for received, login := range []string{"new-login", "login", "login", "login"} {
			select {
			case args := <-pushes:
				if !reflect.DeepEqual(args, []any{login, event}) {
					return fmt.Errorf("出牌推送没有使用当前路由与轮次：%v", args)
				}
			case <-ctx.Done():
				return fmt.Errorf("等待出牌广播，已收到 %d/%d，期望登录 %s 和序号 %d：%w", received, seatCount, login, discardRevision, ctx.Err())
			}
		}
		result, err = callTable(dhmjattack.TableSnapshotCommand, uint64(2), "login")
		if err != nil {
			return err
		}
		snapshot := result.(map[string]any)
		out := snapshot["discards"].([]any)[0].([]any)
		if len(out) != 1 || out[0] != tile || snapshot["revision"].(uint64) < discardRevision {
			return errors.New("其他座位未看到已执行的出牌")
		}
		verified = true
		cancel()
		self.Exit()
		return nil
	}})
	if !verified || (err != nil && !errors.Is(err, context.Canceled)) {
		t.Fatalf("凑桌联调未通过：%v", err)
	}
}
