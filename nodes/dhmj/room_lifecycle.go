package main

import (
	"errors"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

type tableStage uint8

const (
	tableWaiting tableStage = iota
	tablePlaying
	tableSettling
	tableCleaning
	tableCleared
	tableStageCount
)

type liveTable struct {
	address runtime.ServiceID
	stage   tableStage
}

func (service *directory) handleRefreshRoomRoute(self gsr.CommandContext) (uint64, error) {
	if self.Source() == 0 || self.Source() != service.leaseOwner {
		return 0, runtime.ErrUnknownCommand
	}
	if err := service.room.Refresh(self, callTimeout); err != nil {
		return 0, err
	}
	for id, table := range service.liveTables {
		if _, exists := service.tables.Address(id); exists && service.room.Mode != gamenode.Draining {
			continue
		}
		err := self.Send(table.address, tableTickCommand)
		if errors.Is(err, runtime.ErrServiceClosed) || errors.Is(err, runtime.ErrServiceNotFound) {
			if table.stage != tableCleared {
				service.drainUnverified = true
				_ = self.Logger().Error("定海麻将牌桌退出前未确认已清理", "table_id", string(id))
			}
			service.tables.Discard(id)
			delete(service.liveTables, id)
		}
	}
	if service.room.Mode != gamenode.Draining || len(service.liveTables) != 0 || service.drainUnverified {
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
	if service.room.Mode == gamenode.Draining && (service.drainUnverified || service.room.DrainRevision == 0) {
		mode = "unavailable"
	}
	var counts [tableStageCount]uint64
	for _, table := range service.liveTables {
		counts[table.stage]++
	}
	return map[string]any{
		"game": directoryName, "room_id": roomID, "game_node": string(service.room.Node),
		"instance_id": service.instance, "mode": mode, "lease_deadline_ms": service.leaseDeadline.UnixMilli(),
		"waiting_tables": counts[tableWaiting], "playing_tables": counts[tablePlaying],
		"settling_tables": counts[tableSettling], "cleaning_tables": counts[tableCleaning] + counts[tableCleared],
	}, nil
}
