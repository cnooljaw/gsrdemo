package main

import (
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

func (service *directory) handleRefreshRoomRoute(self gsr.CommandContext) (uint64, error) {
	if self.Source() == 0 || self.Source() != service.leaseOwner {
		return 0, runtime.ErrUnknownCommand
	}
	if err := service.room.Refresh(self, callTimeout); err != nil {
		return 0, err
	}
	draining := service.room.Mode == gamenode.Draining
	service.liveTables.Sweep(self, &service.tables, tableTickCommand, draining)
	if !draining || !service.liveTables.Drained() {
		return 0, nil
	}
	return service.room.DrainRevision, nil
}

func (service *directory) handleCheckRoomTarget(self gsr.CommandContext, roomID string) (string, error) {
	if service.room.ID == "" || service.room.ID != roomID {
		return "", errRoomUnavailable
	}
	if err := service.room.Refresh(self, callTimeout); err != nil {
		return "", err
	}
	if !leaseValid(service.leaseDeadline, time.Now()) {
		return "", errNodeLeaseExpired
	}
	if service.room.Mode == gamenode.Draining {
		return "", errRoomUnavailable
	}
	return service.instance, nil
}

func (service *directory) handleGetRoomStatus(_ gsr.CommandContext, roomID string) (map[string]any, error) {
	if service.room.ID == "" || service.room.ID != roomID {
		return nil, errRoomUnavailable
	}
	mode := string(service.room.Mode)
	if service.room.Mode == gamenode.Draining && (service.liveTables.DrainUnverified() || service.room.DrainRevision == 0) {
		mode = "unavailable"
	}
	counts := service.liveTables.Counts()
	return map[string]any{
		"game": directoryName, "room_id": roomID, "game_node": string(service.room.Node),
		"instance_id": service.instance, "mode": mode, "lease_deadline_ms": service.leaseDeadline.UnixMilli(),
		"waiting_tables": counts.Waiting, "playing_tables": counts.Playing,
		"settling_tables": counts.Settling, "cleaning_tables": counts.Cleaning,
	}, nil
}
