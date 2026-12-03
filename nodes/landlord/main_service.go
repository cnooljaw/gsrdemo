package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

const (
	renewNodeLeaseCommand   runtime.CommandID = 1
	observeRoomRouteCommand runtime.CommandID = 2
	roomRoutePollPeriod                       = time.Second
)

type mainService struct {
	node           cluster.NodeID
	roomID         string
	settlementNode cluster.NodeID
	journal        landlordJournal
	process        *gamenode.Process
	stop           context.CancelCauseFunc
	leaseDeadline  time.Time
	directoryID    runtime.ServiceID
}

var _ gsr.Service = (*mainService)(nil)

func (service *mainService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	deadline, err := service.process.Register(self, service.node, callTimeout)
	if err != nil {
		return fmt.Errorf("登记斗地主实例: %w", err)
	}
	service.leaseDeadline = deadline
	wait, cancel := context.WithTimeout(ctx, callTimeout)
	pending, err := service.journal.load(wait)
	cancel()
	if err != nil {
		return err
	}
	directory := newLandlordService(service.journal, service.settlementNode)
	directory.leaseOwner, directory.leaseDeadline, directory.instance = self.Self(), deadline, service.process.Instance()
	directory.node, directory.roomID = service.node, service.roomID
	id, err := self.CreateService(ctx, directory)
	if err != nil {
		return err
	}
	if err := self.Node().RegisterService(landlordName, id); err != nil {
		return err
	}
	service.directoryID = id
	for _, result := range pending {
		job := newAttackService("", service.journal, result, service.settlementNode)
		job.leaseDeadline = deadline
		if _, err := self.CreateService(ctx, job); err != nil {
			return err
		}
	}
	if err := self.Node().OpenCluster(service.node); err != nil {
		return err
	}
	if _, err := fmt.Printf("%s 就绪：Cluster=%s（随机房，3 人一桌）\n", service.node, self.Node().ClusterListenAddress()); err != nil {
		return err
	}
	if service.roomID != "" {
		if _, err := self.After(roomRoutePollPeriod, observeRoomRouteCommand); err != nil {
			return err
		}
	}
	return service.scheduleRenewal(self)
}

func (service *mainService) Handle(self gsr.CommandContext, command runtime.CommandID, _ ...any) (any, error) {
	if self.Source() != 0 {
		return nil, runtime.ErrUnknownCommand
	}
	var err error
	switch command {
	case renewNodeLeaseCommand:
		err = service.renewLease(self)
	case observeRoomRouteCommand:
		err = service.observeRoomRoute(self)
	default:
		return nil, runtime.ErrUnknownCommand
	}
	if err != nil {
		service.stop(err)
		self.Exit()
	}
	return nil, err
}

func (service *mainService) observeRoomRoute(self gsr.CommandContext) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*callTimeout)
	value, err := self.Call(ctx, service.directoryID, refreshRoomRouteCommand)
	cancel()
	if err != nil {
		_ = self.Logger().Error("斗地主房间状态未确认", "error", err.Error())
	}
	if revision, _ := value.(uint64); revision > 0 {
		done, err := service.finishRoomDrain(self, revision)
		if err != nil {
			_ = self.Logger().Error("斗地主排空未确认", "room_id", service.roomID, "error", err.Error())
		} else if done {
			service.stop(nil)
			self.Exit()
			return nil
		}
	}
	_, err = self.After(roomRoutePollPeriod, observeRoomRouteCommand)
	return err
}

func (service *mainService) finishRoomDrain(self gsr.ServiceContext, revision uint64) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	pending, err := service.journal.client.HLen(ctx, service.journal.key).Result()
	cancel()
	if err != nil || pending != 0 {
		return false, err
	}
	if !gamenode.BeforeDeadline(time.Now(), service.leaseDeadline) {
		return false, errLandlordLeaseExpired
	}
	value, err := remote(self, "online", onlinerpc.ServiceName, onlinerpc.ConfirmRoomDrainCommand,
		landlordName, service.roomID, string(service.node), service.process.Instance(), revision)
	if err != nil {
		var status *runtime.StatusError
		if errors.As(err, &status) && (status.Code == "online.room_route_changed" || status.Code == "online.room_drain_source_changed") {
			_ = self.Logger().Info("旧节点清理结束，房间切换记录已更新", "room_id", service.roomID, "revision", revision)
			return true, nil
		}
		return false, err
	}
	confirmed, _ := value.(int64)
	if confirmed <= 0 {
		return false, errLandlordInput
	}
	_ = self.Logger().Info("斗地主房间已确认排空", "room_id", service.roomID, "revision", revision, "drained_at_ms", confirmed)
	return true, nil
}

func (service *mainService) renewLease(self gsr.ServiceContext) error {
	deadline, err := service.process.Renew(self, service.node, callTimeout, service.leaseDeadline)
	if errors.Is(err, gamenode.ErrExpired) {
		return errLandlordLeaseExpired
	}
	if err != nil {
		_ = self.Logger().Error("斗地主续约未确认，沿用原截止时间", "error", err.Error())
		return service.scheduleRenewal(self)
	}
	ctx, cancel := context.WithDeadline(context.Background(), service.leaseDeadline)
	defer cancel()
	if _, err := self.Call(ctx, service.directoryID, updateNodeLeaseCommand, deadline); err != nil {
		return fmt.Errorf("斗地主目录未确认续约: %w", err)
	}
	service.leaseDeadline = deadline
	return service.scheduleRenewal(self)
}

func (service *mainService) scheduleRenewal(self gsr.ServiceContext) error {
	_, err := self.After(gamenode.RenewalDelay(service.leaseDeadline), renewNodeLeaseCommand)
	return err
}

func (service *mainService) OnStop(context.Context) error {
	return nil
}
