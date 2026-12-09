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
	dhmjrpc "github.com/cnooljaw/gsrdemo/common/rpc/dhmj"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

const failNextDhmjRoomLookup runtime.CommandID = 91

type claimDirectoryBackend struct {
	directoryBackend
	claims      map[uint64]string
	failRelease bool
	failRoom    bool
}

func (backend *claimDirectoryBackend) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	switch cmd {
	case onlinerpc.StartGameNodeCommand:
		if len(args) != 4 || args[0] != directoryName || args[1] != dhmjTestRoom {
			return nil, runtime.ErrInvalidCommandArguments
		}
		return int64(30000), nil
	case failNextDhmjRoomLookup:
		backend.failRoom = true
		return nil, nil
	case onlinerpc.GetRoomNodeCommand:
		if backend.failRoom {
			backend.failRoom = false
			return nil, runtime.ErrCallTimeout
		}
		if args[0] != directoryName || args[1] != dhmjTestRoom {
			return nil, nil
		}
		return map[string]any{"game_node": directoryName, "revision": uint64(1)}, nil
	}
	uid := args[0].(uint64)
	switch cmd {
	case onlinerpc.GetGameCommand, onlinerpc.ClaimRoomGameCommand:
		if backend.logins[uid] != args[1] {
			return nil, errStaleLogin
		}
		if cmd == onlinerpc.ClaimRoomGameCommand && backend.claims[uid] == "" {
			backend.claims[uid] = args[4].(string)
		}
		if id := backend.claims[uid]; id != "" {
			return map[string]any{"game": directoryName, "game_node": directoryName, "claim_id": id,
				"room_id": dhmjTestRoom, "instance_id": dhmjTestInstance}, nil
		}
		return nil, nil
	case onlinerpc.ReleaseGameCommand:
		if backend.failRelease {
			return nil, runtime.ErrCallTimeout
		}
		if args[1] != "dhmj" || args[2] != "dhmj" || args[3] != backend.claims[uid] {
			return false, nil
		}
		delete(backend.claims, uid)
		return true, nil
	case 90:
		backend.failRelease = args[1].(bool)
		return nil, nil
	}
	return backend.directoryBackend.Handle(self, cmd, args...)
}

// TestDhmjJoinRequiresGameClaim 保护旧命令和缺少账号占用的请求均不能入座。
func TestDhmjJoinRequiresGameClaim(t *testing.T) {
	const uid, claimID = uint64(1), "claim-new"
	const removedJoinCommand runtime.CommandID = 8
	routes := map[cluster.NodeID]string{}
	startDirectoryFixture(t, routes, "online", onlinerpc.ServiceName, &claimDirectoryBackend{
		directoryBackend: directoryBackend{logins: map[uint64]string{uid: "login"}},
		claims:           make(map[uint64]string),
	})
	startDirectoryFixture(t, routes, "dhmj", dhmjrpc.ServiceName, newTestDirectory())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}
	err := gsr.Run(ctx, cfg, fixtureMain{onStart: func(ctx context.Context, self gsr.ServiceContext) error {
		value, err := self.Cluster().Call(ctx, "dhmj", dhmjrpc.ServiceName, dhmjrpc.ResolveCommand, uid, "login")
		if err != nil {
			return err
		}
		route := value.(map[string]any)
		name := cluster.ServiceName(route["service_name"].(string))
		args := []any{uid, "login", "access-01", "agent", route["membership"]}
		if _, err := self.Cluster().Call(ctx, "dhmj", name, removedJoinCommand, args...); !errors.Is(err, runtime.ErrUnknownCommand) {
			return fmt.Errorf("旧 Join 仍能绕过占用：%v", err)
		}
		join := func(claim string) error {
			_, err := self.Cluster().Call(ctx, "dhmj", name, dhmjattack.TableJoinGameCommand, append(args, claim, false)...)
			return err
		}
		if err := join(""); !errors.Is(err, errStaleLogin) {
			return fmt.Errorf("空占用 ID 未被拒绝：%v", err)
		}
		if err := join(claimID); !errors.Is(err, errGameClaimMismatch) {
			return fmt.Errorf("账号没有占用却能入座：%v", err)
		}
		if _, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, "login", directoryName, dhmjTestRoom, claimID); err != nil {
			return err
		}
		if err := join(claimID); err != nil {
			return fmt.Errorf("正确的占用不能入座：%w", err)
		}
		self.Exit()
		cancel()
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func resumeClaimedDhmjSeat(ctx context.Context, self gsr.ServiceContext, table runtime.ServiceID, uid uint64, claimID string) (map[string]any, error) {
	value, err := self.CallName(ctx, directoryName, resumeCommand, uid, "new", claimID)
	if err != nil {
		return nil, err
	}
	value, err = self.Call(ctx, table, tableJoinGameCommand, uid, "new", "access-01", "agent", value.(map[string]any)["membership"], claimID, true)
	if err != nil {
		return nil, err
	}
	return value.(map[string]any), nil
}

// TestDhmjResumeDoesNotCreateSeat 保护无原路由或原桌从未入座时只释放原占用，不创建新座位。
func TestDhmjResumeDoesNotCreateSeat(t *testing.T) {
	routes := map[cluster.NodeID]string{}
	const lost, pending = uint64(1), uint64(2)
	startDirectoryFixture(t, routes, "online", onlinerpc.ServiceName, &claimDirectoryBackend{
		directoryBackend: directoryBackend{logins: map[uint64]string{lost: "login", pending: "login"}},
		claims:           map[uint64]string{lost: "lost", pending: "pending"},
	})
	startDirectoryFixture(t, routes, "dhmj", dhmjrpc.ServiceName, newTestDirectory())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var verified bool
	cfg := gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}
	err := gsr.Run(ctx, cfg, fixtureMain{onStart: func(ctx context.Context, self gsr.ServiceContext) error {
		if _, err := self.Cluster().Call(ctx, "dhmj", dhmjrpc.ServiceName, dhmjrpc.ResumeCommand, lost, "login", "lost"); !errors.Is(err, errOriginalTableGone) {
			return fmt.Errorf("找不到原桌的结果：%v", err)
		}
		value, err := self.Cluster().Call(ctx, "dhmj", dhmjrpc.ServiceName, dhmjrpc.ResolveCommand, pending, "login")
		if err != nil {
			return err
		}
		route := value.(map[string]any)
		table := cluster.ServiceName(route["service_name"].(string))
		tryJoin := func(claim string) error {
			_, err := self.Cluster().Call(ctx, "dhmj", table, dhmjattack.TableJoinGameCommand,
				pending, "login", "access-01", "agent", route["membership"], claim, true)
			return err
		}
		if err := tryJoin("wrong"); !errors.Is(err, errGameClaimMismatch) {
			return fmt.Errorf("没有拒绝错误占用：%v", err)
		}
		if err := tryJoin("pending"); !errors.Is(err, errOriginalTableGone) {
			return fmt.Errorf("把预留当作已有座位：%v", err)
		}
		for _, uid := range []uint64{lost, pending} {
			value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, "login")
			if err != nil || value != nil {
				return fmt.Errorf("原占用未释放：%v %v", value, err)
			}
		}
		verified = true
		self.Exit()
		cancel()
		return nil
	}})
	if !verified || (err != nil && !errors.Is(err, context.Canceled)) {
		t.Fatalf("仅恢复原桌验收失败：%v", err)
	}
}
