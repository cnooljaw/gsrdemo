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
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

//rpc:service dhmj public name=directoryName
const (
	directoryName                    = "dhmj"
	resolveCommand runtime.CommandID = 1
	discardCommand runtime.CommandID = 2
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
	errStaleLogin   = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.stale_login", "当前登录或座位无效")
	errTableBusy    = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.busy", "牌桌已开始或暂时没有空桌")
	errFunds        = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.insufficient_silver", "银子不足，不能准备")
	errInvalidReply = errors.New("定海麻将收到无效的内部回包")
)

type tableRoute struct {
	TableID             gametable.ID
	LoginID, Membership string
}
type tableEntry struct {
	Service runtime.ServiceID
	Count   int
	Sealed  bool
	Pending map[uint64]time.Time // 保存尚未确认入座的预留期限。
}

// tableMember 是牌桌当前成员的身份快照，不携带手牌或共享引用。
type tableMember struct {
	UserID              uint64
	LoginID, Membership string
}

// directory 负责分配牌桌和预留座位。真实座位由各桌管理。
type directory struct {
	routes          map[uint64]tableRoute
	tables          map[gametable.ID]tableEntry
	availableTables gametable.AvailableTables
	rules           roomRules
	journal         settlementJournal
	dispatcher      *gsr.Dispatcher
}

var _ gsr.Service = (*directory)(nil)

func newDirectory(rules roomRules, journal settlementJournal) *directory {
	service := &directory{
		routes:          make(map[uint64]tableRoute),
		tables:          make(map[gametable.ID]tableEntry),
		availableTables: gametable.NewAvailableTables(seatCount),
		journal:         journal,
		rules:           rules,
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

// setTable 在目录回调内一起更新牌桌和派生索引，预留也计入占位数。
func (service *directory) setTable(tableID gametable.ID, table tableEntry) {
	if old, exists := service.tables[tableID]; exists {
		service.availableTables.Remove(tableID, old.Count)
	}
	service.tables[tableID] = table
	if !table.Sealed {
		service.availableTables.Add(tableID, table.Count)
	}
}

func (service *directory) deleteTable(tableID gametable.ID) {
	if table, exists := service.tables[tableID]; exists {
		service.availableTables.Remove(tableID, table.Count)
	}
	delete(service.tables, tableID)
}

func (service *directory) handleResolve(self gsr.CommandContext, uid uint64, login string) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) {
		return nil, errStaleLogin
	}
	membership, err := identifier("seat-")
	if err != nil {
		return nil, err
	}
	route, exists := service.routes[uid]
	if !exists {
		if len(service.routes) >= maxTables*seatCount {
			return nil, errTableBusy
		}
		route.TableID = service.availableTables.Pick()
		if route.TableID == "" {
			if len(service.tables) >= maxTables {
				return nil, errTableBusy
			}
			id, err := identifier("table-")
			if err != nil {
				return nil, err
			}
			tableID := gametable.ID(id)
			ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
			tableService, err := self.CreateService(ctx, newAttackService(tableID, service.rules, service.journal))
			cancel()
			if err != nil {
				return nil, err
			}
			route.TableID = tableID
			service.setTable(tableID, tableEntry{Service: tableService})
		}
	}
	table := service.tables[route.TableID]
	if !exists {
		table.Count++
	}
	route.LoginID, route.Membership = login, membership
	service.routes[uid] = route
	if table.Pending == nil {
		table.Pending = make(map[uint64]time.Time)
	}
	table.Pending[uid] = time.Now().Add(reservationTimeout)
	service.setTable(route.TableID, table)
	return map[string]any{"table_id": string(route.TableID), "service_name": string(tableServiceName(route.TableID)), "membership": membership}, nil
}

func (service *directory) handleCheck(self gsr.CommandContext, uid uint64, login, id, membership string) (bool, error) {
	tableID := gametable.ID(id)
	if self.Source() != service.tables[tableID].Service {
		return false, runtime.ErrUnknownCommand
	}
	if service.routes[uid] != (tableRoute{tableID, login, membership}) {
		return false, nil
	}
	deadline := service.tables[tableID].Pending[uid]
	return deadline.IsZero() || time.Now().Before(deadline), nil
}

func (service *directory) handleSeal(self gsr.CommandContext, id string) error {
	tableID := gametable.ID(id)
	table := service.tables[tableID]
	if self.Source() != table.Service {
		return runtime.ErrUnknownCommand
	}
	table.Sealed = true
	service.setTable(tableID, table)
	return nil
}

// handleRelease 确认旧成员可移除；同桌的新预留尚未 Join 时返回 false，保留原座位供重连。
func (service *directory) handleRelease(self gsr.CommandContext, uid uint64, login, id, membership string) (bool, error) {
	tableID := gametable.ID(id)
	route, exists := service.routes[uid]
	if !exists || route.TableID != tableID {
		return true, nil
	}
	if self.Source() != service.tables[tableID].Service {
		return false, runtime.ErrUnknownCommand
	}
	if route != (tableRoute{tableID, login, membership}) {
		return false, nil
	}
	delete(service.routes, uid)
	table := service.tables[tableID]
	table.Count--
	delete(table.Pending, uid)
	if table.Count == 0 {
		service.deleteTable(tableID)
	} else {
		service.setTable(tableID, table)
	}
	return true, nil
}

func (service *directory) handleDiscard(_ gsr.CommandContext, id string) error {
	tableID := gametable.ID(id)
	service.deleteTable(tableID)
	for uid, route := range service.routes {
		if route.TableID == tableID {
			delete(service.routes, uid)
		}
	}
	return nil
}

func (service *directory) handleReconcileReservations(self gsr.CommandContext, id string, members [seatCount]tableMember) (bool, error) {
	tableID := gametable.ID(id)
	if entry, exists := service.tables[tableID]; exists && self.Source() != entry.Service {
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
	return service.reconcileReservations(tableID, members, time.Now()), nil
}

func (service *directory) reconcileReservations(tableID gametable.ID, members [seatCount]tableMember, now time.Time) bool {
	table, exists := service.tables[tableID]
	if !exists {
		return false
	}
	for uid, deadline := range table.Pending {
		route := service.routes[uid]
		if route.TableID != tableID {
			delete(table.Pending, uid)
			continue
		}
		var current tableMember
		for _, member := range members {
			if member.UserID == uid {
				current = member
				break
			}
		}
		if current.UserID != 0 && current.LoginID == route.LoginID && current.Membership == route.Membership {
			delete(table.Pending, uid) // 实际入座已发生，Call 的回执是否收到不影响确认。
			continue
		}
		if now.Before(deadline) {
			continue
		}
		if current.UserID != 0 {
			// 未完成的新登录不能永久挡住原成员的离开，也不能清掉原手牌。
			service.routes[uid] = tableRoute{tableID, current.LoginID, current.Membership}
		} else {
			delete(service.routes, uid)
			table.Count--
		}
		delete(table.Pending, uid)
	}
	if table.Count == 0 {
		service.deleteTable(tableID)
		return false
	}
	service.setTable(tableID, table)
	return true
}
