package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

// 斗地主目录使用固定逻辑名称，全部命令由该 Service 统一维护。
//
//rpc:service landlord public name=landlordName
const (
	landlordName                                   = "landlord"
	resolveCommand               runtime.CommandID = 1
	releaseCommand               runtime.CommandID = 2
	checkRouteCommand            runtime.CommandID = 3
	sealCommand                  runtime.CommandID = 4
	discardCommand               runtime.CommandID = 5
	reconcileReservationsCommand runtime.CommandID = 6
)

const callTimeout = time.Second
const reservationTimeout = 30 * time.Second
const maxTables = 1000

var (
	errLandlordInput = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.invalid_request", "invalid landlord request")
	errLandlordStale = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.stale_login", "login or table membership is not current")
	errLandlordTurn  = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.invalid_turn", "turn is not current")
	errLandlordCards = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.invalid_cards", "cards cannot be played")
	errLandlordBusy  = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.busy", "table is not available")
	errLandlordFunds = runtime.NewStatusError(runtime.ErrorClassDomain, "landlord.insufficient_silver", "wallet requires at least 20 silver")
)

// landlordService 管理入座目录及牌桌注册，真实座位由各桌持有。
type landlordService struct {
	tables         gametable.Directory[runtime.ServiceID]
	journal        landlordJournal
	settlementNode cluster.NodeID
	dispatcher     *gsr.Dispatcher
}

var _ gsr.Service = (*landlordService)(nil)

func newLandlordService(journal landlordJournal, settlementNode cluster.NodeID) *landlordService {
	service := &landlordService{
		tables:         gametable.NewDirectory[runtime.ServiceID](3),
		journal:        journal,
		settlementNode: settlementNode,
	}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		resolveCommand:               service.handleResolve,
		releaseCommand:               service.handleRelease,
		checkRouteCommand:            service.handleCheck,
		sealCommand:                  service.handleSeal,
		discardCommand:               service.handleDiscard,
		reconcileReservationsCommand: service.handleReconcileReservations,
	})
	return service
}

func (service *landlordService) OnStart(context.Context, gsr.ServiceContext) error {
	return nil
}

func (service *landlordService) OnStop(context.Context) error {
	return nil
}

func (service *landlordService) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	return service.dispatcher.Handle(self, cmd, args...)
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
	membership, err := identifier("seat-")
	if err != nil {
		return nil, err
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
		tableService, err := self.CreateService(ctx, newAttackService(tableID, service.journal, nil, service.settlementNode))
		cancel()
		if err != nil {
			return nil, err
		}
		service.tables.Add(tableID, tableService)
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	if !service.tables.Reserve(tableID, member, time.Now().Add(reservationTimeout)) {
		return nil, errLandlordBusy
	}
	return map[string]any{"table_id": string(tableID), "service_name": string(tableServiceName(tableID)), "membership": membership}, nil
}

func (service *landlordService) handleCheck(_ gsr.CommandContext, uid uint64, login, id, membership string) (bool, error) {
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	return service.tables.Check(gametable.ID(id), member, time.Now()), nil
}

func (service *landlordService) handleSeal(_ gsr.CommandContext, id string, sealed bool) error {
	tableID := gametable.ID(id)
	if _, exists := service.tables.Address(tableID); !exists {
		return errLandlordStale
	}
	service.tables.SetSealed(tableID, sealed)
	return nil
}

func (service *landlordService) handleRelease(_ gsr.CommandContext, uid uint64, login, id, membership string, waiting bool) (bool, error) {
	tableID := gametable.ID(id)
	if current := service.tables.TableFor(uid); current == "" || current != tableID {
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

func (service *landlordService) handleReconcileReservations(self gsr.CommandContext, id string, members [3]gametable.Member) (bool, error) {
	if self.Source() == 0 {
		return false, runtime.ErrUnknownCommand
	}
	if !validIdentity(id) {
		return false, errLandlordInput
	}
	seen := make(map[uint64]bool, 3)
	for _, member := range members {
		if member.UserID == 0 {
			continue
		}
		if seen[member.UserID] || !validIdentity(member.LoginID) || !validIdentity(member.Membership) {
			return false, errLandlordInput
		}
		seen[member.UserID] = true
	}
	return service.tables.Reconcile(gametable.ID(id), members[:], time.Now()), nil
}

func remote(self gsr.ServiceContext, node, name string, command runtime.CommandID, args ...any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return self.Cluster().Call(ctx, cluster.NodeID(node), cluster.ServiceName(name), command, args...)
}
