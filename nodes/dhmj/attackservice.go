package main

import (
	"context"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	gametable "github.com/cnooljaw/gsrdemo/common/table"
)

//rpc:service dhmjattack public
const (
	tableSnapshotCommand runtime.CommandID = 1
	tableDiscardCommand  runtime.CommandID = 2
	tableRespondCommand  runtime.CommandID = 3
	tableSelfWinCommand  runtime.CommandID = 4
	tableKongCommand     runtime.CommandID = 5
	tablePassSelfCommand runtime.CommandID = 6
	tableTrusteeCommand  runtime.CommandID = 7
	tableReadyCommand    runtime.CommandID = 9
	tableLeaveCommand    runtime.CommandID = 10
	tableJoinGameCommand runtime.CommandID = 12
)

const tableTickCommand runtime.CommandID = 11

var errInvalidTableAction = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.invalid_turn", "定海麻将当前轮次或动作无效")

// attackService 独占单桌状态。
type attackService struct {
	game               round
	dispatcher         *gsr.Dispatcher
	players            [seatCount]tablePlayer
	started            bool
	rules              roomRules
	journal            settlementJournal
	settlement         *roundSettlement
	scoreFailed        bool
	lastTurn           turnState
	tableID            gametable.ID
	pulse              runtime.ServiceID
	settledAt          time.Time
	nextDirectoryCheck time.Time
	leaseDeadline      time.Time
	instance           string
	node               cluster.NodeID
	roomID             string
	directoryID        runtime.ServiceID
	draining           bool
}

var _ gsr.Service = (*attackService)(nil)

func newAttackService(id gametable.ID, rules roomRules, journal settlementJournal) *attackService {
	service := &attackService{tableID: id, rules: rules, journal: journal, node: directoryName}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		tableJoinGameCommand: service.handleJoinGame,
		tableReadyCommand:    service.handleReady,
		tableLeaveCommand:    service.handleLeave,
		tableSnapshotCommand: service.handleSnapshot,
		tableDiscardCommand:  service.playerDiscard,
		tableRespondCommand:  service.playerRespond,
		tableSelfWinCommand:  service.playerSelfWin,
		tableKongCommand:     service.playerKong,
		tablePassSelfCommand: service.playerPassSelf,
		tableTrusteeCommand:  service.playerTrustee,
		tableTickCommand:     service.handleTick,
	})
	return service
}

func (service *attackService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	if service.tableID != "" {
		if err := self.Node().RegisterService(tableServiceName(service.tableID), self.Self()); err != nil {
			return err
		}
	}
	id, err := self.CreateService(ctx, &pulseService{target: self.Self(), command: tableTickCommand, period: pulsePeriod})
	service.pulse = id
	return err
}

func (*attackService) OnStop(context.Context) error { return nil }

func (service *attackService) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	if cmd == tableTickCommand {
		if source := self.Source(); source == 0 || (source != service.pulse && source != service.directoryID) {
			return nil, runtime.ErrUnknownCommand
		}
	}
	if cmd != tableTickCommand && !leaseValid(service.leaseDeadline, time.Now()) {
		return nil, errNodeLeaseExpired
	}
	return service.dispatcher.Handle(self, cmd, args...)
}

func (service *attackService) sendEvents(self gsr.ServiceContext) {
	state := service.game.currentTurn()
	if state != service.lastTurn {
		if state.phase == "finished" && service.lastTurn.phase != "finished" {
			service.game.recordRoundEnd()
		}
		service.game.recordTurn(state, time.Now())
		service.lastTurn = state
	}
	for _, event := range service.game.events {
		var playerIDs []any
		if event.kind == dealEvent {
			playerIDs = make([]any, seatCount)
			for seat, player := range service.players {
				playerIDs[seat] = player.UserID
			}
		}
		for seat, player := range service.players {
			if !player.connected() {
				continue
			}
			command, payload := event.wire(service.tableID, seat)
			if playerIDs != nil {
				payload["player_ids"] = playerIDs
			}
			service.push(self, player, command, payload)
		}
	}
	clear(service.game.events)
	service.game.events = service.game.events[:0]
}

func (service *attackService) handleTrustee(self gsr.CommandContext, seat int, enabled bool) (bool, error) {
	game := &service.game
	if enabled {
		return service.actionResult(self, game.setTrustee(seat, true, time.Now()))
	}
	if !validSeat(seat) || game.end != nil {
		return false, errInvalidTableAction
	}
	if game.trustees[seat] {
		game.resumeManualControl(seat, time.Now())
	}
	return service.actionResult(self, true)
}

func (service *attackService) handleTick(self gsr.CommandContext) error {
	now := time.Now()
	if !leaseValid(service.leaseDeadline, now) {
		// 牌桌可能尚未收到本节点已经确认的续约。先核对目录，本次 Tick 暂停推进。
		if now.Before(service.nextDirectoryCheck) {
			return errNodeLeaseExpired
		}
		service.nextDirectoryCheck = now.Add(tableSweepPeriod)
		return service.reconcileSeats(self)
	}
	if service.started {
		service.game.tick(now)
		service.sendEvents(self)
	}
	if service.game.end != nil && !service.scoreFailed && (service.settlement != nil || service.journal.client != nil) {
		if err := service.settle(self); err != nil {
			return err
		}
	}
	if service.tableID != "" && !now.Before(service.nextDirectoryCheck) {
		service.nextDirectoryCheck = now.Add(tableSweepPeriod)
		if err := service.reclaimSeats(self, time.Now()); err != nil {
			return err
		}
		return service.reconcileSeats(self)
	}
	return nil
}

func (service *attackService) settle(self gsr.ServiceContext) error {
	if !leaseValid(service.leaseDeadline, time.Now()) {
		return errNodeLeaseExpired
	}
	if service.settlement == nil {
		var users [seatCount]uint64
		for seat, player := range service.players {
			users[seat] = player.UserID
		}
		operation, err := newRoundOperation(users, service.rules, *service.game.end)
		if err != nil {
			service.scoreFailed = true
			_ = self.Logger().Error("定海麻将终局无法生成结算请求", "table_id", service.tableID, "error", err.Error())
			return err
		}
		service.settlement = &roundSettlement{operation: operation}
	}
	settlement := service.settlement
	settlement.advance(self, service.journal, service.leaseDeadline)
	if settlement.receipt == nil || !service.settledAt.IsZero() {
		return nil
	}
	service.settledAt = time.Now()
	for seat, player := range service.players {
		service.players[seat].offlineAtSettlement = !player.connected()
		silver := settlement.receipt[seat]
		if player.connected() && silver.UserID == player.UserID {
			service.push(self, player, accessagent.DhmjSettlementPushCommand, map[string]any{
				"table_id": string(service.tableID), "settlement": silver.wire(settlement.operation.ID),
			})
		}
	}
	return nil
}

func (service *attackService) statusStage(empty bool) gametable.Stage {
	if empty && (!service.started || (service.settlement != nil && service.settlement.cleared)) {
		return gametable.Cleared
	}
	if !service.started {
		return gametable.Waiting
	}
	if service.game.end == nil {
		return gametable.Playing
	}
	if service.settledAt.IsZero() {
		return gametable.Settling
	}
	return gametable.Cleaning
}

func (service *attackService) actionResult(self gsr.ServiceContext, ok bool) (bool, error) {
	if !ok {
		return false, errInvalidTableAction
	}
	service.sendEvents(self)
	return true, nil
}
