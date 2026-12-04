package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cnooljaw/gsr/cluster"
	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

// TestAccessMoleRollingRoomLiveMySQL 保护控制台切换、待入账时保留占用，以及结清后跨节点重进。
func TestAccessMoleRollingRoomLiveMySQL(t *testing.T) {
	runAccessProcessFixture(t, 2, 2, "mole", dhmjOutageNone, true)
}

func verifyMoleRollingRoom(t *testing.T, ctx context.Context, gates []string, players []accessDemoPlayer, db *sql.DB,
	operationIDs *[]string, processes map[string]accessNodeProcess, redisAddress, roomAdminAddress string) {
	t.Helper()
	const room, oldNode, newNode = "1001", "mole-old", "mole-new"
	const roomPath = "/api/rooms/mole/" + room
	old := processes[oldNode]
	readStatus := func() accessRoomAdminReport {
		t.Helper()
		var report accessRoomAdminReport
		body := accessRoomAdminRequest(t, ctx, roomAdminAddress, roomPath, nil)
		if err := json.Unmarshal(body, &report); err != nil || len(report.Nodes) != 2 ||
			report.Nodes[0].Node != oldNode || report.Nodes[1].Node != newNode {
			t.Fatalf("控制台未返回地鼠房间的两个节点：%s %v", body, err)
		}
		return report
	}
	switchRoom := func(currentNode, node string, revision uint64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			value, err := tryAccessProcessRPC(t, cluster.NodeID(node), processes[node].address, gamenode.RoomServiceName, gamenode.CheckRoomTargetCommand, room)
			if err == nil {
				if instance, _ := value.(string); instance == "" {
					t.Fatalf("地鼠公共运维入口未返回目标实例：%v", value)
				}
				switchAccessRoomOnConsole(t, ctx, roomAdminAddress, roomPath, currentNode, node, revision)
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("地鼠目标未通过预检：%s %v", node, err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	login := func(index, gate int) (*accessClient, *demopb.LoginResponse) {
		t.Helper()
		client := dialAccess(t, gates[gate])
		var response demopb.LoginResponse
		player := players[index]
		accessLoginResponse(t, client, player.username, player.password, &response)
		if response.GetUserId() != player.id {
			t.Fatalf("登录身份不符：%v", &response)
		}
		return client, &response
	}
	request := &demopb.EnterTableRequest{Game: "mole", RoomId: room}
	enter := func(client *accessClient) *demopb.TableSnapshot {
		t.Helper()
		var response demopb.EnterTableResponse
		accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, request, &response)
		view := response.GetSnapshot()
		if view.GetRoomId() != room || view.GetTableId() == "" || view.GetMole().GetSilver() == nil {
			t.Fatalf("进桌回包缺少实际房间、桌号或余额：%v", &response)
		}
		return view
	}

	switchRoom("", oldNode, 0)
	first, _ := login(0, 0)
	original := enter(first)
	// 只锁原玩家的钱包，结算写入等待期间仍能读取其他玩家的新入桌余额。
	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	var before int64
	if err := lock.QueryRowContext(ctx, "SELECT amount FROM silver_balances WHERE user_id = ? FOR UPDATE", players[0].id).Scan(&before); err != nil {
		t.Fatal(err)
	}
	hit := accessHitTarget(t, first, original, "before-mole-cutover")
	*operationIDs = append(*operationIDs, hit.HitId)

	switchRoom(oldNode, newNode, 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		report := readStatus()
		status := report.Nodes[0].Status
		if status["mode"] == "draining" && status["pending_hits"] == float64(1) && report.Rollout["drained_at_ms"] == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("旧节点没有保留待入账命中：%v", status)
		}
		time.Sleep(25 * time.Millisecond)
	}
	var snapshot demopb.GetTableSnapshotResponse
	accessProcessResponse(t, first, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}, &snapshot)
	if snapshot.GetSnapshot().GetTableId() != original.GetTableId() || snapshot.GetSnapshot().GetRoomId() != room {
		t.Fatalf("切换后旧连接的快照未走原节点：%v", &snapshot)
	}
	late := accessRequest(t, first, demopb.MsgId_C2S_HIT, &demopb.HitRequest{ActionId: "after-mole-cutover", SpawnSeq: hit.SpawnSeq, Hole: hit.Hole})
	if late.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("旧节点仍接受新命中：%v", late)
	}
	fresh, _ := login(1, 1)
	newTable := enter(fresh)
	if newTable.GetTableId() == original.GetTableId() {
		t.Fatal("新玩家进了旧桌")
	}
	accessProcessResponse(t, first, demopb.MsgId_C2S_LEAVE_TABLE, demopb.MsgId_S2C_ACTION_ACK, &demopb.LeaveTableRequest{}, &demopb.ActionAck{})
	status, _ := accessProcessRPC(t, oldNode, old.address, gamenode.RoomServiceName, gamenode.GetRoomStatusCommand, room).(map[string]any)
	if status["room_id"] != room || status["game_node"] != oldNode || status["mode"] != "draining" ||
		status["pending_hits"] != uint64(1) || status["held_claims"] != uint64(1) {
		t.Fatalf("离桌后公共运维入口的排空进度不符：%v", status)
	}
	restored, response := login(0, 1)
	if response.GetResumeGame() != "mole" {
		t.Fatalf("未保留待结算账号的原占用：%v", response)
	}
	accessExpectClosed(t, first)
	resume := accessRequest(t, restored, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole", ResumeOnly: true})
	if resume.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("原锤未结清时恢复到了牌桌：%v", resume)
	}

	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	accessWaitCommitted(t, ctx, db, hit.HitId)
	waitAccessMoleClaimReleased(t, ctx, redisAddress, players[0].id)
	view := enter(restored)
	silver := view.GetMole().GetSilver()
	if view.GetTableId() != newTable.GetTableId() || silver.GetConfirmed().GetAmount() != before-hit.Debit+hit.Credit || silver.GetConfirmed().GetVersion() != 2 {
		t.Fatalf("结清后未以确认余额和新节点入桌：%v", view)
	}
	waitAccessProcessListenerClosed(t, old.address)
	report := readStatus()
	var checkpoint accessMoleCheckpoint
	if err := json.Unmarshal(accessProcessRedis(t, ctx, redisAddress, "GET", accessRedisKey+":"+oldNode), &checkpoint); err != nil ||
		report.Rollout["drained_at_ms"] == nil || report.Nodes[0].Status != nil || checkpoint.Pending != nil || checkpoint.Pool.Hits != 1 {
		t.Fatalf("旧节点退出前未完成唯一入账和排空：%v %+v %v", report, checkpoint, err)
	}
	// 模拟接入骤停，原座留在新地鼠节点，CLI 可带不同房间参数跨接入恢复。
	if err := processes["access-02"].process.Kill(); err != nil {
		t.Fatal(err)
	}
	accessExpectClosed(t, restored)
	for _, test := range []struct {
		requested, resumeGame string
	}{
		{requested: "2002", resumeGame: "mole"},
		{requested: room},
	} {
		hitID := verifyAccessMoleCLI(t, ctx, gates[0], players[0], test.requested, test.resumeGame, room, view.GetTableId(), operationIDs)
		accessWaitCommitted(t, ctx, db, hitID)
		waitAccessMoleClaimReleased(t, ctx, redisAddress, players[0].id)
	}
}

func verifyAccessMoleCLI(t *testing.T, ctx context.Context, gate string, player accessDemoPlayer,
	requestedRoom, resumeGame, actualRoom, tableID string, operationIDs *[]string) string {
	t.Helper()
	client := exec.CommandContext(ctx, "node", "../../typeclient/dist/index.js", "--url", "ws://"+gate+"/ws",
		"--username", player.username, "--game", "mole", "--room", requestedRoom, "--hits", "1")
	client.Stdin = strings.NewReader(player.password + "\n")
	output, runErr := client.CombinedOutput()
	var loggedIn, entered, left bool
	var hitID string
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		var event struct {
			Name  string `json:"event"`
			Value struct {
				ResumeGame string `json:"resumeGame"`
				Snapshot   struct {
					RoomID  string `json:"roomId"`
					TableID string `json:"tableId"`
				} `json:"snapshot"`
				Hit struct {
					ID     string `json:"hitId"`
					Status string `json:"status"`
				} `json:"hit"`
			} `json:"value"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			if runErr != nil {
				continue
			}
			t.Fatalf("无效地鼠 CLI 事件：%v %s", err, line)
		}
		switch event.Name {
		case "login":
			loggedIn = event.Value.ResumeGame == resumeGame
		case "enter":
			entered = event.Value.Snapshot.RoomID == actualRoom && event.Value.Snapshot.TableID == tableID
		case "hit":
			if event.Value.Hit.Status == "accepted" && event.Value.Hit.ID != "" {
				hitID = event.Value.Hit.ID
				*operationIDs = append(*operationIDs, hitID)
			}
		case "leave":
			left = true
		}
	}
	if runErr != nil {
		t.Fatalf("地鼠 CLI 运行失败：%v %s", runErr, output)
	}
	if !loggedIn || !entered || hitID == "" || !left {
		t.Fatalf("CLI 未进入实际房间并完成一锤：%s", output)
	}
	return hitID
}
