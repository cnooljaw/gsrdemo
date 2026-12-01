package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

//rpc:service dhmj public name=directoryName
const (
	directoryName                    = "dhmj"
	resolveCommand runtime.CommandID = 1
	discardCommand runtime.CommandID = 2
	resumeCommand  runtime.CommandID = 7
)

const (
	checkRouteCommand            runtime.CommandID = 3
	sealCommand                  runtime.CommandID = 4
	releaseCommand               runtime.CommandID = 5
	reconcileReservationsCommand runtime.CommandID = 6
)

const (
	maxTables          = 1000
	minimumBalance     = int64(3000)
	callTimeout        = 2 * time.Second
	rejoinGrace        = 30 * time.Second
	tableSweepPeriod   = time.Second
	reservationTimeout = 30 * time.Second
)

var (
	errStaleLogin        = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.stale_login", "当前登录或座位无效")
	errTableBusy         = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.busy", "牌桌已开始或暂时没有空桌")
	errFunds             = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.insufficient_silver", "银子不足，不能准备")
	errInvalidReply      = errors.New("定海麻将收到无效的内部回包")
	errOriginalTableGone = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.original_table_gone", "原麻将桌或座位已不存在")
	errGameClaimMismatch = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.game_claim_mismatch", "定海麻将的游戏占用已变更")
)

// directory 负责注册牌桌和核对本地消息来源。预留状态由 tables 管理。
type directory struct {
	tables     gametable.Directory[runtime.ServiceID]
	rules      roomRules
	journal    settlementJournal
	dispatcher *gsr.Dispatcher
}

var _ gsr.Service = (*directory)(nil)

func newDirectory(rules roomRules, journal settlementJournal) *directory {
	service := &directory{
		tables:  gametable.NewDirectory[runtime.ServiceID](seatCount),
		journal: journal,
		rules:   rules,
	}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		resolveCommand:               service.handleResolve,
		resumeCommand:                service.handleResume,
		releaseCommand:               service.handleRelease,
		checkRouteCommand:            service.handleCheck,
		sealCommand:                  service.handleSeal,
		discardCommand:               service.handleDiscard,
		reconcileReservationsCommand: service.handleReconcileReservations,
	})
	return service
}

func (service *directory) OnStart(context.Context, gsr.ServiceContext) error {
	return nil
}

func (service *directory) OnStop(context.Context) error {
	return nil
}

func (service *directory) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if self.Source() == 0 && cmd >= checkRouteCommand && cmd <= reconcileReservationsCommand {
		return nil, runtime.ErrUnknownCommand
	}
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
	return cluster.ServiceName("dhmj-table-" + string(id))
}

func (service *directory) handleResolve(self gsr.CommandContext, uid uint64, login string) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) {
		return nil, errStaleLogin
	}
	tableID := service.tables.Pick(uid)
	if tableID == "" {
		if service.tables.Len() >= maxTables {
			return nil, errTableBusy
		}
		id, err := identifier("table-")
		if err != nil {
			return nil, err
		}
		tableID = gametable.ID(id)
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		tableService, err := self.CreateService(ctx, newAttackService(tableID, service.rules, service.journal))
		cancel()
		if err != nil {
			return nil, err
		}
		service.tables.Add(tableID, tableService)
	}
	return service.reserve(tableID, uid, login)
}

// handleResume 只刷新原桌的路由身份；真实座位仍由牌桌确认。
func (service *directory) handleResume(self gsr.CommandContext, uid uint64, login, claimID string) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) || !validIdentity(claimID) {
		return nil, errStaleLogin
	}
	if err := checkGameClaim(self, uid, login, claimID); err != nil {
		return nil, err
	}
	tableID := service.tables.TableFor(uid)
	if _, exists := service.tables.Address(tableID); !exists {
		if err := releaseGameClaim(self, uid, claimID); err != nil {
			return nil, err
		}
		return nil, errOriginalTableGone
	}
	return service.reserve(tableID, uid, login)
}

func (service *directory) reserve(tableID gametable.ID, uid uint64, login string) (map[string]any, error) {
	membership, err := identifier("seat-")
	if err != nil {
		return nil, err
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	if !service.tables.Reserve(tableID, member, time.Now().Add(reservationTimeout)) {
		return nil, errTableBusy
	}
	return map[string]any{"table_id": string(tableID), "service_name": string(tableServiceName(tableID)), "membership": membership}, nil
}

func checkGameClaim(self gsr.ServiceContext, uid uint64, login, claimID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.GetGameCommand, uid, login)
	if err != nil {
		return err
	}
	claim, _ := value.(map[string]any)
	if claim["game"] != directoryName || claim["game_node"] != directoryName || claim["claim_id"] != claimID {
		return errGameClaimMismatch
	}
	return nil
}

func releaseGameClaim(self gsr.ServiceContext, uid uint64, claimID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand, uid, directoryName, directoryName, claimID)
	if err != nil {
		return err
	}
	// false 表示原占用已不存在，不影响随后取得的新占用。
	if _, ok := value.(bool); !ok {
		return errInvalidReply
	}
	return nil
}

func (service *directory) handleCheck(self gsr.CommandContext, uid uint64, login, id, membership string) (bool, error) {
	tableID := gametable.ID(id)
	if address, exists := service.tables.Address(tableID); !exists || self.Source() != address {
		return false, runtime.ErrUnknownCommand
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	return service.tables.Check(tableID, member, time.Now()), nil
}

func (service *directory) handleSeal(self gsr.CommandContext, id string) error {
	tableID := gametable.ID(id)
	if address, exists := service.tables.Address(tableID); !exists || self.Source() != address {
		return runtime.ErrUnknownCommand
	}
	service.tables.SetSealed(tableID, true)
	return nil
}

func (service *directory) handleRelease(self gsr.CommandContext, uid uint64, login, id, membership string) (bool, error) {
	tableID := gametable.ID(id)
	if current := service.tables.TableFor(uid); current == "" || current != tableID {
		return true, nil
	}
	if address, exists := service.tables.Address(tableID); !exists || self.Source() != address {
		return false, runtime.ErrUnknownCommand
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	return service.tables.Release(tableID, member), nil
}

func (service *directory) handleDiscard(_ gsr.CommandContext, id string) error {
	service.tables.Discard(gametable.ID(id))
	return nil
}

func (service *directory) handleReconcileReservations(self gsr.CommandContext, id string, members [seatCount]gametable.Member) (bool, error) {
	tableID := gametable.ID(id)
	if address, exists := service.tables.Address(tableID); exists && self.Source() != address {
		return false, runtime.ErrUnknownCommand
	}
	seen := make(map[uint64]bool, seatCount)
	for _, member := range members {
		if member.UserID == 0 {
			continue
		}
		if seen[member.UserID] || !validIdentity(member.LoginID) || !validIdentity(member.Membership) {
			return false, errStaleLogin
		}
		seen[member.UserID] = true
	}
	return service.tables.Reconcile(tableID, members[:], time.Now()), nil
}
