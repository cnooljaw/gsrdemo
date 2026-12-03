package main

import (
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

const (
	// 编号只在各自的私有 Handler 生效。更新由 MainService 向本地 owner 发送。
	moleLeaseRenewCommand  runtime.CommandID = 1
	moleLeaseUpdateCommand runtime.CommandID = 20
)

var errMoleLeaseExpired = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.lease_expired", "mole instance is not serving")

// moleLease 的截止时间由所在 Service 独占。纯规则和未组装 MainService 的测试没有租约 owner。
type moleLease struct {
	owner    runtime.ServiceID
	deadline time.Time
}

func (lease moleLease) valid(now time.Time) bool {
	return lease.owner == 0 || gamenode.BeforeDeadline(now, lease.deadline)
}

func (lease *moleLease) extend(source runtime.ServiceID, now, deadline time.Time) error {
	if source == 0 || source != lease.owner {
		return errInvalidMoleInput
	}
	if !lease.valid(now) || !gamenode.BeforeDeadline(now, deadline) {
		return errMoleLeaseExpired
	}
	if deadline.After(lease.deadline) {
		lease.deadline = deadline
	}
	return nil
}

func (lease *moleLease) handleUpdate(self gsr.CommandContext, args []any) error {
	if len(args) != 1 {
		return errInvalidMoleInput
	}
	deadline, ok := args[0].(time.Time)
	if !ok {
		return errInvalidMoleInput
	}
	return lease.extend(self.Source(), time.Now(), deadline)
}
