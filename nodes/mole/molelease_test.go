package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

// TestMoleLeaseRejectsLateRenewal 保护本地已到停服截止时间的实例不会重新接纳业务。
func TestMoleLeaseRejectsLateRenewal(t *testing.T) {
	now := time.Now()
	lease := moleLease{owner: 7, deadline: now.Add(time.Second)}
	if err := lease.extend(8, now, now.Add(time.Hour)); !errors.Is(err, errInvalidMoleInput) {
		t.Fatalf("非 owner 续约未被拒绝: %v", err)
	}
	if err := lease.extend(7, now, now.Add(5*time.Second)); err != nil || !lease.valid(now.Add(4*time.Second)) {
		t.Fatalf("有效期内的续约未延长截止时间: %v", err)
	}
	if err := lease.extend(7, now.Add(5*time.Second), now.Add(time.Hour)); !errors.Is(err, errMoleLeaseExpired) || lease.valid(now.Add(5*time.Second)) {
		t.Fatalf("过期后延迟送达的续约恢复了操作权: %v", err)
	}
}

// TestMoleStopsAfterLosingLease 保护 MainService 续约并确认本地接线，失去租约后请求停服。
func TestMoleStopsAfterLosingLease(t *testing.T) {
	fixture := newSettlementFixture()
	settlement, _ := startMoleTestNode(t, "settlement", nil, &moleTestPeer{node: "settlement", name: "settlement", service: fixture})
	peer := &moleLeaseTestOnline{onlineFixture: newOnlineFixture()}
	online, _ := startMoleTestNode(t, "online", nil, &moleTestPeer{node: "online", name: onlinerpc.ServiceName, service: peer})
	routes := map[cluster.NodeID]string{"online": online, "settlement": settlement}
	process, err := gamenode.Open(t.TempDir(), "mole")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Close() })
	stopped := make(chan error, 1)
	checkpoint := testMoleCheckpoint(t)
	entry := NewMain("mole", "settlement", "", checkpoint, func(err error) { stopped <- err }, process)
	startMoleTestNode(t, "mole", routes, &moleLeaseTestMain{Service: entry})
	select {
	case err := <-stopped:
		if !errors.Is(err, errMoleLeaseExpired) {
			t.Fatalf("续约接线失败: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Online 拒绝续约后没有请求停服")
	}
}

type moleLeaseTestOnline struct {
	*onlineFixture
	renewed bool
}

func (service *moleLeaseTestOnline) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	switch command {
	case onlinerpc.StartGameNodeCommand:
		return int64(30000), nil
	case onlinerpc.RenewGameNodeCommand:
		if service.renewed {
			return int64(0), nil
		}
		service.renewed = true
		return int64(30000), nil
	default:
		return service.onlineFixture.Handle(self, command, args...)
	}
}

type moleLeaseTestMain struct{ gsr.Service }

func (service *moleLeaseTestMain) OnStart(ctx context.Context, self gsr.ServiceContext) error {
	if err := service.Service.OnStart(ctx, self); err != nil {
		return err
	}
	if _, err := self.After(20*time.Millisecond, moleLeaseRenewCommand); err != nil {
		return err
	}
	_, err := self.After(100*time.Millisecond, moleLeaseRenewCommand)
	return err
}
