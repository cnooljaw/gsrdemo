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

// TestOnlineGameClaimsFollowAccount 保护占用不随连接替换、解绑或 Online 重启丢失，迟到释放不能误删新占用。
func TestOnlineGameClaimsFollowAccount(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:game"}
	address, stop := startOnline(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	uid := uint64(7)
	landlord := map[string]any{"game": "landlord", "game_node": "landlord", "claim_id": "round-1"}
	if err := runOnlineAccess(ctx, address, "access-01", t.TempDir(), func(self gsr.ServiceContext) error {
		if err := expectOnlineCall(self, onlinerpc.BindCommand, nil, uid, "old", "access-01", "agent-old"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, nil, uid, "old"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.ClaimGameCommand, landlord, uid, "old", "landlord", "landlord", "round-1"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.BindCommand, wantLocation("old", "access-01", "agent-old"), uid, "new", "access-01", "agent-new"); err != nil {
			return err
		}
		if _, err := callOnline(self, onlinerpc.ClaimGameCommand, uid, "old", "mole", "mole", "old-late"); !errors.Is(err, errStaleOnlineLogin) {
			return fmt.Errorf("old login can still claim: %v", err)
		}
		if err := expectOnlineCall(self, onlinerpc.ClaimGameCommand, landlord, uid, "new", "dhmj", "dhmj", "round-2"); err != nil {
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
		next := map[string]any{"game": "landlord", "game_node": "landlord", "claim_id": "round-3"}
		if err := expectOnlineCall(self, onlinerpc.ClaimGameCommand, next, uid, "latest", "landlord", "landlord", "round-3"); err != nil {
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
	uid := uint64(7)
	if err := runOnlineAccess(ctx, address, "access-01", t.TempDir(), func(self gsr.ServiceContext) error {
		if err := expectOnlineCall(self, onlinerpc.BindCommand, nil, uid, "login", "access-01", "agent"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(30000), "mole", "instance-a", ""); err != nil {
			return err
		}
		old := map[string]any{"game": "mole", "game_node": "mole", "claim_id": "claim-a", "instance_id": "instance-a"}
		if err := expectOnlineCall(self, onlinerpc.ClaimGameCommand, old, uid, "login", "mole", "mole", "claim-a"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(0), "mole", "instance-b", ""); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, old, uid, "login"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(30000), "mole", "instance-b", "instance-a"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, onlinerpc.GetGameCommand, nil, uid, "login"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, renewNode, int64(0), "mole", "instance-a"); err != nil {
			return err
		}
		if err := expectOnlineCall(self, startNode, int64(0), "mole", "instance-c", "instance-a"); err != nil {
			return err
		}
		current := map[string]any{"game": "mole", "game_node": "mole", "claim_id": "claim-b", "instance_id": "instance-b"}
		if err := expectOnlineCall(self, onlinerpc.ClaimGameCommand, current, uid, "login", "mole", "mole", "claim-b"); err != nil {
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	want := gameClaim{game: "mole", node: "mole", id: "mole-claim"}
	if got, err := store.claim(ctx, 1, want); got != want || err != nil {
		t.Fatalf("未注册实例的节点应沿用现有占用: %+v %v", got, err)
	}
	if remaining, err := service.handleStartGameNode(nil, "mole", "instance-a", ""); remaining != gameNodeLeaseTTL.Milliseconds() || err != nil {
		t.Fatalf("启动未取得租约: %d %v", remaining, err)
	}
	if claim, err := store.get(ctx, 1); claim != (gameClaim{}) || err != nil {
		t.Fatalf("首次登记实例后仍保留旧进程的无实例占用: %+v %v", claim, err)
	}
	for _, uid := range []uint64{1, 2} {
		if claim, err := store.claim(ctx, uid, want); claim.instance != "instance-a" || err != nil {
			t.Fatalf("占用缺少实例号: %+v %v", claim, err)
		}
	}
	leaseKey := store.prefix + ":lease:mole"
	if updated, err := store.client.PExpire(ctx, leaseKey, 10*time.Second).Result(); !updated || err != nil {
		t.Fatalf("设置租约剩余时间失败: %v %v", updated, err)
	}
	if remaining, err := service.handleStartGameNode(nil, "mole", "instance-a", ""); remaining <= 0 || remaining > 10000 || err != nil {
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
	if remaining, err := service.handleStartGameNode(nil, "mole", "instance-a", ""); remaining != 0 || err != nil {
		t.Fatalf("过期实例以同一身份重新启动: %d %v", remaining, err)
	}
	if claim, err := store.get(ctx, 1); claim != (gameClaim{}) || err != nil {
		t.Fatalf("实例未恢复却仍存在有效占用: %+v %v", claim, err)
	}
	if _, err := store.claim(ctx, 1, want); !errors.Is(err, errGameNodeUnavailable) {
		t.Fatalf("节点未恢复却允许新入桌: %v", err)
	}
	next := gameClaim{game: "dhmj", node: "dhmj", id: "new-claim"}
	if claim, err := store.claim(ctx, 2, next); claim != next || err != nil {
		t.Fatalf("旧占用阻止玩家切换: %+v %v", claim, err)
	}
	if remaining, err := service.handleStartGameNode(nil, "mole", "instance-b", ""); remaining != gameNodeLeaseTTL.Milliseconds() || err != nil {
		t.Fatalf("租约期满后新进程无法接管: %d %v", remaining, err)
	}
}

// TestConcurrentGameClaimsKeepOneWinner 保护并发占用最多写入一次，两个请求都读到同一赢家。
func TestConcurrentGameClaimsKeepOneWinner(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:concurrent"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := make(chan struct{})
	type outcome struct {
		claim gameClaim
		err   error
	}
	results := make(chan outcome, 2)
	for _, want := range []gameClaim{
		{game: "landlord", node: "landlord", id: "claim-1"},
		{game: "dhmj", node: "dhmj", id: "claim-2"},
	} {
		go func() {
			<-start
			got, err := store.claim(ctx, 7, want)
			results <- outcome{got, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || !first.claim.valid() || first.claim != second.claim {
		t.Fatalf("expected the same claim: %+v, %+v", first, second)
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
	if got, err := service.handleClaimGame(nil, 7, "login", "dhmj", "dhmj", "claim-1"); got != nil || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("ClaimGame on unavailable Redis: %v, %v", got, err)
	}
	if released, err := service.handleReleaseGame(nil, 7, "dhmj", "dhmj", "claim-1"); released || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("ReleaseGame on unavailable Redis: %v, %v", released, err)
	}
	if remaining, err := service.handleStartGameNode(nil, "mole", "instance-a", ""); remaining != 0 || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("Redis 故障时启动未明确失败: %d %v", remaining, err)
	}
	if remaining, err := service.handleRenewGameNode(nil, "mole", "instance-a"); remaining != 0 || !errors.Is(err, errGameClaimUnavailable) {
		t.Fatalf("Redis 故障时续约未明确失败: %d %v", remaining, err)
	}
	if location, err := service.handleLookup(nil, 7); location == nil || err != nil {
		t.Fatalf("Lookup on unavailable Redis: %v, %v", location, err)
	}
}
