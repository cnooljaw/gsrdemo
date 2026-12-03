package main

import (
	"errors"
	"testing"
	"time"

	"github.com/cnooljaw/gsr/runtime"
)

// TestExpiredLandlordLeaseStopsTableCommands 保护失联到期的牌桌拒绝手动操作和托管定时推进。
func TestExpiredLandlordLeaseStopsTableCommands(t *testing.T) {
	service := newAttackService("old-table", landlordJournal{}, nil, "settlement")
	service.leaseDeadline = time.Now().Add(-time.Second)
	for _, command := range []runtime.CommandID{tablePlayCommand, tableReadyCommand, tableTickCommand} {
		if _, err := service.Handle(nil, command); !errors.Is(err, errLandlordLeaseExpired) {
			t.Fatalf("过期牌桌仍接纳命令 %d: %v", command, err)
		}
	}
}
