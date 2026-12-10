package main

import (
	"context"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/rpc/settlementread"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

var errSeatExpired = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.seat_expired", "离线座位已回收，请重新入桌")

type tablePlayer struct {
	gametable.Member
	access              cluster.NodeID
	agent               cluster.ServiceName
	ready               bool
	claimID             string
	releasePending      bool // 座位已开始回收，保留原占用身份直到 Online 确认。
	offlineAtSettlement bool
}

func (player tablePlayer) userID() uint64  { return player.UserID }
func (player tablePlayer) connected() bool { return player.access != "" }

func (service *attackService) currentSeat(uid uint64, login string) (int, error) {
	if uid != 0 && login != "" {
		if seat, found := gametable.FindSeat(service.players[:], uid, tablePlayer.userID); found {
			player := service.players[seat]
			if player.LoginID == login && player.connected() {
				return seat, nil
			}
		}
	}
	return -1, errStaleLogin
}

func (service *attackService) handleJoinGame(self gsr.CommandContext, uid uint64, login, access, agent, membership, claimID string, resumeOnly bool) (map[string]any, error) {
	if uid == 0 || !validIdentity(login) || !validIdentity(access) || !validIdentity(agent) || !validIdentity(membership) || !validIdentity(claimID) {
		return nil, errStaleLogin
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.LookupCommand, uid)
	cancel()
	if err != nil {
		return nil, err
	}
	location, ok := value.(map[string]any)
	if !ok || location["login_id"] != login || location["access_node"] != access || location["agent_name"] != agent {
		return nil, errStaleLogin
	}
	value, err = service.callRoomService(self, checkRouteCommand, uid, login, string(service.tableID), membership)
	if err != nil {
		return nil, err
	}
	if value != true {
		return nil, errStaleLogin
	}

	seat, rejoin := gametable.FindSeat(service.players[:], uid, tablePlayer.userID)
	if rejoin && service.players[seat].claimID != claimID {
		return nil, errGameClaimMismatch
	}
	if err := checkGameClaim(self, uid, login, claimID, service.node, service.instance, service.roomID); err != nil {
		return nil, err
	}
	if !leaseValid(service.leaseDeadline, time.Now()) {
		return nil, errNodeLeaseExpired
	}
	member := gametable.Member{UserID: uid, LoginID: login, Membership: membership}
	if service.draining && !service.started && rejoin {
		released, err := service.releaseSeat(self, seat, member)
		if err != nil {
			return nil, err
		}
		if !released {
			return nil, errStaleLogin
		}
		if !resumeOnly {
			return nil, errRoomUnavailable
		}
		return nil, errOriginalTableGone
	}
	if !rejoin && (resumeOnly || service.draining) {
		released, err := service.releaseRoute(self, member)
		if err != nil {
			return nil, err
		}
		if !released {
			return nil, errStaleLogin
		}
		if err := releaseGameClaim(self, uid, service.node, claimID); err != nil {
			return nil, err
		}
		if !resumeOnly {
			return nil, errRoomUnavailable
		}
		return nil, errOriginalTableGone
	}
	if !rejoin {
		if service.started {
			return nil, errTableBusy
		}
		// 上次释放回执可能丢失，入座前再核对等待区的离线座位。
		if err := service.reclaimSeats(self, time.Now()); err != nil {
			return nil, err
		}
		var found bool
		seat, found = gametable.FindSeat(service.players[:], 0, tablePlayer.userID)
		if !found {
			return nil, errTableBusy
		}
	}
	player := &service.players[seat]
	if rejoin && (player.releasePending || service.seatExpired(*player, time.Now())) {
		released, err := service.releaseSeat(self, seat, member)
		if err != nil {
			return nil, err
		}
		if !released {
			return nil, errStaleLogin
		}
		if resumeOnly {
			return nil, errOriginalTableGone
		}
		return nil, errSeatExpired
	}
	if !leaseValid(service.leaseDeadline, time.Now()) {
		return nil, errNodeLeaseExpired
	}
	resume := rejoin && (!player.connected() || player.LoginID != login)
	player.Member, player.access, player.agent = member, cluster.NodeID(access), cluster.ServiceName(agent)
	player.claimID = claimID
	if !rejoin {
		service.pushSeat(self, seat, uid, true, false, uid)
	} else if resume && service.started && service.game.end == nil {
		service.game.resumeManualControl(seat, time.Now())
		service.sendEvents(self)
	}
	return service.snapshot(seat), nil
}

func (service *attackService) handleReady(self gsr.CommandContext, uid uint64, login string) (bool, error) {
	seat, err := service.currentSeat(uid, login)
	if err != nil {
		return false, err
	}
	if service.started {
		return false, errTableBusy
	}
	if service.draining {
		return false, errRoomUnavailable
	}
	if service.players[seat].ready {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	value, err := self.Cluster().Call(ctx, "settlement", settlementread.ServiceName, settlementread.GetBalanceCommand, uid)
	cancel()
	if err != nil {
		return false, err
	}
	wallet, _ := value.(map[string]any)
	amount, valid := wallet["amount"].(int64)
	if !valid || wallet["user_id"] != uid {
		return false, errInvalidReply
	}
	if amount < minimumBalance {
		return false, errFunds
	}
	if !leaseValid(service.leaseDeadline, time.Now()) {
		return false, errNodeLeaseExpired
	}
	for i, player := range service.players {
		if i != seat && !player.ready {
			service.players[seat].ready = true
			service.pushSeat(self, seat, uid, true, true, 0)
			return true, nil
		}
	}

	wall, err := shuffledWall()
	if err != nil {
		return false, err
	}
	game, err := dealRound(wall, 0, 0x31)
	if err != nil {
		return false, err
	}
	if _, err := service.callRoomService(self, sealCommand, string(service.tableID)); err != nil {
		return false, err
	}
	if !leaseValid(service.leaseDeadline, time.Now()) {
		return false, errNodeLeaseExpired
	}
	service.players[seat].ready = true
	service.pushSeat(self, seat, uid, true, true, 0)
	game.revision = service.game.revision
	service.game, service.started = game, true
	service.game.startPlay(time.Now())
	service.sendEvents(self)
	return true, nil
}

func (service *attackService) handleSnapshot(_ gsr.CommandContext, uid uint64, login string) (map[string]any, error) {
	seat, err := service.currentSeat(uid, login)
	if err != nil {
		return nil, err
	}
	return service.snapshot(seat), nil
}

func (service *attackService) handleLeave(self gsr.CommandContext, uid uint64, login string) (bool, error) {
	if uid == 0 || login == "" {
		return false, errStaleLogin
	}
	seat, found := gametable.FindSeat(service.players[:], uid, tablePlayer.userID)
	if !found {
		return true, nil
	}
	player := &service.players[seat]
	if player.LoginID != login {
		return false, errStaleLogin
	}
	if !player.connected() && !player.releasePending {
		return true, nil
	}
	player.access, player.agent = "", ""
	if !service.started {
		player.ready = false
	}
	if !service.started || !service.settledAt.IsZero() {
		_, err := service.releaseSeat(self, seat, player.Member)
		return err == nil, err
	}
	if service.game.end == nil {
		service.game.setTrustee(seat, true, time.Now())
		service.sendEvents(self)
	}
	return true, nil
}

func (service *attackService) seatExpired(player tablePlayer, now time.Time) bool {
	return (!player.connected() || (service.draining && player.offlineAtSettlement)) &&
		!service.settledAt.IsZero() && !now.Before(service.settledAt.Add(rejoinGrace))
}

// releaseSeat 以成员身份核对目录，避免旧登录释放新登录预留的座位。
func (service *attackService) releaseSeat(self gsr.ServiceContext, seat int, member gametable.Member) (bool, error) {
	released, err := service.releaseRoute(self, member)
	if err != nil || !released {
		return false, err
	}
	player := &service.players[seat]
	if player.claimID != "" {
		player.releasePending = true
		if err := releaseGameClaim(self, member.UserID, service.node, player.claimID); err != nil {
			return false, err
		}
	}
	notifyBeforeRelease := service.draining && player.connected()
	if notifyBeforeRelease {
		service.pushSeat(self, seat, member.UserID, false, false, 0)
	}
	*player = tablePlayer{}
	if !service.started && !notifyBeforeRelease {
		service.pushSeat(self, seat, member.UserID, false, false, 0)
	}
	return true, nil
}

func (service *attackService) releaseRoute(self gsr.ServiceContext, member gametable.Member) (bool, error) {
	value, err := service.callRoomService(self, releaseCommand, member.UserID, member.LoginID, string(service.tableID), member.Membership)
	if err != nil {
		return false, err
	}
	released, ok := value.(bool)
	if !ok {
		return false, errInvalidReply
	}
	return released, nil
}

func (service *attackService) reclaimSeats(self gsr.ServiceContext, now time.Time) error {
	for seat, player := range service.players {
		if player.UserID != 0 && service.canReclaimSeat(player, now) {
			if _, err := service.releaseSeat(self, seat, player.Member); err != nil {
				return err
			}
		}
	}
	return nil
}

func (service *attackService) canReclaimSeat(player tablePlayer, now time.Time) bool {
	if player.releasePending {
		return true
	}
	if !service.started {
		return service.draining || !player.connected()
	}
	if service.draining && !service.settledAt.IsZero() && !player.offlineAtSettlement {
		return true
	}
	return service.seatExpired(player, now)
}

func (service *attackService) reconcileSeats(self gsr.ServiceContext) error {
	var members [seatCount]gametable.Member
	for seat, player := range service.players {
		members[seat] = player.Member
	}
	stage := service.statusStage(members == ([seatCount]gametable.Member{}))
	value, err := service.callRoomService(self, reconcileReservationsCommand, string(service.tableID), members, stage)
	if err != nil {
		return err
	}
	result, ok := value.(reservationReconciliation)
	if !ok {
		return errInvalidReply
	}
	if !leaseValid(result.deadline, time.Now()) {
		return errNodeLeaseExpired
	}
	if result.deadline.After(service.leaseDeadline) {
		service.leaseDeadline = result.deadline
	}
	service.draining = result.draining
	if !result.occupied && stage == gametable.Cleared {
		self.Exit()
	}
	return nil
}

func (service *attackService) callRoomService(self gsr.ServiceContext, command runtime.CommandID, args ...any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return self.CallName(ctx, roomServiceName, command, args...)
}

func (service *attackService) pushSeat(self gsr.ServiceContext, seat int, uid uint64, joined, ready bool, skipUID uint64) {
	service.game.revision++
	payload := map[string]any{
		"table_id": string(service.tableID), "revision": service.game.revision, "seat": int64(seat),
		"user_id": uid, "joined": joined, "ready": ready,
	}
	for _, player := range service.players {
		if player.connected() && player.UserID != skipUID {
			service.push(self, player, accessagent.DhmjSeatPushCommand, payload)
		}
	}
}

func (service *attackService) push(self gsr.ServiceContext, player tablePlayer, command runtime.CommandID, payload map[string]any) {
	if err := self.Cluster().Send(player.access, player.agent, command, player.LoginID, payload); err != nil {
		_ = self.Logger().Error("定海麻将推送未接纳", "table_id", service.tableID, "user_id", player.UserID, "command", command, "error", err.Error())
	}
}
