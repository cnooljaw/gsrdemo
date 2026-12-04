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
)

type mainService struct {
	node           cluster.NodeID
	settlementNode cluster.NodeID
	roomID         string
	checkpoint     moleCheckpoint
	onStopped      func(error)
	process        *gamenode.Process
	leaseDeadline  time.Time
	leaseTargets   []runtime.ServiceID
}

var _ gsr.Service = (*mainService)(nil)

// NewMain 组装内存游戏与持有 Redis 检查点的提交 Service，不访问 SQL。
func NewMain(node, settlementNode cluster.NodeID, roomID string, checkpoint moleCheckpoint, onStopped func(error), process *gamenode.Process) gsr.Service {
	return &mainService{node: node, settlementNode: settlementNode, roomID: roomID, checkpoint: checkpoint, onStopped: onStopped, process: process}
}

func (service *mainService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	game := newMoleService()
	game.onStopped = service.onStopped
	game.roomManaged = service.roomID != ""
	entry := newMoleEntryService(service.settlementNode)
	entry.room.ID, entry.room.Node = service.roomID, service.node
	submission := newMoleSubmissionService(service.checkpoint, service.settlementNode)
	if service.process != nil {
		deadline, err := service.process.Register(self, service.node, moleCallTimeout)
		if err != nil {
			return fmt.Errorf("登记地鼠实例: %w", err)
		}
		service.leaseDeadline = deadline
		lease := moleLease{owner: self.Self(), deadline: service.leaseDeadline}
		game.lease, submission.lease = lease, lease
		entry.instance = service.process.Instance()
	}
	for _, child := range []struct {
		name    cluster.ServiceName
		service gsr.Service
	}{
		{moleServiceName, game},
		{moleEntryName, entry},
		{moleSubmissionName, submission},
	} {
		id, err := self.CreateService(ctx, child.service)
		if err != nil {
			return err
		}
		if err := self.Node().RegisterService(child.name, id); err != nil {
			return err
		}
		switch child.name {
		case moleEntryName:
			if err := self.Node().RegisterService(gamenode.RoomServiceName, id); err != nil {
				return err
			}
		case moleServiceName, moleSubmissionName:
			service.leaseTargets = append(service.leaseTargets, id)
		}
	}
	if err := self.Node().OpenCluster(service.node); err != nil {
		return err
	}
	if _, err := fmt.Printf("%s 监听就绪：%s（结算初始化完成后接纳进入）\n", service.node, self.Node().ClusterListenAddress()); err != nil {
		return err
	}
	if service.process == nil {
		self.Exit()
		return nil
	}
	if service.roomID != "" {
		if _, err := self.After(moleRoomPollPeriod, moleObserveRoomCommand); err != nil {
			return err
		}
	}
	return service.scheduleRenewal(self)
}

func (service *mainService) Handle(self gsr.CommandContext, command runtime.CommandID, _ ...any) (any, error) {
	if self.Source() != 0 || service.process == nil {
		return nil, runtime.ErrUnknownCommand
	}
	var err error
	switch command {
	case moleLeaseRenewCommand:
		err = service.renewLease(self)
	case moleObserveRoomCommand:
		err = service.observeRoom(self)
	default:
		return nil, runtime.ErrUnknownCommand
	}
	if err != nil {
		if service.onStopped != nil {
			service.onStopped(err)
		}
		self.Exit()
	}
	return nil, err
}

func (service *mainService) renewLease(self gsr.ServiceContext) error {
	deadline, err := service.process.Renew(self, service.node, moleCallTimeout, service.leaseDeadline)
	if errors.Is(err, gamenode.ErrExpired) {
		return errMoleLeaseExpired
	}
	if err != nil {
		logMoleError(self, "地鼠续约未确认，沿用原截止时间", err)
		return service.scheduleRenewal(self)
	}
	// 等待两个 owner 确认，避免续约已写入 Redis 而某个本地 owner 已过期。
	ctx, cancel := context.WithDeadline(context.Background(), service.leaseDeadline)
	defer cancel()
	for _, id := range service.leaseTargets {
		if _, err := self.Call(ctx, id, moleLeaseUpdateCommand, deadline); err != nil {
			return fmt.Errorf("地鼠续约未交付给本地 Service: %w", err)
		}
	}
	service.leaseDeadline = deadline
	return service.scheduleRenewal(self)
}

func (service *mainService) scheduleRenewal(self gsr.ServiceContext) error {
	_, err := self.After(gamenode.RenewalDelay(service.leaseDeadline), moleLeaseRenewCommand)
	return err
}

func (service *mainService) OnStop(_ context.Context) error {
	return nil
}
