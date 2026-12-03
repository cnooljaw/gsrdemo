package main

import (
	"testing"
	"time"
)

// TestDhmjDrainReclaimsSeatsAfterSettlement 保护排空只提前释放等待桌，保留已开局座位与离线回看窗口。
func TestDhmjDrainReclaimsSeatsAfterSettlement(t *testing.T) {
	service := newAttackService("old-table", defaultRoomRules, settlementJournal{})
	service.draining = true
	online := tablePlayer{access: "access-01"}
	offline := tablePlayer{offlineAtSettlement: true}
	now := time.Now()
	if !service.canReclaimSeat(online, now) {
		t.Fatal("等待桌仍保留在线座位")
	}
	service.started = true
	if service.canReclaimSeat(online, now) || service.canReclaimSeat(offline, now) {
		t.Fatal("尚未确认结算时回收了座位")
	}
	service.settledAt = now
	if !service.canReclaimSeat(online, now) || service.canReclaimSeat(offline, now) {
		t.Fatal("结算确认后未区分在线座位与离线回看")
	}
	offline.access = "access-02"
	if service.canReclaimSeat(offline, now.Add(rejoinGrace-time.Nanosecond)) ||
		!service.canReclaimSeat(offline, now.Add(rejoinGrace)) {
		t.Fatal("回看玩家重登后窗口的起止时间错误")
	}
}
