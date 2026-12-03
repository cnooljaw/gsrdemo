package main

import (
	"context"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

const (
	moleObserveRoomCommand  runtime.CommandID = 2  // MainService
	moleRefreshRoomCommand  runtime.CommandID = 5  // Entry
	moleRoomProgressCommand runtime.CommandID = 15 // MoleService
	moleRoomPollPeriod                        = 250 * time.Millisecond
)

var errMoleRoomUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.room_unavailable", "mole room is not accepting new play")

type moleRoomProgress struct {
	tables, pendingHits, heldClaims uint64
	ready, settled                  bool
	leaseDeadlineMS                 int64
}

func (service *mainService) observeRoom(self gsr.CommandContext) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*moleCallTimeout)
	value, err := self.CallName(ctx, moleEntryName, moleRefreshRoomCommand)
	cancel()
	if err != nil {
		logMoleError(self, "地鼠房间分配或排空进度未确认", err)
	}
	if revision, _ := value.(uint64); revision != 0 {
		if !gamenode.BeforeDeadline(time.Now(), service.leaseDeadline) {
			return errMoleLeaseExpired
		}
		confirmed, err := gamenode.ConfirmRoomDrain(self, moleCallTimeout, moleServiceName,
			service.roomID, service.node, service.process.Instance(), revision)
		if err == nil {
			_ = self.Logger().Info("地鼠旧节点清理结束", "room_id", service.roomID, "revision", revision, "drained_at_ms", confirmed)
			if service.onStopped != nil {
				service.onStopped(nil)
			}
			self.Exit()
			return nil
		}
		logMoleError(self, "地鼠排空未确认", err)
	}
	_, err = self.After(moleRoomPollPeriod, moleObserveRoomCommand)
	return err
}

func (service *moleEntryService) handleRefreshRoom(self gsr.CommandContext) (uint64, error) {
	if self.Source() == 0 || service.room.ID == "" {
		return 0, runtime.ErrUnknownCommand
	}
	if err := service.room.Refresh(self, moleCallTimeout); err != nil {
		return 0, err
	}
	if service.room.Mode != gamenode.Draining {
		return 0, nil
	}
	progress, err := service.roomProgress(self, true)
	if err != nil {
		return 0, err
	}
	if progress.settled && progress.tables == 0 && progress.heldClaims == 0 {
		return service.room.DrainRevision, nil
	}
	return 0, nil
}

func (service *moleEntryService) handleCheckRoomTarget(self gsr.CommandContext, roomID string) (string, error) {
	if service.room.ID == "" || service.room.ID != roomID {
		return "", errMoleRoomUnavailable
	}
	if err := service.room.Refresh(self, moleCallTimeout); err != nil {
		return "", err
	}
	if service.room.Mode == gamenode.Draining {
		return "", errMoleRoomUnavailable
	}
	progress, err := service.roomProgress(self, false)
	if err != nil {
		return "", err
	}
	if !progress.ready {
		return "", errAccountingUnavailable
	}
	return service.instance, nil
}

func (service *moleEntryService) handleGetRoomStatus(self gsr.CommandContext, roomID string) (map[string]any, error) {
	if service.room.ID == "" || service.room.ID != roomID {
		return nil, errMoleRoomUnavailable
	}
	draining := service.room.Mode == gamenode.Draining
	progress, err := service.roomProgress(self, draining)
	if err != nil {
		return nil, err
	}
	var playing, settling, cleaning uint64
	if draining {
		if progress.settled {
			cleaning = progress.tables
		} else {
			settling = progress.tables
		}
	} else {
		playing = progress.tables
	}
	return map[string]any{
		"game": moleServiceName, "room_id": roomID, "game_node": string(service.room.Node),
		"instance_id": service.instance, "mode": string(service.room.Mode), "lease_deadline_ms": progress.leaseDeadlineMS,
		"waiting_tables": uint64(0), "playing_tables": playing, "settling_tables": settling, "cleaning_tables": cleaning,
		"pending_hits": progress.pendingHits, "held_claims": progress.heldClaims,
	}, nil
}

func (service *moleEntryService) roomProgress(self gsr.CommandContext, beginDrain bool) (moleRoomProgress, error) {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	defer cancel()
	value, err := self.CallName(ctx, moleServiceName, moleRoomProgressCommand, beginDrain)
	if err != nil {
		return moleRoomProgress{}, err
	}
	progress, ok := value.(moleRoomProgress)
	if !ok {
		return moleRoomProgress{}, errAccountingUnavailable
	}
	return progress, nil
}

func (service *moleService) handleRoomProgress(self gsr.CommandContext, beginDrain bool) (moleRoomProgress, error) {
	if self.Source() == 0 || !service.roomManaged {
		return moleRoomProgress{}, runtime.ErrUnknownCommand
	}
	service.draining = service.draining || beginDrain
	return moleRoomProgress{
		tables: uint64(len(service.tables)), heldClaims: uint64(len(service.heldClaims)),
		pendingHits: uint64(len(service.accounting.pending)), ready: service.accounting.ready, settled: service.batchesSettled(),
		leaseDeadlineMS: service.lease.deadline.UnixMilli(),
	}, nil
}

func (service *moleService) batchesSettled() bool {
	return service.accounting.ready && service.accounting.inFlightID == "" &&
		len(service.accounting.buffer) == 0 && len(service.accounting.pending) == 0
}

func (service *moleService) removeSettledMembers(self gsr.ServiceContext) {
	if !service.batchesSettled() {
		return
	}
	for userID, tableID := range service.users {
		if len(service.heldClaims) >= maxClaimSweep {
			return
		}
		member := service.tables[tableID].members[userID]
		if _, err := service.leave(userID, member.LoginID, member.ClaimID); err != nil {
			logMoleError(self, "地鼠排空未能移除原座位", err)
			return
		}
	}
}
