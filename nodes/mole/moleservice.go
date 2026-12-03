package main

import (
	"container/list"
	"context"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	"github.com/cnooljaw/gsrdemo/common/table"
)

// MoleService 是本节点桌、成员和内存账务的唯一 owner。
//
//rpc:service mole public name=moleServiceName
const (
	moleServiceName                                = "mole"
	moleHitCommand               runtime.CommandID = 2
	moleSnapshotCommand          runtime.CommandID = 3
	moleTickCommand              runtime.CommandID = 5
	moleInitAccountingCommand    runtime.CommandID = 6
	moleSettlementReceiptCommand runtime.CommandID = 7
	molePauseCommand             runtime.CommandID = 8
	moleBalanceCommand           runtime.CommandID = 9
	molePoolCommand              runtime.CommandID = 10
	moleOperationStatusCommand   runtime.CommandID = 11
	moleRefreshCommand           runtime.CommandID = 12
)

const (
	moleJoinTableCommand      runtime.CommandID = 1
	moleLeaveGameLocalCommand runtime.CommandID = 13
)

const (
	maxMoleUsers    = 100000
	moleCallTimeout = 500 * time.Millisecond
)

var (
	errInvalidMoleInput      = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.invalid_request", "invalid mole request")
	errMoleStaleLogin        = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.stale_login", "login is not current")
	errMoleOnlineUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.online_unavailable", "online directory is unavailable")
	errMoleConflict          = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.conflict", "request identity conflict")
	errMoleBusy              = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.busy", "mole is busy")
	errTargetUnavailable     = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.target_unavailable", "target is unavailable")
	errAccountingUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.accounting_unavailable", "accounting is unavailable")
	errInsufficientSilver    = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.insufficient_silver", "insufficient silver")
	errMoleOperationUnknown  = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.operation_unknown", "operation outcome unknown; do not resubmit as new")
	errMoleBalanceRequired   = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.balance_required", "balance is required")
	errMoleClaimMismatch     = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.game_claim_mismatch", "mole game claim is not current")
	errMoleOriginalTableGone = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.original_table_gone", "original mole seat is unavailable")
)

type moleService struct {
	tables          map[table.ID]*moleTable
	availableTables [attackSeats]map[table.ID]*moleTable // 按实际人数索引可补位桌，0 人和满桌不入索引。
	users           map[uint64]table.ID                  // 用户到实际桌的索引；与桌内成员在同一回调更新。
	accounting      moleAccounting
	spawnOrder      list.List // 固定周期下按下次刷新时间排列，入桌和刷新均追加到尾部。
	refreshQueued   bool      // 同一时刻最多一条自身续批消息。
	dispatcher      *gsr.Dispatcher
	onStopped       func(error)
	lease           moleLease
	heldClaims      map[uint64]string
	nextClaimSweep  time.Time
	roomManaged     bool
	draining        bool
}

var _ gsr.Service = (*moleService)(nil)

func newMoleService() *moleService {
	service := &moleService{tables: make(map[table.ID]*moleTable), users: make(map[uint64]table.ID), accounting: newMoleAccounting(),
		heldClaims: make(map[uint64]string)}
	for size := 1; size < attackSeats; size++ {
		service.availableTables[size] = make(map[table.ID]*moleTable)
	}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		moleJoinTableCommand:         service.handleEnter,
		moleHitCommand:               service.handleHit,
		moleSnapshotCommand:          service.handleSnapshot,
		moleLeaveGameLocalCommand:    service.handleLeaveGame,
		moleTickCommand:              service.handleTick,
		moleInitAccountingCommand:    service.handleInitAccounting,
		moleSettlementReceiptCommand: service.handleSettlementReceipt,
		molePauseCommand:             service.handlePause,
		moleBalanceCommand:           service.handleBalance,
		molePoolCommand:              service.handlePool,
		moleOperationStatusCommand:   service.handleOperationStatus,
		moleRefreshCommand:           service.handleRefresh,
		moleClaimsReleasedCommand:    service.handleClaimsReleased,
		moleRoomProgressCommand:      service.handleRoomProgress,
	})
	return service
}
func (service *moleService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	return startMolePulse(ctx, self, accountingPeriod, moleTickCommand, service.onStopped)
}
func (*moleService) OnStop(context.Context) error { return nil }
func (service *moleService) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	if command == moleLeaseUpdateCommand {
		return nil, service.lease.handleUpdate(self, args)
	}
	if !service.lease.valid(time.Now()) {
		return nil, errMoleLeaseExpired
	}
	return service.dispatcher.Handle(self, command, args...)
}

func (service *moleService) handleEnter(self gsr.CommandContext, userID uint64, loginID, accessNode, agentName string, seed map[string]any, claimID string, resumeOnly bool) (map[string]any, error) {
	if self.Source() == 0 {
		return nil, errInvalidMoleInput
	}
	view, err := service.enter(userID, loginID, accessNode, agentName, seed, claimID, resumeOnly)
	if err == nil {
		service.broadcast(self, service.tables[service.users[userID]])
	}
	return view, err
}

// enter 先检查所有可拒绝条件，再一次更新桌、成员和账户；整个过程没有消息等待或外部 I/O。
func (service *moleService) enter(userID uint64, loginID, accessNode, agentName string, seed map[string]any, claimID string, resumeOnly bool) (map[string]any, error) {
	if !validMember(userID, loginID, accessNode, agentName) || !validMoleIdentifier(claimID) {
		return nil, errInvalidMoleInput
	}
	if service.heldClaims[userID] == claimID {
		return nil, errMoleSettlementPending
	}
	currentTable := service.tables[service.users[userID]]
	if currentTable == nil && resumeOnly {
		return nil, errMoleOriginalTableGone
	}
	if currentTable != nil && currentTable.members[userID].ClaimID != claimID {
		return nil, errMoleClaimMismatch
	}
	if service.draining {
		if resumeOnly {
			return nil, errMoleSettlementPending
		}
		return nil, errMoleRoomUnavailable
	}
	if !service.accounting.ready {
		return nil, errAccountingUnavailable
	}
	if currentTable == nil && len(service.users)+len(service.heldClaims) >= maxMoleUsers {
		return nil, errMoleBusy
	}
	account := service.accounting.accounts[userID]
	var confirmed silverBalance
	var balance map[string]any
	if account == nil {
		if len(service.accounting.accounts) >= maxMoleUsers {
			return nil, errMoleBusy
		}
		if seed == nil {
			return nil, errMoleBalanceRequired
		}
		var err error
		confirmed, err = decodeBalance(seed)
		if err != nil {
			return nil, err
		}
		balance = map[string]any{"balance": confirmed.Amount, "confirmed_balance": confirmed.Amount, "available": confirmed.Amount, "version": confirmed.Version, "revision": uint64(1)}
	} else {
		var err error
		balance, err = service.accounting.balanceSnapshot(userID)
		if err != nil {
			return nil, err
		}
	}
	member := moleMember{UserID: userID, LoginID: loginID, AccessNode: accessNode, AgentName: agentName, ClaimID: claimID}
	if currentTable != nil {
		old := currentTable.members[userID]
		if old.LoginID == loginID && (old.AccessNode != accessNode || old.AgentName != agentName) {
			return nil, errMoleConflict
		}
		member.Seat = old.Seat
	} else {
		currentTable = service.availableTable()
		if currentTable == nil {
			name, err := randomInstance("mole-table-")
			if err != nil {
				return nil, err
			}
			currentTable = newMoleTable(table.ID(name), time.Now())
		}
		used := [attackSeats]bool{}
		for _, current := range currentTable.members {
			used[current.Seat] = true
		}
		for seat, occupied := range used {
			if !occupied {
				member.Seat = int64(seat)
				break
			}
		}
	}
	// 此后只提交已验证的内存状态；快照和余额来自同一次回调。
	previousSize := len(currentTable.members)
	if account == nil {
		service.accounting.updateBalance(userID, confirmed)
	}
	currentTable.members[userID] = member
	service.updateAvailableTable(currentTable, previousSize)
	if currentTable.spawnElement == nil {
		service.addTable(currentTable)
	}
	service.users[userID] = currentTable.game.tableID
	view := currentTable.view(userID)
	view["silver"] = balance
	return view, nil
}

// availableTable 优先补人数较多的桌；同人数任选，不遍历满桌或按名称排序。
func (service *moleService) availableTable() *moleTable {
	for size := attackSeats - 1; size > 0; size-- {
		for _, currentTable := range service.availableTables[size] {
			return currentTable
		}
	}
	return nil
}

// updateAvailableTable 与成员修改在同一 owner 回调执行；重进不改变人数或索引。
func (service *moleService) updateAvailableTable(currentTable *moleTable, previousSize int) {
	size := len(currentTable.members)
	if size == previousSize {
		return
	}
	if previousSize > 0 && previousSize < attackSeats {
		delete(service.availableTables[previousSize], currentTable.game.tableID)
	}
	if size > 0 && size < attackSeats {
		service.availableTables[size][currentTable.game.tableID] = currentTable
	}
}

func (service *moleService) memberTable(userID uint64, loginID string, tableID table.ID) (*moleTable, error) {
	currentTable := service.tables[service.users[userID]]
	if currentTable == nil || currentTable.game.tableID != tableID || currentTable.members[userID].LoginID != loginID {
		return nil, errMoleStaleLogin
	}
	return currentTable, nil
}
func (service *moleService) handleHit(self gsr.CommandContext, userID uint64, loginID, tableID, actionID string, sequence uint64, hole int64) (map[string]any, error) {
	currentTable, err := service.memberTable(userID, loginID, table.ID(tableID))
	if err != nil {
		return nil, err
	}
	result, err := currentTable.hit(&service.accounting, userID, loginID, actionID, sequence, hole, service.draining)
	if err != nil {
		return nil, err
	}
	if len(service.accounting.buffer) >= maxBatchOperations || service.accounting.bufferBytes >= maxBatchBytes-128 {
		if err := service.accounting.flush(self); err != nil {
			logMoleError(self, "提交队列未接纳，保留内存操作", err)
		}
	}
	if !service.draining {
		service.broadcast(self, currentTable)
	}
	return result, nil
}
func (service *moleService) handleSnapshot(_ gsr.CommandContext, userID uint64, loginID, tableID string) (map[string]any, error) {
	currentTable, err := service.memberTable(userID, loginID, table.ID(tableID))
	if err != nil {
		return nil, err
	}
	return currentTable.view(userID), nil
}
func (service *moleService) handleLeaveGame(self gsr.CommandContext, userID uint64, loginID, claimID string) (bool, error) {
	if self.Source() == 0 {
		return false, errInvalidMoleInput
	}
	currentTable, err := service.leave(userID, loginID, claimID)
	if err != nil {
		return false, err
	}
	if currentTable != nil && len(currentTable.members) > 0 {
		service.broadcast(self, currentTable)
	}
	return service.heldClaims[userID] != claimID || !service.accounting.hasPending(userID), nil
}
func (service *moleService) leave(userID uint64, loginID, claimID string) (*moleTable, error) {
	if userID == 0 || !validMoleIdentifier(loginID) || !validMoleIdentifier(claimID) {
		return nil, errInvalidMoleInput
	}
	currentTable := service.tables[service.users[userID]]
	if currentTable == nil {
		return nil, nil
	}
	member := currentTable.members[userID]
	if member.LoginID != loginID {
		return nil, errMoleStaleLogin
	}
	if member.ClaimID != claimID {
		return nil, errMoleClaimMismatch
	}
	previousSize := len(currentTable.members)
	delete(currentTable.members, userID)
	service.updateAvailableTable(currentTable, previousSize)
	delete(service.users, userID)
	if len(currentTable.members) == 0 {
		service.removeTable(currentTable)
	}
	if service.roomManaged || service.accounting.hasPending(userID) {
		service.heldClaims[userID] = claimID
	}
	service.releaseAccount(userID)
	return currentTable, nil
}
func (service *moleService) releaseAccount(userID uint64) {
	if service.users[userID] == "" && !service.accounting.hasPending(userID) {
		delete(service.accounting.accounts, userID)
	}
}
func (service *moleService) handleTick(self gsr.CommandContext) error {
	if self.Source() == 0 {
		return errInvalidMoleInput
	}
	err := service.accounting.flush(self)
	if err != nil {
		logMoleError(self, "地鼠归批未完成，保留内存操作", err)
	}
	if service.draining {
		service.removeSettledMembers(self)
	} else if !service.refreshQueued {
		service.refreshTables(self)
	}
	service.sweepClaims(self, time.Now())
	return err
}
func (service *moleService) handleInitAccounting(self gsr.CommandContext, pool molePool, sequence uint64) error {
	if self.Source() == 0 {
		return errInvalidMoleInput
	}
	service.accounting.initPool(pool, sequence)
	return nil
}
func (service *moleService) handlePause(self gsr.CommandContext) error {
	if self.Source() == 0 {
		return errInvalidMoleInput
	}
	service.accounting.ready = false
	return nil
}
func (service *moleService) handleSettlementReceipt(self gsr.CommandContext, receipt batchReceipt) error {
	if self.Source() == 0 {
		return errInvalidMoleInput
	}
	accounting := &service.accounting
	if accounting.inFlightID == "" || accounting.inFlightID != receipt.BatchID {
		return nil
	}
	before := make(map[uint64]int64, len(receipt.Balances))
	for userID := range receipt.Balances {
		before[userID], _, _ = accounting.balanceAmounts(userID)
	}
	accounting.applyReceipt(receipt)
	accounting.inFlightID = ""
	for userID := range receipt.Balances {
		currentTable := service.tables[service.users[userID]]
		view, err := accounting.balanceSnapshot(userID)
		if currentTable != nil && err == nil && view["balance"] != before[userID] {
			view["table_id"] = string(currentTable.game.tableID)
			service.push(self, currentTable.members[userID], accessagent.MoleBalanceCorrectionPushCommand, view)
		}
		service.releaseAccount(userID)
	}
	return accounting.flush(self)
}
func (service *moleService) handleBalance(_ gsr.CommandContext, userID uint64) (map[string]any, error) {
	return service.accounting.balanceSnapshot(userID)
}
func (service *moleService) handlePool(gsr.CommandContext) (map[string]any, error) {
	if !service.accounting.ready {
		return nil, errAccountingUnavailable
	}
	return service.accounting.pool.snapshot(), nil
}
func (service *moleService) handleOperationStatus(_ gsr.CommandContext, userID uint64, hitID string) (any, error) {
	return service.accounting.operationStatus(userID, hitID)
}
func (service *moleService) broadcast(self gsr.ServiceContext, currentTable *moleTable) {
	for userID, member := range currentTable.members {
		service.push(self, member, accessagent.MoleSnapshotPushCommand, currentTable.view(userID))
	}
}
func (*moleService) push(self gsr.ServiceContext, member moleMember, command runtime.CommandID, payload map[string]any) {
	if err := self.Cluster().Send(cluster.NodeID(member.AccessNode), cluster.ServiceName(member.AgentName), command, member.LoginID, payload); err != nil {
		logMoleError(self, "地鼠推送未接纳，客户端需取快照", err)
	}
}
func validMoleIdentifier(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for index := range value {
		if value[index] < 0x21 || value[index] > 0x7e {
			return false
		}
	}
	return true
}
func validMember(userID uint64, loginID, accessNode, agentName string) bool {
	return userID != 0 && validMoleIdentifier(loginID) && validMoleIdentifier(accessNode) && validMoleIdentifier(agentName)
}
func logMoleError(self gsr.ServiceContext, message string, cause error) {
	_ = self.Logger().Error(message, "error", cause.Error())
}
