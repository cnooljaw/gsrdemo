package main

import (
	"context"
	"fmt"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

type mainService struct {
	node           cluster.NodeID
	settlementNode cluster.NodeID
	checkpoint     moleCheckpoint
	onStopped      func(error)
	process        *moleProcess
	leaseDeadline  time.Time
	leaseTargets   []runtime.ServiceID
}

var _ gsr.Service = (*mainService)(nil)

// NewMain 组装内存游戏与持有 Redis 检查点的提交 Service，不访问 SQL。
func NewMain(node, settlementNode cluster.NodeID, checkpoint moleCheckpoint, onStopped func(error), process *moleProcess) gsr.Service {
	return &mainService{node: node, settlementNode: settlementNode, checkpoint: checkpoint, onStopped: onStopped, process: process}
}

func (service *mainService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	game := newMoleService()
	game.onStopped = service.onStopped
	entry := newMoleEntryService(service.settlementNode)
	submission := newMoleSubmissionService(service.checkpoint, service.settlementNode)
	if service.process != nil {
		var started time.Time
		ttl, err := service.process.start(func(instance, previous string) (time.Duration, error) {
			started = time.Now()
			return callMoleLease(self, onlinerpc.StartGameNodeCommand, service.node, instance, previous)
		})
		if err != nil {
			return fmt.Errorf("登记地鼠实例: %w", err)
		}
		service.leaseDeadline = started.Add(ttl - moleLeaseMargin)
		if !beforeMoleLeaseDeadline(time.Now(), service.leaseDeadline) {
			return errMoleLeaseExpired
		}
		lease := moleLease{owner: self.Self(), deadline: service.leaseDeadline}
		game.lease, submission.lease = lease, lease
		entry.instance = service.process.instance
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
		if child.name == moleServiceName || child.name == moleSubmissionName {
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
	return service.scheduleRenewal(self)
}

func (service *mainService) Handle(self gsr.CommandContext, command runtime.CommandID, _ ...any) (any, error) {
	if command != moleLeaseRenewCommand || self.Source() != 0 || service.process == nil {
		return nil, runtime.ErrUnknownCommand
	}
	err := service.renewLease(self)
	if err != nil {
		if service.onStopped != nil {
			service.onStopped(err)
		}
		self.Exit()
	}
	return nil, err
}

func (service *mainService) renewLease(self gsr.ServiceContext) error {
	started := time.Now()
	if !beforeMoleLeaseDeadline(started, service.leaseDeadline) {
		return errMoleLeaseExpired
	}
	ttl, err := callMoleLease(self, onlinerpc.RenewGameNodeCommand, service.node, service.process.instance)
	if !beforeMoleLeaseDeadline(time.Now(), service.leaseDeadline) {
		return errMoleLeaseExpired
	}
	if err != nil {
		logMoleError(self, "地鼠续约未确认，沿用原截止时间", err)
		return service.scheduleRenewal(self)
	}
	deadline := started.Add(ttl - moleLeaseMargin)
	if !beforeMoleLeaseDeadline(time.Now(), deadline) {
		return errMoleLeaseExpired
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
	remaining := min(time.Until(service.leaseDeadline), time.Duration(service.leaseDeadline.UnixNano()-time.Now().UnixNano()))
	delay := max(time.Millisecond, min(moleLeaseRenewPeriod, remaining))
	_, err := self.After(delay, moleLeaseRenewCommand)
	return err
}

func (service *mainService) OnStop(_ context.Context) error {
	return nil
}
