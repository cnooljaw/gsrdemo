package main

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

// TestAccessDhmjRollingRoomLiveMySQL 保护麻将同房切换后按原占用恢复，以及旧局结算和回看后才排空。
func TestAccessDhmjRollingRoomLiveMySQL(t *testing.T) {
	runAccessProcessFixture(t, 5, 2, "dhmj", dhmjOutageNone, true)
}

func verifyDhmjRollingRoom(t *testing.T, ctx context.Context, gates []string, players []accessDemoPlayer, db *sql.DB,
	operationIDs *[]string, processes map[string]accessNodeProcess, redisAddress string) {
	t.Helper()
	const room, oldNode, newNode = "1001", "dhmj-old", "dhmj-new"
	online, old, settlement := processes["online"], processes[oldNode], processes["settlement"]
	switchRoom := func(node string, revision uint64) {
		t.Helper()
		if got := accessOnlineRPC(t, online.address, onlinerpc.SwitchRoomNodeCommand, "dhmj", room, node, revision); got != revision+1 {
			t.Fatalf("切房回执与修订号不符：%v", got)
		}
	}
	enter := func(index, gate int, resume bool) (*accessClient, *demopb.TableSnapshot) {
		t.Helper()
		player := players[index]
		client := dialAccess(t, gates[gate])
		var login demopb.LoginResponse
		accessLoginResponse(t, client, player.username, player.password, &login)
		if login.GetUserId() != player.id || (resume && login.GetResumeGame() != "dhmj") {
			t.Fatalf("登录未返回当前身份或原游戏：%v", &login)
		}
		request := &demopb.EnterTableRequest{Game: "dhmj", ResumeOnly: resume}
		if !resume {
			request.RoomId = room
		}
		var response demopb.EnterTableResponse
		accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, request, &response)
		view := response.GetSnapshot()
		if view.GetDhmj() == nil || view.GetRoomId() != room {
			t.Fatalf("入桌未返回实际麻将房间：%v", &response)
		}
		return client, view
	}

	switchRoom(oldNode, 0)
	var seats [4]*accessClient
	var tableID string
	for index := range seats {
		client, view := enter(index, 0, false)
		if index == 0 {
			tableID = view.GetTableId()
		}
		if view.GetTableId() != tableID || view.GetSeat() != int64(index) {
			t.Fatalf("玩家未依序进入原桌：%v", view)
		}
		seats[index] = client
		dhmjProcessAction(t, client, demopb.MsgId_C2S_READY_TABLE, &demopb.ReadyTableRequest{})
	}
	switchRoom(newNode, 1)
	if _, view := enter(4, 1, false); view.GetTableId() == tableID || view.GetPhase() != "waiting" {
		t.Fatalf("新玩家未进入新节点的等待桌：%v", view)
	}
	resumed, view := enter(0, 1, true)
	if view.GetTableId() != tableID || view.GetPhase() != "playing" || view.GetSeat() != 0 || view.GetDhmj().GetTrustees()[0] {
		t.Fatalf("切换后未重登原桌并交回操作权：%v", view)
	}
	accessExpectClosed(t, seats[0])
	seats[0] = resumed

	if err := settlement.process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitAccessProcessListenerClosed(t, settlement.address)
	if finished := finishDhmjWithSettlementOffline(t, ctx, seats); finished.GetTableId() != tableID || finished.GetRoomId() != room {
		t.Fatalf("原桌终局快照路由不符：%v", finished)
	}
	dhmjProcessAction(t, seats[0], demopb.MsgId_C2S_LEAVE_TABLE, &demopb.LeaveTableRequest{})
	key := accessRedisKey + ":" + oldNode
	var operation string
	deadline := time.Now().Add(5 * time.Second)
	for operation == "" {
		operation = string(accessProcessRedis(t, ctx, redisAddress, "HKEYS", key))
		if operation != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("旧桌未记录待结算请求")
		}
		time.Sleep(25 * time.Millisecond)
	}
	*operationIDs = append(*operationIDs, operation)
	rollout := func() map[string]any {
		t.Helper()
		return accessOnlineRPC(t, online.address, onlinerpc.GetRoomRolloutCommand, "dhmj", room).(map[string]any)
	}
	if record := rollout(); record["drained_at_ms"] != nil {
		t.Fatalf("原局结算前提前确认排空：%v", record)
	}
	startAccessProcess(t, settlement.binary, []string{"-config", settlement.config}, settlement.address)
	accessWaitCommitted(t, ctx, db, operation)
	deadline = time.Now().Add(5 * time.Second)
	for string(accessProcessRedis(t, ctx, redisAddress, "HLEN", key)) != "0" {
		if time.Now().After(deadline) {
			t.Fatal("旧桌未确认回执并清理待结算")
		}
		time.Sleep(25 * time.Millisecond)
	}
	review, view := enter(0, 0, true)
	receipt := view.GetDhmj().GetSettlement()
	if view.GetTableId() != tableID || receipt.GetStatus() != "committed" || receipt.GetOperationId() != operation ||
		receipt.GetUserId() != players[0].id {
		t.Fatalf("原局回看未返回本人结算：%v", view)
	}
	dhmjProcessAction(t, review, demopb.MsgId_C2S_LEAVE_TABLE, &demopb.LeaveTableRequest{})
	waitAccessProcessListenerClosed(t, old.address)
	if record := rollout(); record["revision"] != uint64(2) || record["drained_at_ms"] == nil ||
		string(accessProcessRedis(t, ctx, redisAddress, "HLEN", key)) != "0" {
		t.Fatalf("旧节点退出前未确认排空和清理：%v", record)
	}
	for _, player := range players[:4] {
		if claim := accessProcessRedis(t, ctx, redisAddress, "GET", accessGameClaimKey+":"+strconv.FormatUint(player.id, 10)); len(claim) != 0 {
			t.Fatalf("原桌账号占用未释放：%d", player.id)
		}
	}
}
