package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cnooljaw/gsrdemo/common/gamenode"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

// TestAccessDhmjRollingRoomLiveMySQL 保护麻将经控制台滚服、原桌恢复及结算回看后才排空。
func TestAccessDhmjRollingRoomLiveMySQL(t *testing.T) {
	runAccessProcessFixture(t, 5, 2, "dhmj", dhmjOutageNone, true)
}

func verifyDhmjRollingRoom(t *testing.T, ctx context.Context, gates []string, players []accessDemoPlayer, db *sql.DB,
	operationIDs *[]string, processes map[string]accessNodeProcess, redisAddress, roomAdminAddress string) {
	t.Helper()
	const oldNode, newNode = "dhmj-old", "dhmj-new"
	room := testRoomIDs["dhmj"]
	roomPath := "/api/rooms/dhmj/" + room
	old, settlement := processes[oldNode], processes["settlement"]
	readStatus := func() accessRoomAdminReport {
		t.Helper()
		var status accessRoomAdminReport
		if err := json.Unmarshal(accessRoomAdminRequest(t, ctx, roomAdminAddress, roomPath, nil), &status); err != nil ||
			len(status.Nodes) != 2 || status.Nodes[0].Node != oldNode || status.Nodes[1].Node != newNode {
			t.Fatalf("控制台未返回麻将房间和两个节点：%+v %v", status, err)
		}
		return status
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

	instance, _ := accessProcessRPC(t, oldNode, old.address, gamenode.RoomServiceName, gamenode.CheckRoomTargetCommand, room).(string)
	status, _ := accessProcessRPC(t, oldNode, old.address, gamenode.RoomServiceName, gamenode.GetRoomStatusCommand, room).(map[string]any)
	if instance == "" || status["instance_id"] != instance || status["room_id"] != room || status["game_node"] != oldNode || status["mode"] != "standby" {
		t.Fatalf("麻将公共运维入口未返回待命节点的房间和实例：%q %v", instance, status)
	}

	switchAccessRoomOnConsole(t, ctx, roomAdminAddress, roomPath, "", oldNode, 0)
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
	switchAccessRoomOnConsole(t, ctx, roomAdminAddress, roomPath, oldNode, newNode, 1)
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
	deadline = time.Now().Add(5 * time.Second)
	for {
		report := readStatus()
		from := report.Nodes[0].Status
		if report.Rollout["drained_at_ms"] != nil {
			t.Fatalf("原局结算前提前确认排空：%v", report.Rollout)
		}
		if from["mode"] == "draining" && from["settling_tables"] == float64(1) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("旧局待结算时控制台未显示排空进度：%v", from)
		}
		time.Sleep(100 * time.Millisecond)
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
	verifyDhmjCLIResume(t, ctx, gates[0], players[0], tableID, room, operation)
	waitAccessProcessListenerClosed(t, old.address)
	report := readStatus()
	if report.Rollout["revision"] != float64(2) || report.Rollout["drained_at_ms"] == nil || report.Nodes[0].Status != nil ||
		string(accessProcessRedis(t, ctx, redisAddress, "HLEN", key)) != "0" {
		t.Fatalf("旧节点退出前未确认排空和清理：%+v", report)
	}
	for _, player := range players[:4] {
		if claim := accessProcessRedis(t, ctx, redisAddress, "GET", accessGameClaimKey+":"+strconv.FormatUint(player.id, 10)); len(claim) != 0 {
			t.Fatalf("原桌账号占用未释放：%d", player.id)
		}
	}
}

func verifyDhmjCLIResume(t *testing.T, ctx context.Context, gate string, player accessDemoPlayer, tableID, room, operation string) {
	t.Helper()
	// CLI 传入另一个房间号，仍须按登录提示恢复旧桌。
	client := exec.CommandContext(ctx, "node", "../../typeclient/dist/index.js", "--url", "ws://"+gate+"/ws",
		"--username", player.username, "--game", "dhmj", "--room", "2002")
	client.Stdin = strings.NewReader(player.password + "\n")
	output, err := client.CombinedOutput()
	if err != nil {
		t.Fatalf("CLI 恢复麻将原桌失败：%v %s", err, output)
	}
	var entered, settled bool
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		var event struct {
			Name  string `json:"event"`
			Value struct {
				TableID     string `json:"tableId"`
				RoomID      string `json:"roomId"`
				UserID      uint64 `json:"userId,string"`
				OperationID string `json:"operationId"`
				Status      string `json:"status"`
			} `json:"value"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("CLI 输出不是有效的事件：%v %s", err, line)
		}
		switch event.Name {
		case "dhmj_enter":
			entered = event.Value.TableID == tableID && event.Value.RoomID == room
		case "dhmj_settlement":
			settled = event.Value.Status == "committed" && event.Value.UserID == player.id && event.Value.OperationID == operation
		}
	}
	if !entered || !settled {
		t.Fatalf("CLI 未输出原房间、原桌和本人结算：%s", output)
	}
}
