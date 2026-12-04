package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

//rpc:service landlord public name=landlordName
const (
	landlordName                             = "landlord"
	resolveCommand         runtime.CommandID = 1
	discardCommand         runtime.CommandID = 5
	resumeCommand          runtime.CommandID = 7
	checkRoomTargetCommand runtime.CommandID = 12
	getRoomStatusCommand   runtime.CommandID = 13
)

const (
	releaseCommand               runtime.CommandID = 2
	checkRouteCommand            runtime.CommandID = 3
	sealCommand                  runtime.CommandID = 4
	reconcileReservationsCommand runtime.CommandID = 6
	updateNodeLeaseCommand       runtime.CommandID = 8
	readNodeLeaseCommand         runtime.CommandID = 9
	refreshRoomRouteCommand      runtime.CommandID = 10
	checkRoundStartCommand       runtime.CommandID = 11
)

const callTimeout = time.Second
const reservationTimeout = 30 * time.Second
const maxTables = 1000

var (
	errLandlordInput             = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.invalid_request", "invalid landlord request")
	errLandlordStale             = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.stale_login", "login or table membership is not current")
	errLandlordTurn              = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.invalid_turn", "turn is not current")
	errLandlordCards             = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.invalid_cards", "cards cannot be played")
	errLandlordBusy              = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.busy", "table is not available")
	errLandlordFunds             = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.insufficient_silver", "wallet requires at least 20 silver")
	errLandlordOriginalTableGone = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.original_table_gone", "original landlord seat is unavailable")
	errLandlordClaimMismatch     = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.game_claim_mismatch", "landlord game claim is not current")
	errLandlordLeaseExpired      = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.lease_expired", "landlord instance is not serving")
	errLandlordRoomUnavailable   = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.room_unavailable", "this node is not admitting players for the room")
)

// landlordService 管理入座目录及牌桌注册，真实座位由各桌持有。
type landlordService struct {
	tables          gametable.Directory[runtime.ServiceID]
	journal         landlordJournal
	settlementNode  cluster.NodeID
	dispatcher      *gsr.Dispatcher
	leaseOwner      runtime.ServiceID
	leaseDeadline   time.Time
	instance        string
	room            gamenode.Room
	drainUnverified bool
	liveTables      map[gametable.ID]liveLandlordTable
}

var _ gsr.Service = (*landlordService)(nil)

func newLandlordService(journal landlordJournal, settlementNode cluster.NodeID) *landlordService {
	service := &landlordService{
		tables:         gametable.NewDirectory[runtime.ServiceID](3),
		journal:        journal,
		settlementNode: settlementNode,
		room:           gamenode.Room{Game: landlordName, Node: landlordName, Mode: gamenode.Standby},
	}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		resolveCommand:               service.handleResolve,
		resumeCommand:                service.handleResume,
		releaseCommand:               service.handleRelease,
		checkRouteCommand:            service.handleCheck,
		sealCommand:                  service.handleSeal,
		discardCommand:               service.handleDiscard,
		reconcileReservationsCommand: service.handleReconcileReservations,
		updateNodeLeaseCommand:       service.handleUpdateLease,
		readNodeLeaseCommand:         service.handleReadLease,
		refreshRoomRouteCommand:      service.handleRefreshRoomRoute,
		checkRoundStartCommand:       service.handleCheckRoundStart,
		checkRoomTargetCommand:       service.handleCheckRoomTarget,
		getRoomStatusCommand:         service.handleGetRoomStatus,
	})
	return service
}

func (service *landlordService) OnStart(_ context.Context, self gsr.ServiceContext) error {
	if service.room.ID != "" {
		service.liveTables = make(map[gametable.ID]liveLandlordTable)
	}
	return service.room.Refresh(self, callTimeout)
}

func (service *landlordService) OnStop(context.Context) error {
	return nil
}

func (service *landlordService) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if self.Source() == 0 {
		switch cmd {
		case checkRouteCommand, sealCommand, releaseCommand, reconcileReservationsCommand, updateNodeLeaseCommand, readNodeLeaseCommand, refreshRoomRouteCommand, checkRoundStartCommand:
			return nil, runtime.ErrUnknownCommand
		}
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return nil, errLandlordLeaseExpired
	}
	return service.dispatcher.Handle(self, cmd, args...)
}

func (service *landlordService) handleUpdateLease(self gsr.CommandContext, deadline time.Time) error {
	if self.Source() != service.leaseOwner || service.leaseOwner == 0 {
		return runtime.ErrUnknownCommand
	}
	if !gamenode.BeforeDeadline(time.Now(), deadline) {
		return errLandlordLeaseExpired
	}
	service.leaseDeadline = deadline
	return nil
}

func (service *landlordService) handleReadLease(_ gsr.CommandContext) (time.Time, error) {
	return service.leaseDeadline, nil
}

// 只在独立的规则及目录测试中使用零截止时间，实际节点开服前必须取得租约。
func landlordLeaseValid(deadline, now time.Time) bool {
	return deadline.IsZero() || gamenode.BeforeDeadline(now, deadline)
}

func identifier(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func validIdentity(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, c := range []byte(value) {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}

func tableServiceName(id gametable.ID) cluster.ServiceName {
	return cluster.ServiceName("landlord-" + string(id))
}

func (service *landlordService) handleResolve(self gsr.CommandContext, uid uint64, login string) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) {
		return nil, errLandlordInput
	}
	if service.room.Mode == gamenode.Standby {
		if err := service.room.Refresh(self, callTimeout); err != nil {
			return nil, err
		}
	}
	if !service.room.AdmitsNewTables() {
		return nil, errLandlordRoomUnavailable
	}
	tableID := service.tables.Pick(uid)
	if tableID == "" {
		if service.tables.Len() >= maxTables {
			return nil, errLandlordBusy
		}
		id, err := identifier("table-")
		if err != nil {
			return nil, err
		}
		tableID = gametable.ID(id)
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		attack := newAttackService(tableID, service.journal, nil, service.settlementNode)
		attack.leaseDeadline, attack.instance = service.leaseDeadline, service.instance
		attack.node, attack.roomID = service.room.Node, service.room.ID
		tableService, err := self.CreateService(ctx, attack)
		cancel()
		if err != nil {
			return nil, err
		}
		service.tables.Add(tableID, tableService)
		if service.room.ID != "" {
			service.liveTables[tableID] = liveLandlordTable{address: tableService, stage: tableWaiting}
		}
	}
	return service.reserve(tableID, uid, login)
}

// handleResume 只刷新原桌的路由身份；真实座位仍由牌桌确认。
func (service *landlordService) handleResume(self gsr.CommandContext, uid uint64, login, claimID string) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) || !validIdentity(claimID) {
		return nil, errLandlordInput
	}
	if err := checkLandlordClaim(self, uid, login, claimID, service.room.Node, service.instance, service.room.ID); err != nil {
		return nil, err
	}
	tableID := service.tables.TableFor(uid)
	if _, exists := service.tables.Address(tableID); !exists {
		// 没有原桌可接纳该占用；确认释放成功或记录已变更后才能返回原桌消失。
		if err := releaseLandlordClaim(self, uid, service.room.Node, claimID); err != nil {
			return nil, err
		}
		return nil, errLandlordOriginalTableGone
	}
	return service.reserve(tableID, uid, login)
}

func (service *landlordService) reserve(tableID gametable.ID, uid uint64, login string) (map[string]any, error) {
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return nil, errLandlordLeaseExpired
	}
	membership, err := identifier("seat-")
	if err != nil {
		return nil, err
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	if !service.tables.Reserve(tableID, member, time.Now().Add(reservationTimeout)) {
		return nil, errLandlordBusy
	}
	return map[string]any{"table_id": string(tableID), "service_name": string(tableServiceName(tableID)), "membership": membership}, nil
}

func checkLandlordClaim(self gsr.ServiceContext, uid uint64, login, claimID string, node cluster.NodeID, instance, roomID string) error {
	value, err := remote(self, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, login)
	if err != nil {
		return err
	}
	claim, _ := value.(map[string]any)
	if claim["game"] != landlordName || claim["game_node"] != string(node) || claim["claim_id"] != claimID ||
		(instance != "" && claim["instance_id"] != instance) || (roomID != "" && claim["room_id"] != roomID) {
		return errLandlordClaimMismatch
	}
	return nil
}

func releaseLandlordClaim(self gsr.ServiceContext, uid uint64, node cluster.NodeID, claimID string) error {
	value, err := remote(self, "online", onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand, uid, landlordName, string(node), claimID)
	if err != nil {
		return err
	}
	// false 也已确认原占用不存在；不能清理更新的占用。
	if _, ok := value.(bool); !ok {
		return errLandlordInput
	}
	return nil
}

// checkTableSource 校验本地消息。目录已移除桌时，调用方仍可确认这次操作无须再处理。
func (service *landlordService) checkTableSource(self gsr.CommandContext, tableID gametable.ID) (bool, error) {
	address, exists := service.tables.Address(tableID)
	if exists && self.Source() != address {
		return false, runtime.ErrUnknownCommand
	}
	return exists, nil
}

func (service *landlordService) handleCheck(self gsr.CommandContext, uid uint64, login, id, membership string) (bool, error) {
	tableID := gametable.ID(id)
	if exists, err := service.checkTableSource(self, tableID); !exists || err != nil {
		return false, err
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	return service.tables.Check(tableID, member, time.Now()), nil
}

func (service *landlordService) handleSeal(self gsr.CommandContext, id string, sealed bool) error {
	tableID := gametable.ID(id)
	exists, err := service.checkTableSource(self, tableID)
	if err != nil {
		return err
	}
	if !exists {
		return errLandlordStale
	}
	service.tables.SetSealed(tableID, sealed)
	return nil
}

func (service *landlordService) handleRelease(self gsr.CommandContext, uid uint64, login, id, membership string, waiting bool) (bool, error) {
	tableID := gametable.ID(id)
	exists, err := service.checkTableSource(self, tableID)
	if err != nil {
		return false, err
	}
	if !exists || service.tables.TableFor(uid) != tableID {
		return true, nil
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	released := service.tables.Release(tableID, member)
	if released && waiting {
		service.tables.SetSealed(tableID, false)
	}
	return released, nil
}

func (service *landlordService) handleDiscard(_ gsr.CommandContext, id string) error {
	service.tables.Discard(gametable.ID(id))
	return nil
}

type reservationReconciliation struct {
	occupied bool
	deadline time.Time
	draining bool
}

func (service *landlordService) handleReconcileReservations(self gsr.CommandContext, id string, members [3]gametable.Member, stage tableDrainStage) (reservationReconciliation, error) {
	tableID := gametable.ID(id)
	if _, err := service.checkTableSource(self, tableID); err != nil {
		return reservationReconciliation{}, err
	}
	if !validIdentity(id) || stage >= tableDrainStageCount {
		return reservationReconciliation{}, errLandlordInput
	}
	live, tracked := service.liveTables[tableID]
	if tracked && self.Source() != live.address {
		return reservationReconciliation{}, runtime.ErrUnknownCommand
	}
	seen := make(map[uint64]bool, 3)
	for _, member := range members {
		if member.UserID == 0 {
			continue
		}
		if seen[member.UserID] || !validIdentity(member.LoginID) || !validIdentity(member.Membership) {
			return reservationReconciliation{}, errLandlordInput
		}
		seen[member.UserID] = true
	}
	occupied := service.tables.Reconcile(tableID, members[:], time.Now())
	if tracked {
		if stage == tableCleared && occupied {
			stage = tableWaiting
		}
		live.stage = stage
		service.liveTables[tableID] = live
	}
	return reservationReconciliation{
		occupied: occupied,
		deadline: service.leaseDeadline,
		draining: service.room.Mode == gamenode.Draining,
	}, nil
}

func remote(self gsr.ServiceContext, node, name string, command runtime.CommandID, args ...any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return self.Cluster().Call(ctx, cluster.NodeID(node), cluster.ServiceName(name), command, args...)
}
