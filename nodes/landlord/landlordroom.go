package main

import (
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	"github.com/cnooljaw/gsrdemo/common/table"
)

func (service *landlordService) handleRefreshRoomRoute(self gsr.CommandContext) (uint64, error) {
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

func (service *landlordService) handleCheckRoomTarget(self gsr.CommandContext, roomID string) (string, error) {
	if service.room.ID == "" || service.room.ID != roomID {
		return "", errLandlordRoomUnavailable
	}
	if err := service.room.Refresh(self, callTimeout); err != nil {
		return "", err
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return "", errLandlordLeaseExpired
	}
	if service.room.Mode == gamenode.Draining {
		return "", errLandlordRoomUnavailable
	}
	return service.instance, nil
}

func (service *landlordService) handleGetRoomStatus(_ gsr.CommandContext, roomID string) (map[string]any, error) {
	if service.room.ID == "" || service.room.ID != roomID {
		return nil, errLandlordRoomUnavailable
	}
	mode := string(service.room.Mode)
	if service.room.Mode == gamenode.Draining && (service.liveTables.DrainUnverified() || service.room.DrainRevision == 0) {
		mode = "unavailable"
	}
	counts := service.liveTables.Counts()
	return map[string]any{
		"game": service.room.Game, "room_id": service.room.ID, "game_node": string(service.room.Node),
		"instance_id": service.instance, "mode": mode, "lease_deadline_ms": service.leaseDeadline.UnixMilli(),
		"waiting_tables": counts.Waiting, "playing_tables": counts.Playing,
		"settling_tables": counts.Settling, "cleaning_tables": counts.Cleaning,
	}, nil
}

// 开局只在最终准备时确认一次接客节点，已经开局的托管和出牌沿用本桌。
func (service *landlordService) handleCheckRoundStart(self gsr.CommandContext, id string) error {
	exists, err := service.checkTableSource(self, table.ID(id))
	if err != nil {
		return err
	}
	if !exists {
		return errLandlordStale
	}
	if err := service.room.Refresh(self, callTimeout); err != nil {
		return err
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return errLandlordLeaseExpired
	}
	if !service.room.AdmitsNewTables() {
		return errLandlordRoomUnavailable
	}
	return nil
}
