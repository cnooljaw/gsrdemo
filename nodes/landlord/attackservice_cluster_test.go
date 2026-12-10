package main

import (
	"context"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	"github.com/cnooljaw/gsrdemo/common/rpc/landlordattack"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/rpc/settlementread"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

const landlordTestNode, landlordTestRoom, landlordTestInstance = "landlord", "1001", "fixture"

func newTestRoomService(settlementNode cluster.NodeID) *roomService {
	room := newRoomService(landlordJournal{}, landlordTestNode, settlementNode, landlordTestRoom, landlordTestInstance)
	room.room.Mode = gamenode.Serving
	return room
}

type landlordTestMain struct {
	node     string
	services map[string]gsr.Service
	ready    chan string
}

var _ gsr.Service = (*landlordTestMain)(nil)

func (main *landlordTestMain) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	start := func(name string, service gsr.Service) (runtime.ServiceID, error) {
		id, err := self.CreateService(ctx, service)
		if err != nil {
			return 0, err
		}
		return id, self.Node().RegisterService(cluster.ServiceName(name), id)
	}
	ids := make(map[string]runtime.ServiceID, len(main.services))
	for name, service := range main.services {
		if name == roomServiceName && main.node == landlordTestNode {
			continue
		}
		id, err := start(name, service)
		if err != nil {
			return err
		}
		ids[name] = id
	}
	if directory := main.services[roomServiceName]; directory != nil && main.node == landlordTestNode {
		if fixture, ok := directory.(*landlordTestDirectory); ok {
			fixture.bind(ids)
		}
		if _, err := start(roomServiceName, directory); err != nil {
			return err
		}
	}
	if err := self.Node().OpenCluster(cluster.NodeID(main.node)); err != nil {
		return err
	}
	main.ready <- self.Node().ClusterListenAddress()
	self.Exit()
	return nil
}

func (main *landlordTestMain) OnStop(context.Context) error {
	return nil
}

func (main *landlordTestMain) Handle(gsr.CommandContext, runtime.CommandID, ...any) (any, error) {
	return nil, runtime.ErrUnknownCommand
}

// landlordTestDirectory 在目录 runner 启动前用实际 ServiceID 装配预建牌桌。
type landlordTestDirectory struct {
	gsr.Service
	bind func(map[string]runtime.ServiceID)
}

// 预建牌桌夹具直接从已接客的目录开始；真实启动由进程验收覆盖。
func (*landlordTestDirectory) OnStart(context.Context, gsr.ServiceContext) error { return nil }

type landlordTableSeed struct {
	id      gametable.ID
	members [3]gametable.Member
	sealed  bool
}

func landlordTableSeeds(tables ...*attackService) []landlordTableSeed {
	seeds := make([]landlordTableSeed, 0, len(tables))
	for _, service := range tables {
		seed := landlordTableSeed{id: service.game.tableID, sealed: service.game.Phase != "waiting"}
		for seat, player := range service.game.Players {
			seed.members[seat] = gametable.Member{UserID: player.UserID, LoginID: player.LoginID, Membership: player.Membership}
		}
		seeds = append(seeds, seed)
	}
	return seeds
}

func (seed landlordTableSeed) register(directory *roomService, id runtime.ServiceID) {
	directory.tables.Add(seed.id, id)
	now := time.Now()
	occupied := false
	for _, member := range seed.members {
		if member.UserID != 0 {
			directory.tables.Reserve(seed.id, member, now.Add(reservationTimeout))
			occupied = true
		}
	}
	if occupied {
		directory.tables.Reconcile(seed.id, seed.members[:], now)
	}
	directory.tables.SetSealed(seed.id, seed.sealed)
}

func directoryForLandlordClusterTables(tables ...*attackService) *landlordTestDirectory {
	directory := newTestRoomService("settlement")
	for _, service := range tables {
		service.roomID, service.instance = landlordTestRoom, landlordTestInstance
	}
	seeds := landlordTableSeeds(tables...)
	return &landlordTestDirectory{Service: directory, bind: func(ids map[string]runtime.ServiceID) {
		for _, seed := range seeds {
			seed.register(directory, ids[string(tableServiceName(seed.id))])
		}
	}}
}

type landlordTestBackend struct{ logins map[uint64]string }

var _ gsr.Service = (*landlordTestBackend)(nil)

func (backend *landlordTestBackend) OnStart(context.Context, gsr.ServiceContext) error {
	return nil
}

func (backend *landlordTestBackend) OnStop(context.Context) error {
	return nil
}

func (backend *landlordTestBackend) currentLogin(uid uint64) string {
	if login := backend.logins[uid]; login != "" {
		return login
	}
	return "login"
}

func (backend *landlordTestBackend) Handle(_ gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	uid := args[0].(uint64)
	switch cmd {
	case onlinerpc.BindCommand:
		backend.logins[uid] = args[1].(string)
		return nil, nil
	case onlinerpc.LookupCommand:
		return map[string]any{"login_id": backend.currentLogin(uid), "access_node": "access-01", "agent_name": "agent"}, nil
	case settlementread.GetBalanceCommand:
		return map[string]any{"user_id": uid, "amount": int64(10000), "version": uint64(1)}, nil
	}
	return nil, runtime.ErrUnknownCommand
}

func startLandlordTestNode(t *testing.T, routes map[cluster.NodeID]string, node string, services map[string]gsr.Service) {
	t.Helper()
	nodes := map[cluster.NodeID]string{}
	for k, v := range routes {
		nodes[k] = v
	}
	// Call 沿原连接回复，不再预选回调端口；启动时由系统直接分配。
	nodes[cluster.NodeID(node)] = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan string, 1)
	go func() {
		done <- gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: nodes}}, &landlordTestMain{node, services, ready})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("node did not stop")
		}
	})
	select {
	case address := <-ready:
		_, port, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatal(err)
		}
		routes[cluster.NodeID(node)] = net.JoinHostPort("127.0.0.1", port)
	case err := <-done:
		done <- err
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("node did not start")
	}
}

type landlordTestCaller struct {
	ctx        context.Context
	cancel     context.CancelFunc
	node, name string
	cmd        runtime.CommandID
	args       []any
	value      any
	err        error
}

var _ gsr.Service = (*landlordTestCaller)(nil)

func (caller *landlordTestCaller) OnStart(_ context.Context, self gsr.ServiceContext) error {
	caller.value, caller.err = self.Cluster().Call(caller.ctx, cluster.NodeID(caller.node), cluster.ServiceName(caller.name), caller.cmd, caller.args...)
	caller.cancel()
	self.Exit()
	return nil
}

func (caller *landlordTestCaller) OnStop(context.Context) error {
	return nil
}

func (caller *landlordTestCaller) Handle(gsr.CommandContext, runtime.CommandID, ...any) (any, error) {
	return nil, runtime.ErrUnknownCommand
}

func landlordTestRPC(t *testing.T, routes map[cluster.NodeID]string, node, name string, cmd runtime.CommandID, args ...any) (any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	caller := &landlordTestCaller{ctx: ctx, cancel: cancel, node: node, name: name, cmd: cmd, args: args}
	if err := gsr.Run(ctx, gsr.Config{Logging: logging.Config{Directory: t.TempDir()}, Cluster: gsr.ClusterConfig{Nodes: routes}}, caller); err != nil {
		t.Fatal(err)
	}
	return caller.value, caller.err
}

func landlordTestValue(t *testing.T, routes map[cluster.NodeID]string, node, name string, cmd runtime.CommandID, args ...any) any {
	t.Helper()
	value, err := landlordTestRPC(t, routes, node, name, cmd, args...)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func joinLandlordTest(t *testing.T, routes map[cluster.NodeID]string, uid uint64, login string) (map[string]any, string) {
	t.Helper()
	landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.BindCommand, uid, login)
	candidate, err := identifier("claim-")
	if err != nil {
		t.Fatal(err)
	}
	claim := landlordTestValue(t, routes, "online", onlinerpc.ServiceName, onlinerpc.ClaimRoomGameCommand, uid, login, gameName, landlordTestRoom, candidate).(map[string]any)
	resume := claim["claim_id"] != candidate
	command, args := runtime.CommandID(landlordrpc.ResolveCommand), []any{uid, login}
	if resume {
		command, args = landlordrpc.ResumeCommand, append(args, claim["claim_id"])
	}
	route := landlordTestValue(t, routes, "landlord", landlordrpc.ServiceName, command, args...).(map[string]any)
	serviceName := route["service_name"].(string)
	return landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableJoinGameCommand, uid, login, "access-01", "agent", route["membership"], claim["claim_id"], resume).(map[string]any), serviceName
}

// landlordReadyProbe 不创建 Pulse，固定快照观察时序；仅让第一次封桌 Send 未被接纳。
type landlordReadyProbe struct {
	*attackService
	sealAttempts int
}

var _ gsr.Service = (*landlordReadyProbe)(nil)

func (*landlordReadyProbe) OnStart(context.Context, gsr.ServiceContext) error { return nil }

func (probe *landlordReadyProbe) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == 99 {
		return int64(probe.sealAttempts), nil
	}
	return probe.attackService.Handle(&landlordReadyContext{CommandContext: self, probe: probe}, cmd, args...)
}

type landlordReadyContext struct {
	gsr.CommandContext
	probe *landlordReadyProbe
}

var _ gsr.CommandContext = (*landlordReadyContext)(nil)

func (self *landlordReadyContext) SendName(name cluster.ServiceName, cmd runtime.CommandID, args ...any) error {
	if name == roomServiceName && cmd == sealCommand {
		self.probe.sealAttempts++
		if self.probe.sealAttempts == 1 {
			return runtime.ErrMailboxFull
		}
	}
	return self.CommandContext.SendName(name, cmd, args...)
}

// TestReadyFailureKeepsTableAndRetryDealsOnce 保护第三人准备失败不改变原桌，重试成功后重复 Ready 不再次封桌或发牌。
func TestReadyFailureKeepsTableAndRetryDealsOnce(t *testing.T) {
	table, _ := occupiedLandlordTable()
	table.game.Players[0].Ready, table.game.Players[1].Ready = true, true
	serviceName := string(tableServiceName(table.game.tableID))
	probe := &landlordReadyProbe{attackService: table}
	routes := map[cluster.NodeID]string{}
	startLandlordTestNode(t, routes, "online", map[string]gsr.Service{
		onlinerpc.ServiceName: &claimTestOnline{roomError: runtime.ErrCallTimeout},
	})
	startLandlordTestNode(t, routes, "settlement", map[string]gsr.Service{settlementread.ServiceName: &landlordTestBackend{}})
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: directoryForLandlordClusterTables(table), serviceName: probe})
	before := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(3), "login").(map[string]any)
	delete(before, "server_ms")
	for _, want := range []error{runtime.ErrCallTimeout, runtime.ErrMailboxFull} {
		if _, err := landlordTestRPC(t, routes, "landlord", serviceName, landlordattack.TableReadyCommand, uint64(3), "login"); !errors.Is(err, want) {
			t.Fatalf("第三人准备应返回 %v，实际为 %v", want, err)
		}
		after := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(3), "login").(map[string]any)
		delete(after, "server_ms")
		if !reflect.DeepEqual(before, after) {
			t.Fatal("失败的 Ready 改变了准备、轮次或手牌")
		}
	}
	if landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableReadyCommand, uint64(3), "login") != true {
		t.Fatal("准备未确认")
	}
	dealt := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(3), "login").(map[string]any)
	if dealt["phase"] != "calling" || dealt["turn"] != before["turn"].(uint64)+1 || len(dealt["hand"].([]any)) != 17 || len(dealt["bottom"].([]any)) != 0 {
		t.Fatal("重试未正常发牌或提前公开底牌")
	}
	for _, value := range dealt["players"].([]any) {
		if value.(map[string]any)["ready"] != true {
			t.Fatal("重试发牌后遗漏了准备状态")
		}
	}
	if _, err := landlordTestRPC(t, routes, "landlord", serviceName, landlordattack.TableReadyCommand, uint64(3), "login"); !errors.Is(err, errLandlordBusy) {
		t.Fatalf("发牌后仍接受重复 Ready: %v", err)
	}
	current := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(3), "login").(map[string]any)
	delete(dealt, "server_ms")
	delete(current, "server_ms")
	if !reflect.DeepEqual(dealt, current) || landlordTestValue(t, routes, "landlord", serviceName, 99) != int64(2) {
		t.Fatal("重复 Ready 改变了已发的牌、轮次或重复封桌")
	}
}

// TestTrusteeControlAndIdentity 保护本人可开启/取消托管，旧登录和托管中的手动出牌不能改变本轮。
func TestTrusteeControlAndIdentity(t *testing.T) {
	game := testLandlordGame(t)
	game.Players[0].Hand = []int64{3, 4}
	game.Players[0].AccessNode, game.Players[0].AgentName = "access", "agent"
	service := newAttackService(game.tableID, landlordJournal{}, nil, "settlement")
	service.game = *game
	routes := map[cluster.NodeID]string{}
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{string(tableServiceName(game.tableID)): &landlordReadyProbe{attackService: service}})
	if landlordTestValue(t, routes, "landlord", string(tableServiceName(game.tableID)), landlordattack.TableTrusteeCommand, uint64(1), "login", true) != true {
		t.Fatal("未确认托管")
	}
	view := landlordTestValue(t, routes, "landlord", string(tableServiceName(game.tableID)), landlordattack.TableSnapshotCommand, uint64(1), "login").(map[string]any)
	if view["players"].([]any)[0].(map[string]any)["trustee"] != true || view["server_ms"].(int64) == 0 {
		t.Fatal("场景未包含托管和服务器时间")
	}
	if _, err := landlordTestRPC(t, routes, "landlord", string(tableServiceName(game.tableID)), landlordattack.TablePlayCommand, uint64(1), "login", game.Turn, []any{int64(3)}); !errors.Is(err, errLandlordTurn) {
		t.Fatalf("托管中仍接受手动出牌: %v", err)
	}
	if _, err := landlordTestRPC(t, routes, "landlord", string(tableServiceName(game.tableID)), landlordattack.TableTrusteeCommand, uint64(1), "old-login", false); !errors.Is(err, errLandlordStale) {
		t.Fatalf("旧登录能够取消托管: %v", err)
	}
	if landlordTestValue(t, routes, "landlord", string(tableServiceName(game.tableID)), landlordattack.TableTrusteeCommand, uint64(1), "login", false) != true {
		t.Fatal("未确认取消托管")
	}
	if landlordTestValue(t, routes, "landlord", string(tableServiceName(game.tableID)), landlordattack.TablePlayCommand, uint64(1), "login", game.Turn, []any{int64(3)}) != true {
		t.Fatal("取消托管后不能正常出牌")
	}
}

// landlordTrusteeRecorder 记录三个连接收到的真实 Cluster 托管和出牌事件。
type landlordTrusteeRecorder struct{ events chan<- map[string]any }

var _ gsr.Service = (*landlordTrusteeRecorder)(nil)

func (*landlordTrusteeRecorder) OnStart(context.Context, gsr.ServiceContext) error { return nil }
func (*landlordTrusteeRecorder) OnStop(context.Context) error                      { return nil }
func (recorder *landlordTrusteeRecorder) Handle(_ gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == accessagent.LandlordTrusteePushCommand || cmd == accessagent.LandlordPlayPushCommand {
		event := args[1].(map[string]any)
		event["command"] = uint64(cmd)
		recorder.events <- event
	}
	return nil, nil
}

// TestPlayTimeoutBroadcastsTrusteeThenAction 保护真实 Pulse 先通知全桌进入托管，再通知同一自动出牌。
func TestPlayTimeoutBroadcastsTrusteeThenAction(t *testing.T) {
	game := testLandlordGame(t)
	game.Players[0].Hand = []int64{3, 4}
	for i := range game.Players {
		game.Players[i].AccessNode, game.Players[i].AgentName = "access", "agent"
	}
	game.Deadline = time.Now().Add(-time.Second)
	service := newAttackService(game.tableID, landlordJournal{}, nil, "settlement")
	service.game = *game
	events := make(chan map[string]any, 6)
	routes := map[cluster.NodeID]string{}
	startLandlordTestNode(t, routes, "access", map[string]gsr.Service{"agent": &landlordTrusteeRecorder{events: events}})
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{string(tableServiceName(game.tableID)): &landlordSettlementProbe{service}, landlordrpc.ServiceName: directoryForLandlordClusterTables(service)})
	var previous uint64
	for i := range 6 {
		select {
		case event := <-events:
			want := uint64(accessagent.LandlordTrusteePushCommand)
			if i >= 3 {
				want = uint64(accessagent.LandlordPlayPushCommand)
			}
			if event["command"] != want || event["user_id"] != uint64(1) {
				t.Fatalf("自动动作事件顺序或身份错误: %v", event)
			}
			revision := event["revision"].(uint64)
			if i == 0 || i == 3 {
				if revision <= previous {
					t.Fatal("事件序号没有递增")
				}
				previous = revision
			} else if revision != previous {
				t.Fatal("同桌广播序号不一致")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("托管事件没有到达全部玩家")
		}
	}
}

// landlordMemberPushRecorder 观察剩余在线座位收到的成员事件，计数和最后事件均由本 Service 管理。
type landlordMemberPushRecorder struct {
	count  int64
	latest map[string]any
}

var _ gsr.Service = (*landlordMemberPushRecorder)(nil)

func (*landlordMemberPushRecorder) OnStart(context.Context, gsr.ServiceContext) error { return nil }
func (*landlordMemberPushRecorder) OnStop(context.Context) error                      { return nil }
func (recorder *landlordMemberPushRecorder) Handle(_ gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == 99 {
		return map[string]any{"count": recorder.count, "snapshot": recorder.latest}, nil
	}
	if cmd != accessagent.LandlordSeatPushCommand {
		return nil, runtime.ErrUnknownCommand
	}
	view := args[1].(map[string]any)
	recorder.count++
	recorder.latest = view
	return nil, nil
}

// landlordReclaimProbe 不启用周期 Timer，测试显式推进 Tick 或 Join，并观察指定成员释放失败前后的通知。
type landlordReclaimProbe struct {
	*attackService
	blockedUID uint64
}

var _ gsr.Service = (*landlordReclaimProbe)(nil)

func (*landlordReclaimProbe) OnStart(context.Context, gsr.ServiceContext) error { return nil }
func (probe *landlordReclaimProbe) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd != 98 && cmd != landlordattack.TableJoinGameCommand {
		return probe.attackService.Handle(self, cmd, args...)
	}
	current := &landlordReclaimContext{CommandContext: self, blockedUID: probe.blockedUID}
	var value any
	var err error
	if cmd == 98 {
		err = probe.handleTick(current)
	} else {
		value, err = probe.attackService.Handle(current, cmd, args...)
	}
	// 同一推送目标随后处理 Call，确保前面的 Send 已被观察端处理，避免用睡眠猜测送达时间。
	if _, barrierErr := remote(self, "access", "agent", 99); barrierErr != nil {
		return nil, runtime.NewStatusError(runtime.ErrorClassDomain, "test.push_observer_unavailable", barrierErr.Error())
	}
	return value, err
}

type landlordReclaimContext struct {
	gsr.CommandContext
	blockedUID uint64
}

var _ gsr.CommandContext = (*landlordReclaimContext)(nil)

func (*landlordReclaimContext) Source() runtime.ServiceID { return 1 }
func (self *landlordReclaimContext) CallName(ctx context.Context, name cluster.ServiceName, cmd runtime.CommandID, args ...any) (any, error) {
	if name == roomServiceName && cmd == releaseCommand && args[0] == self.blockedUID {
		return nil, runtime.ErrMailboxFull
	}
	return self.CommandContext.CallName(ctx, name, cmd, args...)
}

// TestReclaimedMembersPushEvents 保护每次实际回收和部分成功均通知剩余玩家，新预留或空转 Tick 不额外推送。
func TestReclaimedMembersPushEvents(t *testing.T) {
	for _, scenario := range []struct {
		name, phase    string
		blockedUID     uint64
		newReservation bool
		players        int
		pushes         int64
	}{
		{name: "waiting", phase: "waiting", players: 1, pushes: 2},
		{name: "partial_failure", phase: "waiting", blockedUID: 2, players: 2, pushes: 1},
		{name: "new_reservations", phase: "waiting", newReservation: true, players: 3},
		{name: "settled", phase: "finished", players: 1, pushes: 2},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			table, _ := occupiedLandlordTable()
			serviceName := string(tableServiceName(table.game.tableID))
			table.game.Phase = scenario.phase
			if scenario.phase == "finished" {
				table.game.Landlord, table.game.Winner = 0, 2
				table.settlement.prepareOperation(table.game)
				table.settlement.operation.Status = "committed"
			}
			for seat := range 2 {
				table.game.detach(seat)
			}
			directory := directoryForLandlordClusterTables(table)
			if scenario.newReservation {
				bind := directory.bind
				tableID := table.game.tableID
				directory.bind = func(ids map[string]runtime.ServiceID) {
					bind(ids)
					for _, uid := range []uint64{1, 2} {
						member := gametable.Member{UserID: uid, LoginID: "new-login", Membership: "new-membership"}
						directory.Service.(*roomService).tables.Reserve(tableID, member, time.Now().Add(reservationTimeout))
					}
				}
			}
			routes := map[cluster.NodeID]string{}
			startLandlordTestNode(t, routes, "access", map[string]gsr.Service{"agent": &landlordMemberPushRecorder{}})
			startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{
				landlordrpc.ServiceName: directory, serviceName: &landlordReclaimProbe{attackService: table, blockedUID: scenario.blockedUID},
			})
			_, err := landlordTestRPC(t, routes, "landlord", serviceName, 98)
			if (scenario.blockedUID != 0 && !errors.Is(err, runtime.ErrMailboxFull)) || (scenario.blockedUID == 0 && err != nil) {
				t.Fatalf("Tick 结果与注入不符: %v", err)
			}
			view := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(3), "login").(map[string]any)
			if len(view["players"].([]any)) != scenario.players {
				t.Fatal("回收后的座位数量不正确")
			}
			observed := landlordTestValue(t, routes, "access", "agent", 99).(map[string]any)
			if observed["count"] != scenario.pushes {
				t.Fatalf("成员变化推送次数不符: %v", observed)
			}
			if scenario.pushes != 0 && observed["snapshot"].(map[string]any)["joined"] != false {
				t.Fatal("未广播座位离开")
			}
			landlordTestValue(t, routes, "landlord", serviceName, 98)
			idle := landlordTestValue(t, routes, "access", "agent", 99).(map[string]any)
			if !reflect.DeepEqual(observed, idle) {
				t.Fatal("空转或退避 Tick 重复推送")
			}
		})
	}
}

// TestJoinReclaimPushesCurrentMembers 保护 Join 回收过程逐项通知现有玩家，失败仍保留已发生的事件。
func TestJoinReclaimPushesCurrentMembers(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		blockedUID uint64
		players    int
		pushes     int64
	}{
		{name: "partial_failure", blockedUID: 2, players: 2, pushes: 1},
		{name: "failure_without_change", blockedUID: 1, players: 3},
		{name: "joined_after_reclaim", players: 2, pushes: 3},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			table, _ := occupiedLandlordTable()
			serviceName := string(tableServiceName(table.game.tableID))
			// 目录已放位而旧座仍在本桌，模拟第一次 Release 的回执丢失。
			table.game.detach(0)
			table.game.detach(1)
			directory := directoryForLandlordClusterTables(table)
			bind := directory.bind
			tableID := table.game.tableID
			old := gametable.Member{UserID: 1, LoginID: "login", Membership: table.game.Players[0].Membership}
			joining := gametable.Member{UserID: 4, LoginID: "login", Membership: "new-member"}
			directory.bind = func(ids map[string]runtime.ServiceID) {
				bind(ids)
				tables := &directory.Service.(*roomService).tables
				tables.Release(tableID, old)
				tables.Reserve(tableID, joining, time.Now().Add(reservationTimeout))
			}
			routes := make(map[cluster.NodeID]string)
			startLandlordTestNode(t, routes, "access", map[string]gsr.Service{"agent": &landlordMemberPushRecorder{}})
			startClaimTestOnline(t, routes, map[uint64]string{joining.UserID: "claim-4"})
			startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{
				landlordrpc.ServiceName: directory, serviceName: &landlordReclaimProbe{attackService: table, blockedUID: scenario.blockedUID},
			})
			_, err := landlordTestRPC(t, routes, "landlord", serviceName, landlordattack.TableJoinGameCommand, joining.UserID, joining.LoginID, "access-01", "agent", joining.Membership, "claim-4", false)
			if (scenario.blockedUID != 0 && !errors.Is(err, runtime.ErrMailboxFull)) || (scenario.blockedUID == 0 && err != nil) {
				t.Fatalf("Join 没有保留原处理结果: %v", err)
			}
			view := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(3), "login").(map[string]any)
			if len(view["players"].([]any)) != scenario.players {
				t.Fatal("Join 后的实际成员数量不正确")
			}
			observed := landlordTestValue(t, routes, "access", "agent", 99).(map[string]any)
			if observed["count"] != scenario.pushes {
				t.Fatalf("成员变化推送次数不符: %v", observed)
			}
			if scenario.pushes != 0 && observed["snapshot"].(map[string]any)["joined"] != (scenario.blockedUID == 0) {
				t.Fatal("成员变化事件与 Join 结果不符")
			}
			_, memberErr := landlordTestRPC(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(4), "login")
			if (scenario.blockedUID != 0 && !errors.Is(memberErr, errLandlordStale)) || (scenario.blockedUID == 0 && memberErr != nil) {
				t.Fatalf("入座身份与 Join 结果不符: %v", memberErr)
			}
		})
	}
}

// landlordLeaveProbe 不创建 Pulse，固定下一次 Join 先于后台回收；仅对第一次 Release 注入失败。
type landlordLeaveProbe struct {
	*attackService
	afterRelease bool
	releaseCalls int
}

var _ gsr.Service = (*landlordLeaveProbe)(nil)

func (*landlordLeaveProbe) OnStart(context.Context, gsr.ServiceContext) error { return nil }

func (probe *landlordLeaveProbe) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == 98 {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		return self.CallName(ctx, roomServiceName, releaseCommand, args...)
	}
	if cmd == 99 {
		return int64(probe.releaseCalls), nil
	}
	return probe.attackService.Handle(&landlordLeaveContext{CommandContext: self, probe: probe}, cmd, args...)
}

type landlordLeaveContext struct {
	gsr.CommandContext
	probe *landlordLeaveProbe
}

var _ gsr.CommandContext = (*landlordLeaveContext)(nil)

func (self *landlordLeaveContext) CallName(ctx context.Context, name cluster.ServiceName, cmd runtime.CommandID, args ...any) (any, error) {
	if name != landlordrpc.ServiceName || cmd != releaseCommand {
		return self.CommandContext.CallName(ctx, name, cmd, args...)
	}
	self.probe.releaseCalls++
	if self.probe.releaseCalls == 1 && !self.probe.afterRelease {
		return nil, context.DeadlineExceeded
	}
	value, err := self.CommandContext.CallName(ctx, name, cmd, args...)
	if self.probe.releaseCalls == 1 && err == nil {
		return nil, context.DeadlineExceeded
	}
	return value, err
}

// TestJoinReconcilesUnconfirmedLeave 保护新人早于 Pulse 到达时能收掉旧座位，同用户新预留则保留座位并隔离迟到清理。
func TestJoinReconcilesUnconfirmedLeave(t *testing.T) {
	for _, afterRelease := range []bool{true, false} {
		name, uid, login := "new_player_before_pulse", uint64(4), "login"
		if !afterRelease {
			name, uid, login = "rejoin_before_release", 1, "new-login"
		}
		t.Run(name, func(t *testing.T) {
			table, _ := occupiedLandlordTable()
			var claims map[uint64]string
			if !afterRelease {
				table.game.Players[0].ClaimID = "original-claim"
				claims = map[uint64]string{uid: "original-claim"}
			}
			old := table.game.Players[0]
			probe := &landlordLeaveProbe{attackService: table, afterRelease: afterRelease}
			routes := map[cluster.NodeID]string{}
			startClaimTestOnline(t, routes, claims)
			startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: directoryForLandlordClusterTables(table), string(tableServiceName(table.game.tableID)): probe})
			if left := landlordTestValue(t, routes, "landlord", string(tableServiceName(table.game.tableID)), landlordattack.TableLeaveCommand, uint64(1), "login"); left != true {
				t.Fatal("释放错误阻止了接纳离开")
			}
			joined, _ := joinLandlordTest(t, routes, uid, login)
			if joined["table_id"] != string(table.game.tableID) || len(joined["players"].([]any)) != 3 {
				t.Fatal("Join 未复用原桌的空位")
			}
			if calls := landlordTestValue(t, routes, "landlord", string(tableServiceName(table.game.tableID)), 99); calls != int64(2) {
				t.Fatalf("Join 没有主动核对待回收座位: %v", calls)
			}
			if _, err := landlordTestRPC(t, routes, "landlord", string(tableServiceName(table.game.tableID)), landlordattack.TableSnapshotCommand, uint64(1), "login"); err == nil {
				t.Fatal("旧成员仍能访问牌桌")
			}
			if !afterRelease {
				if released := landlordTestValue(t, routes, "landlord", string(tableServiceName(table.game.tableID)), 98,
					old.UserID, old.LoginID, string(table.game.tableID), old.Membership, true); released != false {
					t.Fatal("旧清理释放了新预留")
				}
				landlordTestValue(t, routes, "landlord", string(tableServiceName(table.game.tableID)), landlordattack.TableSnapshotCommand, uid, login)
			}
		})
	}
}

// TestLandlordDirectoryAcceptsOnlyOwningTable 保护目录的本地命令及已登记桌的 ServiceID 校验。
func TestLandlordDirectoryAcceptsOnlyOwningTable(t *testing.T) {
	mainTable, _ := occupiedLandlordTable()
	otherTable := newAttackService("another-table", landlordJournal{}, nil, "settlement")
	directory := directoryForLandlordClusterTables(mainTable, otherTable)
	name := string(tableServiceName(mainTable.game.tableID))
	otherName := string(tableServiceName(otherTable.game.tableID))
	routes := make(map[cluster.NodeID]string)
	startLandlordTestNode(t, routes, landlordTestNode, map[string]gsr.Service{
		roomServiceName: directory,
		name:            &landlordLeaveProbe{attackService: mainTable},
		otherName:       &landlordLeaveProbe{attackService: otherTable},
	})
	for _, command := range []runtime.CommandID{checkRouteCommand, sealCommand, releaseCommand, reconcileReservationsCommand} {
		_, err := landlordTestRPC(t, routes, landlordTestNode, roomServiceName, command)
		if !errors.Is(err, runtime.ErrUnknownCommand) {
			t.Fatalf("跨节点目录命令 %d 未被拒绝：%v", command, err)
		}
	}
	args := []any{uint64(1), "login", "table-cleanup", "member-0", true}
	if _, err := landlordTestRPC(t, routes, landlordTestNode, otherName, 98, args...); !errors.Is(err, runtime.ErrUnknownCommand) {
		t.Fatalf("其他本地桌可以释放原桌成员：%v", err)
	}
	if released := landlordTestValue(t, routes, landlordTestNode, name, 98, args...); released != true {
		t.Fatalf("本桌释放未被确认：%v", released)
	}
}

type landlordSlowRelease struct{ *roomService }

var _ gsr.Service = (*landlordSlowRelease)(nil)

func (directory *landlordSlowRelease) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == releaseCommand {
		time.Sleep(1100 * time.Millisecond)
	}
	return directory.roomService.Handle(self, cmd, args...)
}

// TestSlowMemberReleaseKeepsSnapshotResponsive 保护目录释放超过 Call 预算时，Pulse 退避使积压 Tick 不会饿死本桌快照。
func TestSlowMemberReleaseKeepsSnapshotResponsive(t *testing.T) {
	table, _ := occupiedLandlordTable()
	table.game.detach(0)
	directory := directoryForLandlordClusterTables(table)
	routes := map[cluster.NodeID]string{}
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{
		landlordrpc.ServiceName:                      &landlordTestDirectory{Service: &landlordSlowRelease{directory.Service.(*roomService)}, bind: directory.bind},
		string(tableServiceName(table.game.tableID)): &landlordSettlementProbe{table},
	})
	time.Sleep(2200 * time.Millisecond)
	if _, err := landlordTestRPC(t, routes, "landlord", string(tableServiceName(table.game.tableID)), landlordattack.TableSnapshotCommand, uint64(2), "login"); err != nil {
		t.Fatalf("慢目录引起积压 Tick，导致快照无法响应: %v", err)
	}
}

// TestAttackRejoinAndPulse 保护随机凑桌、叫抢中的原手牌重连、旧身份清理隔离及真实 Pulse 超时推进，其他桌仍可准备。
func TestAttackRejoinAndPulse(t *testing.T) {
	routes := map[cluster.NodeID]string{}
	startClaimTestOnline(t, routes, nil)
	reads := map[string]gsr.Service{}
	for _, name := range []string{settlementread.ServiceName} {
		reads[name] = &landlordTestBackend{}
	}
	startLandlordTestNode(t, routes, "settlement-02", reads)
	startLandlordTestNode(t, routes, "landlord", map[string]gsr.Service{landlordrpc.ServiceName: newTestRoomService("settlement-02")})
	var first map[string]any
	tableID, serviceName := "", ""
	for uid := uint64(1); uid <= 3; uid++ {
		view, resolvedService := joinLandlordTest(t, routes, uid, "login")
		if tableID == "" {
			tableID, serviceName = view["table_id"].(string), resolvedService
		}
		if tableID != view["table_id"] || serviceName != resolvedService || tableID == serviceName {
			t.Fatal("未凑到同桌")
		}
		if landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableReadyCommand, uid, "login") != true {
			t.Fatal("准备未确认")
		}
		first = landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uid, "login").(map[string]any)
	}
	if first["phase"] != "calling" || len(first["bottom"].([]any)) != 0 {
		t.Fatal("未进入叫地主或提前泄露底牌")
	}
	actorUID := first["players"].([]any)[int(first["turn_seat"].(int64))].(map[string]any)["user_id"].(uint64)
	if _, err := landlordTestRPC(t, routes, "landlord", serviceName, landlordattack.TableRobCommand, actorUID, "login", first["turn"], true); err == nil {
		t.Fatal("叫地主阶段接受了抢地主")
	}
	initialTurn := first["turn"].(uint64)
	initialSeat := first["turn_seat"].(int64)
	own := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(1), "login").(map[string]any)
	seat := int(own["seat"].(int64))
	isTrustee := func(view map[string]any) bool {
		return view["players"].([]any)[seat].(map[string]any)["trustee"] == true
	}
	if landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableTrusteeCommand, uint64(1), "login", true) != true {
		t.Fatal("在线玩家未能开启托管")
	}
	if repeated, _ := joinLandlordTest(t, routes, 1, "login"); !isTrustee(repeated) {
		t.Fatal("同一连接重复入桌清除了托管")
	}
	if landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableLeaveCommand, uint64(1), "login") != true {
		t.Fatal("局中离开未确认")
	}
	rejoined, _ := joinLandlordTest(t, routes, 1, "new-login")
	if rejoined["table_id"] != tableID || !reflect.DeepEqual(own["hand"], rejoined["hand"]) || isTrustee(rejoined) {
		t.Fatal("重连未保留原桌、手牌或未解除托管")
	}
	if _, err := landlordTestRPC(t, routes, "landlord", serviceName, landlordattack.TableLeaveCommand, uint64(1), "login"); err == nil {
		t.Fatal("旧身份仍可离开新成员")
	}
	second, other := joinLandlordTest(t, routes, 4, "login")
	if second["table_id"] == tableID {
		t.Fatal("第四人进入满桌")
	}

	landlordTestValue(t, routes, "landlord", other, landlordattack.TableReadyCommand, uint64(4), "login")
	if view := landlordTestValue(t, routes, "landlord", other, landlordattack.TableSnapshotCommand, uint64(4), "login").(map[string]any); view["phase"] != "waiting" {
		t.Fatal("其他桌状态异常")
	}
	// 等发牌动画由服务器结束，再等实际 10 秒叫地主超时。
	startLimit := time.Now().Add(5 * time.Second)
	for first["deadline_ms"].(int64) == 0 {
		if time.Now().After(startLimit) {
			t.Fatal("发牌后服务器没有开放叫牌")
		}
		time.Sleep(25 * time.Millisecond)
		first = landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(1), "new-login").(map[string]any)
	}
	wait := time.Until(time.UnixMilli(first["deadline_ms"].(int64)).Add(500 * time.Millisecond))
	if wait > 0 {
		<-time.After(wait)
	}
	after := landlordTestValue(t, routes, "landlord", serviceName, landlordattack.TableSnapshotCommand, uint64(1), "new-login").(map[string]any)
	if after["turn"].(uint64) <= initialTurn {
		t.Fatal("独立 Pulse 未推进真实叫地主超时")
	}
	for _, value := range after["players"].([]any) {
		p := value.(map[string]any)
		if p["seat"] == initialSeat && p["call_choice"] != int64(-1) {
			t.Fatal("超时未按不叫处理")
		}
	}
}
