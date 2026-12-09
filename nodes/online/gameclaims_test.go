package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/redis/go-redis/v9"
)

func startClaimRedis(t *testing.T) *redis.Client {
	t.Helper()
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server is required")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	_ = listener.Close()
	command := exec.Command(binary, "--bind", "127.0.0.1", "--port", fmt.Sprint(address.Port), "--save", "", "--appendonly", "no", "--dir", t.TempDir())
	command.Env = append(os.Environ(), "LC_ALL=C")
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = command.Wait(); close(done) }()
	t.Cleanup(func() { _ = command.Process.Kill(); <-done })
	client := redis.NewClient(&redis.Options{Addr: address.String(), Protocol: 2, DisableIdentity: true, MaxRetries: -1,
		DialerRetries: 1, ContextTimeoutEnabled: true})
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for client.Ping(ctx).Err() != nil {
		select {
		case <-done:
			t.Fatalf("temporary Redis exited: %s", output.String())
		case <-ctx.Done():
			t.Fatal("temporary Redis did not start")
		case <-time.After(10 * time.Millisecond):
		}
	}
	return client
}

func openTestRoom(t *testing.T, service *onlineService, game, room, node, instance string) {
	t.Helper()
	if remaining, err := service.handleStartGameNode(nil, node, room, instance, ""); remaining != gameNodeLeaseTTL.Milliseconds() || err != nil {
		t.Fatalf("登记节点 %s: %d %v", node, remaining, err)
	}
	if revision, err := service.handleSwitchReadyRoomNode(nil, game, room, node, instance, 0, "test"); revision != 1 || err != nil {
		t.Fatalf("启用房间 %s: %d %v", room, revision, err)
	}
}

// TestOnlineGameClaimsFollowAccount 保护占用不随连接替换、解绑或 Online 重启丢失，迟到释放不能误删新占用。
func TestOnlineGameClaimsFollowAccount(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:game"}
	const room, instance = "1001", "landlord-instance"
	openTestRoom(t, newOnlineService(store), "landlord", room, "landlord", instance)
	address, stop := startOnline(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	uid := uint64(7)
	landlord := map[string]any{"game": "landlord", "game_node": "landlord", "claim_id": "round-1", "room_id": room, "instance_id": instance}
	if err := runOnlineAccess(ctx, address, "access-01", t.TempDir(), func(self gsr.ServiceContext) error {
		if err := expectOnlineCall(self, onlinerpc.BindCommand, nil, uid, "old", "access-01", "agent-old"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, nil, uid, "old"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.ClaimRoomGameCommand, landlord, uid, "old", "landlord", room, "round-1"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.BindCommand, wantLocation("old", "access-01", "agent-old"), uid, "new", "access-01", "agent-new"); err != nil {
			return err
		}
		if _, err := callOnline(self, onlinerpc.ClaimRoomGameCommand, uid, "old", "mole", "3001", "old-late"); !errors.Is(err, errStaleOnlineLogin) {
			return fmt.Errorf("old login can still claim: %v", err)
		}
		if err := expectOnlineCall(self, onlinerpc.ClaimRoomGameCommand, landlord, uid, "new", "dhmj", "2001", "round-2"); err != nil {
			return err
		}
		return expectOnlineCall(self, onlinerpc.UnbindCommand, true, uid, "new")
	}); err != nil {
		t.Fatal(err)
	}
	stop()
	address, _ = startOnline(t, store)
	if err := runOnlineAccess(ctx, address, "access-02", t.TempDir(), func(self gsr.ServiceContext) error {
		if err := expectOnlineCall(self, onlinerpc.BindCommand, nil, uid, "latest", "access-02", "agent-latest"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, landlord, uid, "latest"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.ReleaseGameCommand, false, uid, "landlord", "wrong-node", "round-1"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.ReleaseGameCommand, true, uid, "landlord", "landlord", "round-1"); err != nil {
			return err
		}
		next := map[string]any{"game": "landlord", "game_node": "landlord", "claim_id": "round-3", "room_id": room, "instance_id": instance}
		if err := expectOnlineCall(self, onlinerpc.ClaimRoomGameCommand, next, uid, "latest", "landlord", room, "round-3"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.ReleaseGameCommand, false, uid, "landlord", "landlord", "round-1"); err != nil {
			return err
		}
		return expectOnlineCall(self, onlinerpc.GetGameCommand, next, uid, "latest")
	}); err != nil {
		t.Fatal(err)
	}
}

// TestOnlineGameNodeTakeover 保护确认旧进程退出后立即换代，旧占用和迟到的续约、释放不能影响新实例。
func TestOnlineGameNodeTakeover(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:takeover"}
	address, _ := startOnline(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const startNode, renewNode = onlinerpc.StartGameNodeCommand, onlinerpc.RenewGameNodeCommand
	const room = "3001"
	uid := uint64(7)
	if err := runOnlineAccess(ctx, address, "access-01", t.TempDir(), func(self gsr.ServiceContext) error {
		if err := expectOnlineCall(self, onlinerpc.BindCommand, nil, uid, "login", "access-01", "agent"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(30000), "mole", room, "instance-a", ""); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.SwitchReadyRoomNodeCommand, uint64(1), "mole", room, "mole", "instance-a", uint64(0), "test"); err != nil {
			return err
		}
		old := map[string]any{"game": "mole", "game_node": "mole", "claim_id": "claim-a", "instance_id": "instance-a", "room_id": room}
		if err := expectOnlineCall(self, onlinerpc.ClaimRoomGameCommand, old, uid, "login", "mole", room, "claim-a"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(0), "mole", room, "instance-b", ""); err != nil {
			return err
		}
		if _, err := callOnline(self, startNode, "mole", "3002", "instance-b", "instance-a"); !errors.Is(err, errGameNodeRoomMismatch) {
			return fmt.Errorf("确认旧进程退出后仍不能把该节点改到其他房间: %v", err)
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, old, uid, "login"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(30000), "mole", room, "instance-b", "instance-a"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, nil, uid, "login"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, renewNode, int64(0), "mole", "instance-a"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(0), "mole", room, "instance-c", "instance-a"); err != nil {
			return err
		}
		current := map[string]any{"game": "mole", "game_node": "mole", "claim_id": "claim-b", "instance_id": "instance-b", "room_id": room}
		if err := expectOnlineCall(self, onlinerpc.ClaimRoomGameCommand, current, uid, "login", "mole", room, "claim-b"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.ReleaseGameCommand, false, uid, "mole", "mole", "claim-a"); err != nil {
			return err
		}
		return expectOnlineCall(self, onlinerpc.GetGameCommand, current, uid, "login")
	}); err != nil {
		t.Fatal(err)
	}
}

// TestGameNodeLeaseExpiryReleasesClaims 保护节点一直未恢复时占用到期可回收，过期实例无法续约或重新启用。
func TestGameNodeLeaseExpiryReleasesClaims(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:expired-node"}
	service := newOnlineService(store)
	want := gameClaim{game: "mole", node: "mole", id: "mole-claim", instance: "instance-a", room: "3001"}
	openTestRoom(t, service, want.game, want.room, want.node, want.instance)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, uid := range []uint64{1, 2} {
		if claim, err := store.claimRoom(ctx, uid, want.game, want.room, want.id); claim != want || err != nil {
			t.Fatalf("房间占用: %+v %v", claim, err)
		}
	}
	leaseKey := store.prefix + ":lease:mole"
	if updated, err := store.client.PExpire(ctx, leaseKey, 10*time.Second).Result(); !updated || err != nil {
		t.Fatalf("设置租约剩余时间失败: %v %v", updated, err)
	}
	if remaining, err := service.handleStartGameNode(nil, want.node, want.room, want.instance, ""); remaining <= 0 || remaining > 10000 || err != nil {
		t.Fatalf("启动回执丢失后重试不应延长租约: %d %v", remaining, err)
	}
	if remaining, err := service.handleRenewGameNode(nil, "mole", "instance-a"); remaining != gameNodeLeaseTTL.Milliseconds() || err != nil {
		t.Fatalf("当前实例应能续约: %d %v", remaining, err)
	}
	if expired, err := store.client.PExpireAt(ctx, leaseKey, time.Unix(1, 0)).Result(); !expired || err != nil {
		t.Fatalf("模拟 Redis 租约到期失败: %v %v", expired, err)
	}
	if remaining, err := service.handleRenewGameNode(nil, "mole", "instance-a"); remaining != 0 || err != nil {
		t.Fatalf("过期实例仍能续约: %d %v", remaining, err)
	}
	if remaining, err := service.handleStartGameNode(nil, want.node, want.room, want.instance, ""); remaining != 0 || err != nil {
		t.Fatalf("过期实例以同一身份重新启动: %d %v", remaining, err)
	}
	if claim, err := store.get(ctx, 1); claim != (gameClaim{}) || err != nil {
		t.Fatalf("实例未恢复却仍存在有效占用: %+v %v", claim, err)
	}
	if _, err := store.claimRoom(ctx, 1, want.game, want.room, want.id); !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("节点未恢复却允许新入桌: %v", err)
	}
	next := gameClaim{game: "dhmj", node: "dhmj", id: "new-claim", instance: "dhmj-instance", room: "2001"}
	openTestRoom(t, service, next.game, next.room, next.node, next.instance)
	if claim, err := store.claimRoom(ctx, 2, next.game, next.room, next.id); claim != next || err != nil {
		t.Fatalf("旧占用阻止玩家切换: %+v %v", claim, err)
	}
	service = newOnlineService(store)
	if _, err := service.handleStartGameNode(nil, want.node, "3002", "instance-b", ""); !errors.Is(err, errGameNodeRoomMismatch) {
		t.Fatalf("租约到期或 Online 重建后仍应保留房号归属: %v", err)
	}
	if remaining, err := service.handleStartGameNode(nil, want.node, want.room, "instance-b", ""); remaining != gameNodeLeaseTTL.Milliseconds() || err != nil {
		t.Fatalf("租约期满后新进程无法接管: %d %v", remaining, err)
	}
}

// TestConcurrentGameClaimsKeepOneWinner 保护并发占用最多写入一次，两个请求都读到同一赢家。
func TestConcurrentGameClaimsKeepOneWinner(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:concurrent"}
	service := newOnlineService(store)
	landlord := gameClaim{game: "landlord", node: "landlord", id: "claim-1", instance: "landlord-instance", room: "1001"}
	dhmj := gameClaim{game: "dhmj", node: "dhmj", id: "claim-2", instance: "dhmj-instance", room: "2001"}
	openTestRoom(t, service, landlord.game, landlord.room, landlord.node, landlord.instance)
	openTestRoom(t, service, dhmj.game, dhmj.room, dhmj.node, dhmj.instance)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := make(chan struct{})
	type outcome struct {
		claim gameClaim
		err   error
	}
	results := make(chan outcome, 2)
	for _, want := range []gameClaim{landlord, dhmj} {
		go func() {
			<-start
			got, err := store.claimRoom(ctx, 7, want.game, want.room, want.id)
			results <- outcome{got, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.claim != second.claim {
		t.Fatalf("expected the same claim: %+v, %+v", first, second)
	}
	if first.claim != landlord && first.claim != dhmj {
		t.Fatalf("未取得任何候选房间的占用: %+v", first.claim)
	}
}

// TestGameClaimLookupClearsRecordsWithoutRoom 保护旧无房号占用在读取时自动失效。
func TestGameClaimLookupClearsRecordsWithoutRoom(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:claims-without-room"}
	service := newOnlineService(store)
	if _, err := service.handleStartGameNode(nil, "mole", "3001", "instance-a", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for i, raw := range []string{"mole mole old-claim", "mole mole old-claim instance-a"} {
		uid := uint64(i + 1)
		if err := store.client.Set(ctx, store.key(uid), raw, 0).Err(); err != nil {
			t.Fatal(err)
		}
		if claim, err := store.get(ctx, uid); err != nil || claim != (gameClaim{}) {
			t.Fatalf("无房号的旧占用仍然有效: %+v %v", claim, err)
		}
		if count, err := store.client.Exists(ctx, store.key(uid)).Result(); count != 0 || err != nil {
			t.Fatalf("读取后仍留下旧占用: %d %v", count, err)
		}
	}
}

// TestGameClaimStoreUnavailable 保护 Redis 故障不会被解读为账号空闲或释放成功，连接绑定仍可查询。
func TestGameClaimStoreUnavailable(t *testing.T) {
	client := redis.NewClient(&redis.Options{})
	_ = client.Close()
	service := newOnlineService(gameClaimStore{client: client, prefix: "test:unavailable"})
	if _, err := service.handleBind(nil, 7, "login", "access-01", "agent-1"); err != nil {
		t.Fatal(err)
	}
	if got, err := service.handleGetGame(nil, 7, "login"); got != nil || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("GetGame on unavailable Redis: %v, %v", got, err)
	}
	if got, err := service.handleClaimRoomGame(nil, 7, "login", "dhmj", "2001", "claim-1"); got != nil || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("ClaimRoomGame on unavailable Redis: %v, %v", got, err)
	}
	if released, err := service.handleReleaseGame(nil, 7, "dhmj", "dhmj", "claim-1"); released || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("ReleaseGame on unavailable Redis: %v, %v", released, err)
	}
	if remaining, err := service.handleStartGameNode(nil, "mole", "3001", "instance-a", ""); remaining != 0 || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("Redis 故障时启动未明确失败: %d %v", remaining, err)
	}
	if remaining, err := service.handleRenewGameNode(nil, "mole", "instance-a"); remaining != 0 || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("Redis 故障时续约未明确失败: %d %v", remaining, err)
	}
	if location, err := service.handleLookup(nil, 7); location == nil || err != nil {
		t.Fatalf("Lookup on unavailable Redis: %v, %v", location, err)
	}
}
