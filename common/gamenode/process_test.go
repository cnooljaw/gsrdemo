package gamenode

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

// TestProcessRestartKeepsUnconfirmedInstance 保护启动回执丢失后，重启仍能确认并接管同一节点。
func TestProcessRestartKeepsUnconfirmedInstance(t *testing.T) {
	directory := t.TempDir()
	process, err := Open(directory, "mole")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if process.lockFD >= 0 {
			_ = syscall.Close(process.lockFD)
		}
	})
	if duplicate, err := Open(directory, "mole"); err == nil {
		_ = syscall.Close(duplicate.lockFD)
		t.Fatal("旧进程持锁时，第二个进程不应接管")
	}
	lost := errors.New("start reply lost")
	var current string
	if _, err := process.start(func(instance, previous string) (time.Duration, error) {
		if previous != "" {
			t.Fatalf("首启不应传旧实例: %q", previous)
		}
		current = instance
		return 0, lost
	}); !errors.Is(err, lost) || current == "" {
		t.Fatalf("未保留启动结果未知: %v", err)
	}
	if err := syscall.Close(process.lockFD); err != nil {
		t.Fatal(err)
	}
	process.lockFD = -1
	restarted, err := Open(directory, "mole")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(restarted.lockFD) })
	if ttl, err := restarted.start(func(instance, previous string) (time.Duration, error) {
		if previous != current {
			t.Fatalf("已退出实例的 ID 丢失: %q", previous)
		}
		if instance == current {
			return 20 * time.Second, nil
		}
		current = instance
		return 30 * time.Second, nil
	}); err != nil || ttl != 30*time.Second || current != restarted.instance {
		t.Fatalf("确认旧进程已退出后未立即接管: ttl=%v err=%v", ttl, err)
	}
}
