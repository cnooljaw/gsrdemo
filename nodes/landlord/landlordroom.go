package main

import (
	"errors"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/table"
)

type landlordRoomMode uint8

const (
	roomStandby landlordRoomMode = iota
	roomServing
	roomDraining
)

type tableDrainStage uint8

const (
	tableWaiting tableDrainStage = iota
	tablePlaying
	tableSettling
	tableCleaning
	tableDrainStageCount
)

type liveLandlordTable struct {
	address runtime.ServiceID
	stage   tableDrainStage
}

func (service *landlordService) admitsNewTables() bool {
	return service.roomID == "" || service.roomMode == roomServing
}

func (service *landlordService) refreshRoomRoute(self gsr.ServiceContext) error {
	if service.roomID == "" || service.roomMode == roomDraining {
		return nil
	}
	value, err := remote(self, "online", onlinerpc.ServiceName, onlinerpc.GetRoomNodeCommand, landlordName, service.roomID)
	if err != nil {
		return err
	}
	var target string
	if value != nil {
		fields, _ := value.(map[string]any)
		target, _ = fields["game_node"].(string)
		if target == "" {
			return errLandlordInput
		}
	}
	service.observeRoomNode(target)
	return nil
}

func (service *landlordService) observeRoomNode(target string) {
	if service.roomMode == roomDraining {
		return
	}
	if target == string(service.node) {
		service.roomMode = roomServing
	} else if service.roomMode == roomServing {
		service.roomMode = roomDraining
	}
}

func (service *landlordService) handleRefreshRoomRoute(self gsr.CommandContext) (bool, error) {
	if self.Source() == 0 || self.Source() != service.leaseOwner {
		return false, runtime.ErrUnknownCommand
	}
	if err := service.refreshRoomRoute(self); err != nil {
		return false, err
	}
	// 目录路由可能先于 Online 占用移除，仍在释放占用的牌桌必须留在排空范围内。
	for id, table := range service.liveTables {
		if _, exists := service.tables.Address(id); exists && service.roomMode != roomDraining {
			continue
		}
		err := self.Send(table.address, tableTickCommand)
		if errors.Is(err, runtime.ErrServiceClosed) || errors.Is(err, runtime.ErrServiceNotFound) {
			service.tables.Discard(id)
			delete(service.liveTables, id)
		}
	}
	return service.roomMode == roomDraining && len(service.liveTables) == 0, nil
}

func (service *landlordService) handleCheckRoomTarget(self gsr.CommandContext, roomID string) (string, error) {
	if service.roomID == "" || service.roomID != roomID {
		return "", errLandlordRoomUnavailable
	}
	if err := service.refreshRoomRoute(self); err != nil {
		return "", err
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return "", errLandlordLeaseExpired
	}
	if service.roomMode == roomDraining {
		return "", errLandlordRoomUnavailable
	}
	return service.instance, nil
}

func (service *landlordService) handleGetRoomStatus(_ gsr.CommandContext, roomID string) (map[string]any, error) {
	if service.roomID == "" || service.roomID != roomID {
		return nil, errLandlordRoomUnavailable
	}
	modes := [...]string{roomStandby: "standby", roomServing: "serving", roomDraining: "draining"}
	var counts [tableDrainStageCount]uint64
	for _, table := range service.liveTables {
		counts[table.stage]++
	}
	return map[string]any{
		"game": landlordName, "room_id": service.roomID, "game_node": string(service.node),
		"instance_id": service.instance, "mode": modes[service.roomMode], "lease_deadline_ms": service.leaseDeadline.UnixMilli(),
		"waiting_tables": counts[tableWaiting], "playing_tables": counts[tablePlaying],
		"settling_tables": counts[tableSettling], "cleaning_tables": counts[tableCleaning],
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
	if err := service.refreshRoomRoute(self); err != nil {
		return err
	}
	if !landlordLeaseValid(service.leaseDeadline, time.Now()) {
		return errLandlordLeaseExpired
	}
	if !service.admitsNewTables() {
		return errLandlordRoomUnavailable
	}
	return nil
}
