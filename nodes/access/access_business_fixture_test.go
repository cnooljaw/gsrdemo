// access 业务协作测试的 TCP 后端替身和客户端调用夹具；不替代被测 Agent。
package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsr/runtime"
	authrpc "github.com/cnooljaw/gsrdemo/common/rpc/auth"
	dhmjrpc "github.com/cnooljaw/gsrdemo/common/rpc/dhmj"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	molerpc "github.com/cnooljaw/gsrdemo/common/rpc/mole"
	"github.com/cnooljaw/gsrdemo/common/rpc/moleentry"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	tokenrpc "github.com/cnooljaw/gsrdemo/common/rpc/token"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

// accessEntryBarrier 让测试在进入处理返回前安排第二个请求，不依赖发送窗口。
type accessEntryBarrier struct {
	started chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func newAccessEntryBarrier() *accessEntryBarrier {
	return &accessEntryBarrier{started: make(chan struct{}, 1), resume: make(chan struct{})}
}

func (barrier *accessEntryBarrier) release() {
	barrier.once.Do(func() { close(barrier.resume) })
}

func (barrier *accessEntryBarrier) wait(t *testing.T) {
	t.Helper()
	select {
	case <-barrier.started:
	case <-time.After(2 * time.Second):
		t.Fatal("进入请求未到达屏障")
	}
}

// accessBackendFixture 用真实 TCP 接口替代业务节点，所有目录记录由 online 实例独占。
type accessBackendFixture struct {
	barrier  *accessEntryBarrier
	role     string
	current  map[string]any
	claim    map[string]any
	hits     chan<- []any
	failBind bool
	scenario string
	attempts int
}

var _ gsr.Service = (*accessBackendFixture)(nil)

func (service *accessBackendFixture) OnStart(context.Context, gsr.ServiceContext) error { return nil }

func (service *accessBackendFixture) OnStop(context.Context) error { return nil }

func (service *accessBackendFixture) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	entry := service.role == moleentry.ServiceName && command == moleentry.MoleEnterGameCommand || service.role == "room-service" && command == landlordattack.TableJoinGameCommand
	snapshot := service.scenario == "landlord-snapshot-order" && service.role == "room-service" && command == landlordattack.TableSnapshotCommand
	if service.barrier != nil && (service.scenario != "landlord-snapshot-order" && entry || snapshot) {
		select {
		case service.barrier.started <- struct{}{}:
		default:
		}
		select {
		case <-service.barrier.resume:
		case <-time.After(3 * time.Second):
			return nil, errors.New("entry barrier was not released")
		}
	}
	switch service.role {
	case authrpc.ServiceName:
		if args[0] != "alice" || args[1] != "password" {
			return nil, errors.New("invalid credentials")
		}
		return map[string]any{"user_id": uint64(7), "access_token": strings.Repeat("A", 43), "expires_at_ms": time.Now().Add(time.Hour).UnixMilli()}, nil
	case tokenrpc.ServiceName:
		if command != tokenrpc.VerifyCommand || args[0] != strings.Repeat("A", 43) {
			return nil, errors.New("invalid token")
		}
		return uint64(7), nil
	case onlinerpc.ServiceName:
		switch command {
		case onlinerpc.BindCommand:
			if service.failBind {
				return nil, errors.New("online unavailable")
			}
			previous := service.current
			service.current = map[string]any{"login_id": args[1], "access_node": args[2], "agent_name": args[3]}
			if service.scenario == "bind-result-unknown" && previous != nil {
				// 注入目录已替换、调用方未取得成功回执的情况。
				return nil, runtime.ErrCallTimeout
			}
			if previous == nil {
				return nil, nil
			}
			return previous, nil
		case onlinerpc.UnbindCommand:
			if service.current != nil && service.current["login_id"] == args[1] {
				service.current = nil
				return true, nil
			}
			return false, nil
		case onlinerpc.GetGameCommand:
			if len(args) != 2 || args[0] != uint64(7) || service.current == nil || args[1] != service.current["login_id"] {
				return nil, runtime.ErrInvalidCommandArguments
			}
			switch service.scenario {
			case "login-resume-game":
				return map[string]any{"game": "landlord", "game_node": "landlord", "claim_id": "game-claim", "room_id": testRoomIDs["landlord"]}, nil
			case "login-game-unavailable":
				return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "online.game_claim_unavailable", "game claim storage is unavailable")
			}
			if service.claim != nil {
				return service.claim, nil
			}
			return nil, nil
		case onlinerpc.ClaimRoomGameCommand:
			if len(args) != 5 || args[0] != uint64(7) || service.current == nil || args[1] != service.current["login_id"] {
				return nil, runtime.ErrInvalidCommandArguments
			}
			if service.claim == nil {
				room, _ := args[3].(string)
				if room == "" {
					room = testRoomIDs[args[2].(string)]
				}
				service.claim = map[string]any{"game": args[2], "game_node": args[2], "room_id": room, "claim_id": args[4]}
			}
			if args[2] == "mole" && args[4] != "original-claim" {
				switch service.scenario {
				case "claim-reply-lost", "claim-and-release-timeout":
					return nil, runtime.ErrCallTimeout
				case "claim-store-reply-lost":
					return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "online.game_claim_unavailable", "game claim storage is unavailable")
				}
			}
			return service.claim, nil
		case onlinerpc.ReleaseGameCommand:
			if service.claim != nil && service.claim["game"] == args[1] && service.claim["game_node"] == args[2] && service.claim["claim_id"] == args[3] {
				if service.scenario == "claim-and-release-timeout" && service.attempts == 0 {
					service.attempts++
					return false, runtime.ErrCallTimeout
				}
				service.claim = nil
				return true, nil
			}
			return false, nil
		case 98:
			return nil, self.Cluster().Send(cluster.NodeID(service.current["access_node"].(string)), cluster.ServiceName(service.current["agent_name"].(string)), runtime.CommandID(args[0].(uint64)), args[1:]...)
		case 97:
			service.failBind = args[0].(bool)
			return nil, nil
		case 99:
			if service.current == nil {
				return nil, nil
			}
			return service.current, nil
		}
	case moleentry.ServiceName:
		if command == moleentry.MoleLeaveGameCommand {
			if service.current != nil && service.current["login_id"] != args[1] {
				return nil, errFixtureStaleLogin
			}
			service.current = nil
			if err := fixtureReleaseGame(self, args[0], "mole", args[2]); err != nil {
				return false, err
			}
			if service.scenario == "leave-reply-lost" {
				return false, runtime.ErrCallTimeout
			}
			return true, nil
		}
		if command != moleentry.MoleEnterGameCommand || len(args) != 6 || args[4] == "" {
			return nil, runtime.ErrUnknownCommand
		}
		if service.scenario == "release-before-resume" && args[5] == true {
			if err := fixtureReleaseGame(self, args[0], "mole", args[4]); err != nil {
				return nil, err
			}
			return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.game_claim_mismatch", "game claim has changed")
		}
		if args[5] == true && service.scenario == "claim-and-release-timeout" && service.current == nil {
			if err := fixtureReleaseGame(self, args[0], "mole", args[4]); err != nil {
				return nil, err
			}
			return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.original_table_gone", "original table is unavailable")
		}
		if service.scenario == "enter-busy-domain" {
			return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.busy", "busy")
		}
		if service.scenario == "enter-busy-mailbox" {
			return nil, runtime.ErrMailboxFull
		}
		if strings.HasPrefix(service.scenario, "enter-timeout-") {
			service.hits <- []any{"join-mole"}
			if service.scenario == "enter-timeout-mole" {
				return nil, runtime.ErrCallTimeout
			}
		}
		snapshot := fixtureSnapshot()
		snapshot["players"] = []any{map[string]any{"user_id": args[0], "seat": int64(0)}}
		snapshot["silver"] = map[string]any{"balance": int64(1000), "available": int64(1000), "revision": uint64(1)}
		if service.scenario == "invalid-enter-balance" {
			snapshot["silver"] = map[string]any{"balance": "invalid"}
		}
		service.current = map[string]any{"login_id": args[1]}
		return snapshot, nil
	case landlordrpc.ServiceName:
		return map[string]any{"table_id": "room", "service_name": "room-service", "membership": "member"}, nil
	case "room-service":
		if command == landlordattack.TableJoinGameCommand {
			service.current = map[string]any{"login_id": args[1], "claim_id": args[5]}
			service.hits <- []any{"join-landlord"}
			if service.scenario == "enter-timeout-landlord" {
				return nil, runtime.ErrCallTimeout
			}
			return map[string]any{"table_id": "room"}, nil
		}
		if command == landlordattack.TableLeaveCommand {
			service.hits <- []any{"leave-landlord", args[0], args[1]}
			return true, service.releaseCardGame(self, "landlord", args[0], args[1])
		}
		if command == landlordattack.TableSnapshotCommand && service.scenario == "landlord-snapshot-order" {
			return map[string]any{
				"table_id": "room", "seat": int64(0), "phase": "playing", "turn": uint64(1), "revision": uint64(1),
				"players": []any{
					map[string]any{"user_id": args[0], "seat": int64(0), "ready": true, "remaining": int64(4)},
					map[string]any{"user_id": uint64(9), "seat": int64(2), "ready": true, "trustee": true, "remaining": int64(2)},
				},
			}, nil
		}
	case dhmjrpc.ServiceName:
		if command == dhmjrpc.ResolveCommand && len(args) == 2 || command == dhmjrpc.ResumeCommand && len(args) == 3 {
			return map[string]any{"table_id": "dhmj-1", "service_name": "dhmj-table-dhmj-1", "membership": "seat-dhmj"}, nil
		}
	case "dhmj-table-dhmj-1":
		if len(args) < 2 {
			return nil, runtime.ErrInvalidCommandArguments
		}
		if command == dhmjattack.TableLeaveCommand {
			service.hits <- []any{"leave-dhmj", args[0], args[1]}
		}
		if command == dhmjattack.TableJoinGameCommand && len(args) == 7 && args[2] == "access-01" && args[3] != "" && args[4] == "seat-dhmj" {
			service.current = map[string]any{"user_id": args[0], "login_id": args[1], "claim_id": args[5]}
		}
		if service.current == nil || service.current["user_id"] != args[0] || service.current["login_id"] != args[1] {
			return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.stale_login", "stale mahjong login")
		}
		switch command {
		case dhmjattack.TableJoinGameCommand, dhmjattack.TableSnapshotCommand:
			return map[string]any{
				"table_id": "dhmj-1", "seat": int64(0), "phase": "playing",
				"revision": uint64(8),
				"players":  []any{map[string]any{"seat": int64(0), "user_id": args[0], "ready": true}},
				"hand":     []any{int64(1), int64(2)},
				"discards": []any{[]any{}, []any{}, []any{}, []any{}},
			}, nil
		case dhmjattack.TableReadyCommand:
			return true, nil
		case dhmjattack.TableLeaveCommand:
			return true, service.releaseCardGame(self, "dhmj", args[0], args[1])
		}
		switch command {
		case dhmjattack.TableDiscardCommand, dhmjattack.TableRespondCommand, dhmjattack.TableSelfWinCommand,
			dhmjattack.TableKongCommand, dhmjattack.TablePassSelfCommand, dhmjattack.TableTrusteeCommand:
			service.hits <- append([]any{command}, args...)
			if command == dhmjattack.TableDiscardCommand && len(args) == 4 && args[2] == uint64(0) {
				return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.invalid_turn", "无效轮次")
			}
			return true, nil
		}
	case molerpc.ServiceName:
		switch command {
		case molerpc.MoleHitCommand:
			if len(args) != 6 || args[2] != "attack" {
				return nil, runtime.ErrInvalidCommandArguments
			}
			service.hits <- append(append([]any(nil), args[:2]...), args[3:]...)
			service.attempts++
			if service.attempts == 1 {
				switch service.scenario {
				case "target-first":
					return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.target_unavailable", "target gone")
				case "timeout-first":
					return nil, runtime.ErrCallTimeout
				case "busy-first":
					return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.busy", "busy")
				}
			}
			switch args[3] {
			case "target-gone":
				return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.target_unavailable", "target gone")
			case "timeout":
				return nil, runtime.ErrCallTimeout
			case "busy":
				return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "mole.busy", "busy")
			case "wrong-class":
				return nil, runtime.NewStatusError(runtime.ErrorClassRuntime, "mole.target_unavailable", "wrong class")
			}
			if args[3] == "rejected-action" {
				return map[string]any{"hit_id": "hit-rejected", "action_id": args[3], "status": "rejected"}, nil
			}
			return map[string]any{"hit_id": "hit-1", "action_id": args[3], "spawn_seq": args[4], "hole": args[5], "status": "accepted", "debit": int64(100), "credit": int64(0), "balance": int64(900), "available": int64(900), "revision": uint64(2)}, nil
		case molerpc.MoleSnapshotCommand:
			snapshot := fixtureSnapshot()
			snapshot["players"] = []any{map[string]any{"user_id": args[0], "seat": int64(0)}}
			snapshot["targets"].([]any)[0].(map[string]any)["spawn_seq"] = uint64(10)
			return snapshot, nil
		}
	}
	return nil, runtime.ErrUnknownCommand
}

var errFixtureStaleLogin = runtime.NewStatusError(runtime.ErrorClassDomain, "fixture.stale_login", "stale fixture login")

func fixtureReleaseGame(self gsr.ServiceContext, uid any, game string, claimID any) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := self.CallName(ctx, onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand, uid, game, game, claimID)
	return err
}

func (service *accessBackendFixture) releaseCardGame(self gsr.ServiceContext, game string, uid, login any) error {
	if service.current == nil || service.current["login_id"] != login {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	value, err := self.CallName(ctx, onlinerpc.ServiceName, 99)
	if err != nil {
		return err
	}
	location, _ := value.(map[string]any)
	if location["login_id"] != login {
		// 模拟局中换连接：旧 Agent 离桌后原座仍保留。
		return nil
	}
	claim := service.current["claim_id"]
	service.current = nil
	return fixtureReleaseGame(self, uid, game, claim)
}

func fixtureSnapshot() map[string]any {
	return map[string]any{"table_id": "attack", "seat": int64(0), "server_ms": time.Now().UnixMilli(), "targets": []any{map[string]any{"spawn_seq": uint64(9), "hole": int64(0), "deadline_ms": time.Now().Add(10 * time.Second).UnixMilli(), "claimed": false}}, "players": []any{}, "hits": []any{}}
}

type accessFixtureMain struct {
	barrier  *accessEntryBarrier
	ready    chan<- string
	hits     chan<- []any
	scenario string
}

var _ gsr.Service = (*accessFixtureMain)(nil)

func (service *accessFixtureMain) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	for _, role := range []string{authrpc.ServiceName, tokenrpc.ServiceName, onlinerpc.ServiceName, moleentry.ServiceName, molerpc.ServiceName, landlordrpc.ServiceName, "room-service", dhmjrpc.ServiceName, "dhmj-table-dhmj-1"} {
		id, err := self.CreateService(ctx, &accessBackendFixture{role: role, hits: service.hits, scenario: service.scenario, barrier: service.barrier})
		if err != nil {
			return err
		}
		if err := self.Node().RegisterService(cluster.ServiceName(role), id); err != nil {
			return err
		}
	}
	if err := self.Node().OpenCluster("backend"); err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(self.Node().ClusterListenAddress())
	if err != nil {
		return err
	}
	service.ready <- net.JoinHostPort("127.0.0.1", port)
	self.Exit()
	return nil
}

func (*accessFixtureMain) Handle(gsr.CommandContext, runtime.CommandID, ...any) (any, error) {
	return nil, runtime.ErrUnknownCommand
}

func (*accessFixtureMain) OnStop(context.Context) error { return nil }

func startAccessBusiness(t *testing.T, scenarios ...string) (string, string, <-chan []any) {
	t.Helper()
	scenario := ""
	if len(scenarios) != 0 {
		scenario = scenarios[0]
	}
	return startAccessBusinessFixture(t, scenario, nil)
}

func startAccessBusinessFixture(t *testing.T, scenario string, barrier *accessEntryBarrier) (string, string, <-chan []any) {
	t.Helper()
	accessAddress, gateAddress := testAddresses(t)
	ctx, cancel := context.WithCancel(context.Background())
	ready, hits := make(chan string, 1), make(chan []any, 8)
	backendDone := make(chan error, 1)
	backendLogs := t.TempDir()
	go func() {
		backendDone <- gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: backendLogs}, Cluster: gsr.ClusterConfig{Nodes: map[cluster.NodeID]string{"backend": "127.0.0.1:0", "access-01": accessAddress}}}, &accessFixtureMain{ready: ready, hits: hits, scenario: scenario, barrier: barrier})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-backendDone; err != nil {
			t.Error(err)
		}
	})
	var backend string
	select {
	case backend = <-ready:
	case err := <-backendDone:
		backendDone <- err
		t.Fatalf("backend: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("backend startup timed out")
	}
	routes := map[cluster.NodeID]string{"access-01": accessAddress, "login": backend, "online": backend, "mole": backend, "landlord": backend, "dhmj": backend}
	accessReady, accessDone := make(chan error, 1), make(chan error, 1)
	accessCtx, stopAccess := context.WithCancel(context.Background())
	accessLogs := t.TempDir()
	go func() {
		accessDone <- gsr.Run(accessCtx, gsr.Config{Logging: logging.Config{Directory: accessLogs}, Cluster: gsr.ClusterConfig{Nodes: routes}}, &readyMain{Service: NewMain("access-01", gateOptions{Address: gateAddress, MaxConnections: 8, MaxFrameBytes: 4096, MaxOutboundQueueBytes: 65536}), ready: accessReady})
	}()
	t.Cleanup(func() {
		stopAccess()
		if err := <-accessDone; err != nil {
			t.Error(err)
		}
	})
	if err := <-accessReady; err != nil {
		t.Fatal(err)
	}
	return gateAddress, backend, hits
}

func accessRequest(t *testing.T, client *accessClient, id demopb.MsgId, request proto.Message) *commonv1.Envelope {
	t.Helper()
	response, _ := accessRequestAndPushes(t, client, id, request)
	return response
}

// accessRequestAndPushes 保留请求等待期间交错到达的推送，避免故障用例漏掉早于响应的余额校正。
func accessRequestAndPushes(t *testing.T, client *accessClient, id demopb.MsgId, request proto.Message) (*commonv1.Envelope, []*commonv1.Envelope) {
	t.Helper()
	payload, err := proto.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := proto.Marshal(&commonv1.Envelope{MsgId: uint32(id), RequestId: 1, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	_ = client.SetWriteDeadline(time.Now().Add(time.Second))
	if err := client.WriteMessage(websocket.BinaryMessage, client.authenticatedFrame(frame)); err != nil {
		t.Fatal(err)
	}
	var pushes []*commonv1.Envelope
	for {
		envelope := readAccessEnvelope(t, client)
		if envelope.RequestId != 0 {
			return envelope, pushes
		}
		pushes = append(pushes, envelope)
	}
}

func readAccessEnvelope(t *testing.T, client *accessClient) *commonv1.Envelope {
	t.Helper()
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, contents, err := client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	envelope := &commonv1.Envelope{}
	if err := proto.Unmarshal(contents, envelope); err != nil {
		t.Fatal(err)
	}
	return envelope
}

type accessFixtureCaller struct {
	work   func(gsr.ServiceContext) error
	cancel context.CancelFunc
}

var _ gsr.Service = (*accessFixtureCaller)(nil)

func (service *accessFixtureCaller) OnStart(_ context.Context, self gsr.ServiceContext) error {
	err := service.work(self)
	service.cancel()
	self.Exit()
	return err
}

func (*accessFixtureCaller) Handle(gsr.CommandContext, runtime.CommandID, ...any) (any, error) {
	return nil, runtime.ErrUnknownCommand
}

func (*accessFixtureCaller) OnStop(context.Context) error { return nil }

func accessFixtureRPC(t *testing.T, address string, command runtime.CommandID, args ...any) any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var value any
	main := &accessFixtureCaller{cancel: cancel, work: func(self gsr.ServiceContext) error {
		var err error
		value, err = self.Cluster().Call(ctx, "backend", onlinerpc.ServiceName, command, args...)
		return err
	}}
	err := gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: map[cluster.NodeID]string{"backend": address}}}, main)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
