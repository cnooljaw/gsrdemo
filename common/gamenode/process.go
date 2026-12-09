package gamenode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	RenewPeriod = 10 * time.Second
	leaseMargin = 5 * time.Second
)

var ErrExpired = errors.New("game node lease expired")

// Process 用同一台机器上的进程锁确认前一进程退出。实例记录单独原子替换。
type Process struct {
	lockFD   int // 进程退出时由系统释放，包含 GSR 停机收尾时间。
	state    string
	instance string
}

func Open(directory, node string) (*Process, error) {
	if err := os.MkdirAll(directory, 0750); err != nil {
		return nil, err
	}
	lock, err := syscall.Open(filepath.Join(directory, node+"-process.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(lock, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(lock)
		return nil, fmt.Errorf("%s 无法持有进程锁: %w", node, err)
	}
	var random [16]byte
	_, err = rand.Read(random[:])
	if err != nil {
		_ = syscall.Close(lock)
		return nil, err
	}
	return &Process{lockFD: lock, state: filepath.Join(directory, node+"-instance"), instance: node + "-" + hex.EncodeToString(random[:])}, nil
}

func (process *Process) start(register func(instance, previous string) (time.Duration, error)) (time.Duration, error) {
	raw, err := os.ReadFile(process.state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	instances := strings.Fields(string(raw))
	if len(instances) > 2 {
		return 0, errors.New("无效的游戏实例记录")
	}
	var previous string
	for _, instance := range instances {
		if !validInstanceID(instance) {
			return 0, errors.New("无效的游戏实例 ID")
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
	file, err := os.CreateTemp(filepath.Dir(process.state), "game-instance-*")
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

func callLease(self gsr.ServiceContext, command runtime.CommandID, node cluster.NodeID, timeout time.Duration, args ...any) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, command, append([]any{string(node)}, args...)...)
	if err != nil {
		return 0, err
	}
	remaining, ok := value.(int64)
	if !ok || remaining < 0 || remaining > time.Hour.Milliseconds() {
		return 0, errors.New("无效的游戏节点租约回执")
	}
	return time.Duration(remaining) * time.Millisecond, nil
}

// Instance 返回本次进程的身份。同名节点重启后使用新身份。
func (process *Process) Instance() string { return process.instance }

// Close 只在进程已经停止服务后使用。节点程序通常由操作系统在进程退出时释放锁。
func (process *Process) Close() error { return syscall.Close(process.lockFD) }

// Register 向 Online 登记同机进程，返回本次授权的本地截止时间。
func (process *Process) Register(self gsr.ServiceContext, node cluster.NodeID, roomID string, timeout time.Duration) (time.Time, error) {
	var started time.Time
	ttl, err := process.start(func(instance, previous string) (time.Duration, error) {
		started = time.Now()
		return callLease(self, onlinerpc.StartGameNodeCommand, node, timeout, roomID, instance, previous)
	})
	if err != nil {
		return time.Time{}, err
	}
	deadline := started.Add(ttl - leaseMargin)
	if !BeforeDeadline(time.Now(), deadline) {
		return time.Time{}, ErrExpired
	}
	return deadline, nil
}

// Renew 续约失败时沿用旧截止时间。Online 拒绝续约或本地截止已到时返回 ErrExpired。
func (process *Process) Renew(self gsr.ServiceContext, node cluster.NodeID, timeout time.Duration, previous time.Time) (time.Time, error) {
	started := time.Now()
	if !BeforeDeadline(started, previous) {
		return time.Time{}, ErrExpired
	}
	ttl, err := callLease(self, onlinerpc.RenewGameNodeCommand, node, timeout, process.instance)
	if !BeforeDeadline(time.Now(), previous) {
		return time.Time{}, ErrExpired
	}
	if err != nil {
		return previous, err
	}
	deadline := started.Add(ttl - leaseMargin)
	if !BeforeDeadline(time.Now(), deadline) {
		return time.Time{}, ErrExpired
	}
	return deadline, nil
}

// BeforeDeadline 同时检查两个时钟，避免系统休眠期间单调时钟暂停而延迟停服。
func BeforeDeadline(now, deadline time.Time) bool {
	return now.Before(deadline) && now.UnixNano() < deadline.UnixNano()
}

func RenewalDelay(deadline time.Time) time.Duration {
	remaining := min(time.Until(deadline), time.Duration(deadline.UnixNano()-time.Now().UnixNano()))
	return max(time.Millisecond, min(RenewPeriod, remaining))
}

func validInstanceID(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for index := range len(value) {
		if value[index] < 33 || value[index] > 126 {
			return false
		}
	}
	return true
}
