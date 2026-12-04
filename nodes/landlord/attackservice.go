package main

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/rpc/settlementread"
	"github.com/cnooljaw/gsrdemo/common/table"
)

// 每桌独立实例使用目录返回的名称；恢复实例不注册远程名称。
//
//rpc:service landlordattack public
const (
	tableReadyCommand    runtime.CommandID = 2
	tablePlayCommand     runtime.CommandID = 3
	tableSnapshotCommand runtime.CommandID = 4
	tableLeaveCommand    runtime.CommandID = 5
	tableBidCommand      runtime.CommandID = 6
	tableRobCommand      runtime.CommandID = 7
	tableTickCommand     runtime.CommandID = 8
	tableTrusteeCommand  runtime.CommandID = 9
	tableJoinGameCommand runtime.CommandID = 10
)

const releaseRetryDelay = time.Second
const reservationCheckInterval = time.Second

// attackService 独占一桌状态；局末直接 Call 结算，确认后推送结果并清理待请求。
type attackService struct {
	game               attackGame
	revision           uint64
	settlement         roundSettlement
	recovery           bool
	releaseRetryAt     time.Time
	reservationCheckAt time.Time
	dispatcher         *gsr.Dispatcher
	leaseDeadline      time.Time
	node               cluster.NodeID
	instance           string
	roomID             string
	draining           bool
}

var _ gsr.Service = (*attackService)(nil)

func newAttackService(tableID table.ID, journal landlordJournal, pending *landlordOperation, settlementNode cluster.NodeID) *attackService {
	service := &attackService{
		game:       newAttackGame(tableID),
		settlement: roundSettlement{journal: journal, operation: pending, node: settlementNode},
		recovery:   pending != nil,
		node:       landlordName,
	}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		tableJoinGameCommand: service.handleJoinGame,
		tableReadyCommand:    service.handleReady,
		tablePlayCommand:     service.handlePlay,
		tableBidCommand:      service.handleCallLandlord,
		tableRobCommand:      service.handleRobLandlord,
		tableSnapshotCommand: service.handleSnapshot,
		tableLeaveCommand:    service.handleLeave,
		tableTickCommand:     service.handleTick,
		tableTrusteeCommand:  service.handleTrustee,
	})
	return service
}

func (service *attackService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	if !service.recovery {
		if err := self.Node().RegisterService(tableServiceName(service.game.tableID), self.Self()); err != nil {
			return err
		}
	}
	_, err := self.CreateService(ctx, &landlordPulse{target: self.Self()})
	return err
}

func (service *attackService) OnStop(context.Context) error {
	return nil
}

func (service *attackService) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return nil, errLandlordLeaseExpired
	}
	return service.dispatcher.Handle(self, cmd, args...)
}

func (service *attackService) handleTick(self gsr.CommandContext) error {
	// 唤醒来自本地的独立 Pulse；远程 Command 的 Source 为零。
	if self.Source() == 0 {
		return runtime.ErrUnknownCommand
	}
	// 平时沿用牌桌已有的目录核对。账务恢复实例没有牌桌路由，临近截止时单独读取。
	if !service.leaseDeadline.IsZero() && time.Until(service.leaseDeadline) <= 2*reservationCheckInterval {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		value, err := self.CallName(ctx, landlordName, readNodeLeaseCommand)
		cancel()
		if err == nil {
			if deadline, ok := value.(time.Time); ok && deadline.After(service.leaseDeadline) {
				if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
					return errLandlordLeaseExpired
				}
				service.leaseDeadline = deadline
			}
		}
		if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
			return errLandlordLeaseExpired
		}
	}
	before := service.game
	var cards []int64
	now := time.Now()
	if before.Phase == "playing" && before.WaitUntil.IsZero() && before.Players[before.Seat].Trustee && !now.Before(before.nextDeadline()) {
		cards = before.defaultPlay()
	}
	changed, err := service.game.timeout(now)
	if err != nil {
		return err
	}
	if changed {
		userID := before.Players[before.Seat].UserID
		if !before.WaitUntil.IsZero() {
			service.pushTurn(self)
		} else if before.Phase == "playing" && !before.Players[before.Seat].Trustee {
			service.pushTrustee(self, userID, true)
		} else if before.Phase == "playing" {
			service.pushPlay(self, userID, cards)
		} else {
			service.pushBid(self, before, userID, false)
		}
		service.settlement.prepareOperation(service.game)
	}
	service.retrySettlement(self)
	if time.Now().Before(service.releaseRetryAt) {
		return nil
	}
	if !service.settlement.pending() && (service.game.Phase == "waiting" || service.game.Phase == "finished") {
		_, err := service.releaseDetachedPlayers(self)
		if err != nil {
			return err
		}
	}
	if service.recovery {
		if !service.settlement.pending() && !service.settlement.cleanupPending {
			self.Exit()
			return nil
		}
		return nil
	}
	if time.Now().Before(service.reservationCheckAt) {
		return nil
	}
	occupied, err := service.reconcileReservations(self)
	if err != nil {
		return err
	}
	if !occupied && service.readyToExit() {
		self.Exit()
		return nil
	}
	return nil
}

// reconcileReservations 上报值类型身份快照；目录不反向 Call 本桌，避免相互等待。
func (service *attackService) reconcileReservations(self gsr.ServiceContext) (bool, error) {
	defer func() { service.reservationCheckAt = time.Now().Add(reservationCheckInterval) }()
	var members [3]table.Member
	for seat, player := range service.game.Players {
		members[seat] = table.Member{UserID: player.UserID, LoginID: player.LoginID, Membership: player.Membership}
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	value, err := self.CallName(ctx, landlordName, reconcileReservationsCommand, string(service.game.tableID), members, service.drainStage())
	if err != nil {
		return false, err
	}
	result, ok := value.(reservationReconciliation)
	if !ok {
		return false, errLandlordInput
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return false, errLandlordLeaseExpired
	}
	if result.deadline.After(service.leaseDeadline) {
		service.leaseDeadline = result.deadline
	}
	service.draining = result.draining
	return result.occupied, nil
}

func (service *attackService) drainStage() table.Stage {
	if service.readyToExit() {
		return table.Cleared
	}
	switch service.game.Phase {
	case "waiting":
		return table.Waiting
	case "finished":
		if service.settlement.pending() {
			return table.Settling
		}
		return table.Cleaning
	default:
		return table.Playing
	}
}

func (service *attackService) readyToExit() bool {
	return service.game.empty() && !service.settlement.pending() && !service.settlement.cleanupPending
}

// releaseDetachedPlayers 在牌局不再需要手牌后回收已离开成员；尚未完成的结算仍保留全部参与者。
func (service *attackService) releaseDetachedPlayers(self gsr.ServiceContext) (bool, error) {
	reclaimed := false
	for seat, player := range service.game.Players {
		if player.UserID == 0 || (!service.draining && player.AccessNode != "") {
			continue
		}
		released, err := service.releaseRoute(self, player)
		if err != nil {
			return reclaimed, err
		}
		if released {
			if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
				return reclaimed, errLandlordLeaseExpired
			}
			// 滚服时先把离座发给仍在线的本人，再清除其推送路由。
			service.pushSeat(self, player.UserID, seat, false, false)
			service.game.remove(seat)
			reclaimed = true
		}
	}
	return reclaimed, nil
}

func (service *attackService) releaseRoute(self gsr.ServiceContext, player landlordPlayer) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	value, err := self.CallName(ctx, landlordName, releaseCommand, player.UserID, player.LoginID, string(service.game.tableID), player.Membership, service.game.Phase == "waiting")
	cancel()
	if err != nil {
		service.releaseRetryAt = time.Now().Add(releaseRetryDelay)
		return false, err
	}
	released, ok := value.(bool)
	if !ok {
		service.releaseRetryAt = time.Now().Add(releaseRetryDelay)
		return false, errLandlordInput
	}
	if released && player.ClaimID != "" {
		// 目录已撤销原座路由；只有原占用释放结果明确时才移除本桌的重试身份。
		if err := releaseLandlordClaim(self, player.UserID, service.node, player.ClaimID); err != nil {
			service.releaseRetryAt = time.Now().Add(releaseRetryDelay)
			return false, err
		}
	}
	return released, nil
}

// retrySettlement 由局末和 Pulse 调用；确认后只推送一次结果，后续只重试清理待记录。
func (service *attackService) retrySettlement(self gsr.ServiceContext) {
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return
	}
	if service.settlement.pending() {
		if err := service.settlement.submit(self); err != nil {
			_ = self.Logger().Error("斗地主待结算保留原操作", "operation_id", service.settlement.operation.ID, "error", err.Error())
			return
		}
		if service.settlement.pending() {
			return
		}
		if !service.recovery {
			service.pushSettlement(self)
		}
	}
	service.deletePendingSettlement(self)
}

func (service *attackService) deletePendingSettlement(self gsr.ServiceContext) {
	if !service.settlement.cleanupPending {
		return
	}
	if err := service.settlement.deletePending(); err != nil {
		_ = self.Logger().Error("斗地主结算已确认，待重试清理 Redis", "operation_id", service.settlement.operation.ID, "error", err.Error())
	}
}

func (service *attackService) handleJoinGame(self gsr.CommandContext, uid uint64, login, node, agent, membership, claimID string, resumeOnly bool) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) || !validIdentity(node) || !validIdentity(agent) || !validIdentity(membership) || !validIdentity(claimID) {
		return nil, errLandlordInput
	}
	value, err := remote(self, "online", onlinerpc.ServiceName, onlinerpc.LookupCommand, uid)
	if err != nil {
		return nil, err
	}
	location, ok := value.(map[string]any)
	if !ok || location["login_id"] != login || location["access_node"] != node || location["agent_name"] != agent {
		return nil, errLandlordStale
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	allowed, err := self.CallName(ctx, landlordName, checkRouteCommand, uid, login, string(service.game.tableID), membership)
	cancel()
	if err != nil {
		return nil, err
	}
	if allowed != true {
		return nil, errLandlordStale
	}
	// 目录可能已释放旧成员而本桌丢失了回执；主动 Join 不等待后台回收的退避期。
	waitingDrain := service.draining && service.game.Phase == "waiting"
	if service.game.Phase == "waiting" && !waitingDrain {
		_, err := service.releaseDetachedPlayers(self)
		if err != nil {
			// 已回收的成员已逐个通知，Join 继续返回原错误。
			return nil, err
		}
	}
	seat, exists := service.game.findSeat(uid)
	if exists && service.game.Players[seat].ClaimID != claimID {
		return nil, errLandlordClaimMismatch
	}
	if err := checkLandlordClaim(self, uid, login, claimID, service.node, service.instance, service.roomID); err != nil {
		return nil, err
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return nil, errLandlordLeaseExpired
	}
	if waitingDrain || (resumeOnly && !exists) {
		// 排空中的等待桌或只有预留的恢复请求，按本次凭据释放目录路由和原占用。
		released, err := service.releaseRoute(self, landlordPlayer{UserID: uid, LoginID: login, Membership: membership, ClaimID: claimID})
		if err != nil {
			return nil, err
		}
		if !released {
			return nil, errLandlordStale
		}
		if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
			return nil, errLandlordLeaseExpired
		}
		if exists {
			service.pushSeat(self, uid, seat, false, false)
			service.game.remove(seat)
		}
		if !resumeOnly {
			return nil, errLandlordRoomUnavailable
		}
		return nil, errLandlordOriginalTableGone
	}
	_, currentLoginErr := service.game.member(uid, login)
	if err := service.game.join(uid, login, node, agent, membership); err != nil {
		return nil, err
	}
	seat, _ = service.game.member(uid, login)
	service.game.Players[seat].ClaimID = claimID
	service.pushSeat(self, uid, seat, true, service.game.Players[seat].Ready)
	if currentLoginErr != nil {
		service.setSeatTrustee(self, seat, false)
	}
	return service.snapshotFor(uid), nil
}

func (service *attackService) handleReady(self gsr.CommandContext, uid uint64, login string) (bool, error) {
	if service.draining {
		return false, errLandlordRoomUnavailable
	}
	seat, err := service.game.readySeat(uid, login)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	balance, err := self.Cluster().Call(ctx, service.settlement.node, settlementread.ServiceName, settlementread.GetBalanceCommand, uid)
	cancel()
	if err != nil {
		return false, err
	}
	fields, ok := balance.(map[string]any)
	if !ok {
		return false, errLandlordInput
	}
	amount, ok := fields["amount"].(int64)
	if !ok || amount < 2*baseSilver {
		return false, errLandlordFunds
	}
	// 当前回调内暂存准备和发牌结果；markReady 只改值字段，deal 分配新的手牌切片。
	next := service.game
	dealt := next.markReady(seat)
	if dealt {
		if service.roomID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
			_, err := self.CallName(ctx, landlordName, checkRoundStartCommand, string(next.tableID))
			cancel()
			if err != nil {
				return false, err
			}
		}
		deck, err := shuffledDeck()
		if err != nil {
			return false, err
		}
		if err := self.SendName(landlordName, sealCommand, string(next.tableID), true); err != nil {
			return false, err
		}
		next.deal(deck, rand.IntN(3), time.Now())
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return false, errLandlordLeaseExpired
	}
	service.game = next
	service.pushReady(self, uid, seat)
	if dealt {
		service.pushDeal(self)
	}
	return true, nil
}

func (service *attackService) handleLeave(self gsr.CommandContext, uid uint64, login string) (bool, error) {
	if uid == 0 || !validIdentity(login) {
		return false, errLandlordStale
	}
	seat, found := service.game.findSeat(uid)
	if !found {
		return true, nil
	}
	player := service.game.Players[seat]
	if player.LoginID != login {
		return false, errLandlordStale
	}
	service.game.detach(seat)
	if player.Ready && service.game.Phase == "waiting" {
		service.pushSeat(self, uid, seat, true, false)
	}
	if service.game.Phase != "waiting" && service.game.Phase != "finished" {
		service.setSeatTrustee(self, seat, true)
		return true, nil
	}
	if service.settlement.pending() {
		return true, nil
	}
	released, err := service.releaseRoute(self, player)
	if err != nil {
		_ = self.Logger().Error("斗地主已接纳离开，待重试释放成员", "user_id", uid, "membership", player.Membership, "error", err.Error())
		return true, nil
	}
	if !released {
		return true, nil
	}
	service.game.remove(seat)
	// 即使本桌已空，也由 Pulse 核对其他有效预留后再退出。
	service.pushSeat(self, uid, seat, false, false)
	return true, nil
}

func (service *attackService) bid(self gsr.CommandContext, uid uint64, login string, turn uint64, yes bool) (bool, error) {
	seat, err := service.game.member(uid, login)
	if err != nil {
		return false, err
	}
	if service.game.Players[seat].Trustee {
		return false, errLandlordTurn
	}
	if !service.game.WaitUntil.IsZero() || !time.Now().Before(service.game.Deadline) {
		return false, errLandlordTurn
	}
	before := service.game
	if err := service.game.applyBid(uid, turn, yes, time.Now()); err != nil {
		return false, err
	}
	service.pushBid(self, before, uid, yes)
	return true, nil
}

func (service *attackService) handleCallLandlord(self gsr.CommandContext, uid uint64, login string, turn uint64, yes bool) (bool, error) {
	if service.game.Phase != "calling" {
		return false, errLandlordTurn
	}
	return service.bid(self, uid, login, turn, yes)
}

func (service *attackService) handleRobLandlord(self gsr.CommandContext, uid uint64, login string, turn uint64, yes bool) (bool, error) {
	if service.game.Phase != "robbing" {
		return false, errLandlordTurn
	}
	return service.bid(self, uid, login, turn, yes)
}

func (service *attackService) handlePlay(self gsr.CommandContext, uid uint64, login string, turn uint64, values []any) (bool, error) {
	seat, err := service.game.member(uid, login)
	if err != nil {
		return false, err
	}
	if service.game.Players[seat].Trustee {
		return false, errLandlordTurn
	}
	cards := make([]int64, len(values))
	if len(values) > 20 {
		return false, errLandlordCards
	}
	for i, v := range values {
		card, ok := v.(int64)
		if !ok {
			return false, errLandlordCards
		}
		cards[i] = card
	}
	now := time.Now()
	if !service.game.WaitUntil.IsZero() || !now.Before(service.game.Deadline) {
		return false, errLandlordTurn
	}
	if err := service.game.play(uid, turn, cards, now); err != nil {
		return false, err
	}
	service.pushPlay(self, uid, cards)
	service.settlement.prepareOperation(service.game)
	service.retrySettlement(self)
	return true, nil
}

// handleTrustee 由本人显式切换托管；状态和到期动作仍由牌桌串行管理。
func (service *attackService) handleTrustee(self gsr.CommandContext, uid uint64, login string, enabled bool) (bool, error) {
	seat, err := service.game.member(uid, login)
	if err != nil {
		return false, err
	}
	if service.game.Phase != "calling" && service.game.Phase != "robbing" && service.game.Phase != "playing" {
		return false, errLandlordBusy
	}
	service.setSeatTrustee(self, seat, enabled)
	return true, nil
}

func (service *attackService) setSeatTrustee(self gsr.ServiceContext, seat int, enabled bool) {
	player := service.game.Players[seat]
	if player.Trustee != enabled {
		service.game.setTrustee(seat, enabled, time.Now())
		service.pushTrustee(self, player.UserID, enabled)
	}
}

func (service *attackService) handleSnapshot(_ gsr.CommandContext, uid uint64, login string) (map[string]any, error) {
	if _, err := service.game.member(uid, login); err != nil {
		return nil, err
	}
	return service.snapshotFor(uid), nil
}

func (service *attackService) snapshotFor(uid uint64) map[string]any {
	view := service.game.view(uid)
	view["revision"] = service.revision
	view["server_ms"] = time.Now().UnixMilli()
	if settlement := service.settlement.snapshotFor(uid); settlement != nil {
		view["settlement"] = settlement
	}
	return view
}
