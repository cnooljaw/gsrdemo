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
	node          cluster.NodeID
	rules         roomRules
	journal       settlementJournal
	pending       []roundSettlement
	next          int
	process       *gamenode.Process
	stop          context.CancelCauseFunc
	directoryID   runtime.ServiceID
	leaseDeadline time.Time
}

//rpc:service dhmjmain private
const (
	recoverSettlementCommand runtime.CommandID = 1
	renewNodeLeaseCommand    runtime.CommandID = 2
)

var _ gsr.Service = (*mainService)(nil)

func (service *mainService) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	deadline, err := service.process.Register(self, service.node, callTimeout)
	if err != nil {
		return fmt.Errorf("登记定海麻将实例：%w", err)
	}
	service.leaseDeadline = deadline
	wait, cancel := context.WithTimeout(ctx, callTimeout)
	service.pending, err = service.journal.load(wait)
	cancel()
	if err != nil {
		return fmt.Errorf("读取定海麻将待结算请求：%w", err)
	}
	directory := newDirectory(service.rules, service.journal)
	directory.leaseOwner, directory.leaseDeadline, directory.instance = self.Self(), deadline, service.process.Instance()
	id, err := self.CreateService(ctx, directory)
	if err != nil {
		return err
	}
	if err := self.Node().RegisterService(directoryName, id); err != nil {
		return err
	}
	service.directoryID = id
	if err := self.Node().OpenCluster(service.node); err != nil {
		return err
	}
	if _, err := fmt.Printf("%s 就绪：%s\n", service.node, self.Node().ClusterListenAddress()); err != nil {
		return err
	}
	if err := service.scheduleRecovery(self); err != nil {
		return err
	}
	return service.scheduleRenewal(self)
}

func (service *mainService) scheduleRecovery(self gsr.ServiceContext) error {
	if len(service.pending) == 0 {
		return nil
	}
	_, err := self.After(pulsePeriod, recoverSettlementCommand)
	return err
}

func (service *mainService) Handle(self gsr.CommandContext, cmd runtime.CommandID, _ ...any) (any, error) {
	if self.Source() != 0 {
		return nil, runtime.ErrUnknownCommand
	}
	var err error
	switch cmd {
	case recoverSettlementCommand:
		if !gamenode.BeforeDeadline(time.Now(), service.leaseDeadline) {
			err = errNodeLeaseExpired
		} else {
			err = service.recoverSettlement(self)
		}
	case renewNodeLeaseCommand:
		err = service.renewLease(self)
	default:
		return nil, runtime.ErrUnknownCommand
	}
	if err != nil {
		service.stop(err)
		self.Exit()
	}
	return nil, err
}

func (service *mainService) recoverSettlement(self gsr.ServiceContext) error {
	job := &service.pending[service.next]
	job.advance(self, service.journal, service.leaseDeadline)
	if job.cleared || job.paused {
		last := len(service.pending) - 1
		*job = service.pending[last]
		service.pending[last] = roundSettlement{}
		service.pending = service.pending[:last]
	} else {
		service.next++
	}
	if service.next >= len(service.pending) {
		service.next = 0
	}
	return service.scheduleRecovery(self)
}

func (service *mainService) renewLease(self gsr.ServiceContext) error {
	deadline, err := service.process.Renew(self, service.node, callTimeout, service.leaseDeadline)
	if errors.Is(err, gamenode.ErrExpired) {
		return errNodeLeaseExpired
	}
	if err != nil {
		_ = self.Logger().Error("定海麻将续约未确认，沿用原截止时间", "error", err.Error())
		return service.scheduleRenewal(self)
	}
	ctx, cancel := context.WithDeadline(context.Background(), service.leaseDeadline)
	defer cancel()
	if _, err := self.Call(ctx, service.directoryID, updateNodeLeaseCommand, deadline); err != nil {
		return fmt.Errorf("定海麻将目录未确认续约：%w", err)
	}
	service.leaseDeadline = deadline
	return service.scheduleRenewal(self)
}

func (service *mainService) scheduleRenewal(self gsr.ServiceContext) error {
	_, err := self.After(gamenode.RenewalDelay(service.leaseDeadline), renewNodeLeaseCommand)
	return err
}

func (*mainService) OnStop(context.Context) error { return nil }
