package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

const (
	moleLeaseRenewPeriod = 10 * time.Second
	moleLeaseMargin      = 5 * time.Second

	// 编号只在各自的私有 Handler 生效。更新由 MainService 向本地 owner 发送。
	moleLeaseRenewCommand  runtime.CommandID = 1
	moleLeaseUpdateCommand runtime.CommandID = 20
)

var errMoleLeaseExpired = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.lease_expired", "mole instance is not serving")

// moleProcess 用同一台机器上的进程锁确认前一进程退出。实例记录单独原子替换。
type moleProcess struct {
	lockFD   int // 进程退出时由系统释放，包含 GSR 停机收尾时间。
	state    string
	instance string
}

func openMoleProcess(directory string) (*moleProcess, error) {
	if err := os.MkdirAll(directory, 0750); err != nil {
		return nil, err
	}
	lock, err := syscall.Open(filepath.Join(directory, "mole-process.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(lock, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(lock)
		return nil, fmt.Errorf("地鼠无法持有进程锁: %w", err)
	}
	instance, err := randomInstance("mole-")
	if err != nil {
		_ = syscall.Close(lock)
		return nil, err
	}
	return &moleProcess{lockFD: lock, state: filepath.Join(directory, "mole-instance"), instance: instance}, nil
}

func (process *moleProcess) start(register func(instance, previous string) (time.Duration, error)) (time.Duration, error) {
	raw, err := os.ReadFile(process.state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	instances := strings.Fields(string(raw))
	if len(instances) > 2 {
		return 0, errors.New("无效的地鼠实例记录")
	}
	var previous string
	for _, instance := range instances {
		if !validMoleIdentifier(instance) {
			return 0, errors.New("无效的地鼠实例 ID")
		}
		// 同时提供相同的新旧实例 ID，只读取剩余租约。启动回执丢失时也能判定哪个 ID 已生效。
		remaining, err := register(instance, instance)
		if err != nil {
			return 0, err
		}
		if remaining > 0 {
			previous = instance
			break
		}
	}
	// 先记录候选，再请求 Online。任一时刻被终止，下一次启动都能核对可能生效的实例。
	file, err := os.CreateTemp(filepath.Dir(process.state), "mole-instance-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(file.Name())
	_, writeErr := fmt.Fprintln(file, previous, process.instance)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return 0, err
	}
	if err := os.Rename(file.Name(), process.state); err != nil {
		return 0, err
	}
	return register(process.instance, previous)
}

func callMoleLease(self gsr.ServiceContext, command runtime.CommandID, node cluster.NodeID, args ...any) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	defer cancel()
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, command, append([]any{string(node)}, args...)...)
	if err != nil {
		return 0, err
	}
	remaining, ok := value.(int64)
	if !ok || remaining < 0 || remaining > time.Hour.Milliseconds() {
		return 0, errors.New("无效的地鼠租约回执")
	}
	return time.Duration(remaining) * time.Millisecond, nil
}

// moleLease 的截止时间由所在 Service 独占。纯规则和未组装 MainService 的测试没有租约 owner。
type moleLease struct {
	owner    runtime.ServiceID
	deadline time.Time
}

func (lease moleLease) valid(now time.Time) bool {
	return lease.owner == 0 || beforeMoleLeaseDeadline(now, lease.deadline)
}

func (lease *moleLease) extend(source runtime.ServiceID, now, deadline time.Time) error {
	if source == 0 || source != lease.owner {
		return errInvalidMoleInput
	}
	if !lease.valid(now) || !beforeMoleLeaseDeadline(now, deadline) {
		return errMoleLeaseExpired
	}
	if deadline.After(lease.deadline) {
		lease.deadline = deadline
	}
	return nil
}

// 两种时钟都须在截止前。系统休眠后即使单调时钟暂停，墙钟也能触发停服。
func beforeMoleLeaseDeadline(now, deadline time.Time) bool {
	return now.Before(deadline) && now.UnixNano() < deadline.UnixNano()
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
