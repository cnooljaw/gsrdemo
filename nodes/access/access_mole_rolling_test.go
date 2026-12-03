package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/cnooljaw/gsr/cluster"
	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsrdemo/common/rpc/moleentry"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

// TestAccessMoleRollingRoomLiveMySQL 保护旧账户结清后才跨节点重进，新玩家可直接进入新节点。
func TestAccessMoleRollingRoomLiveMySQL(t *testing.T) {
	runAccessProcessFixture(t, 2, 2, "mole", dhmjOutageNone, true)
}

func verifyMoleRollingRoom(t *testing.T, ctx context.Context, gates []string, players []accessDemoPlayer, db *sql.DB,
	operationIDs *[]string, processes map[string]accessNodeProcess, redisAddress string) {
	t.Helper()
	const room, oldNode, newNode = "1001", "mole-old", "mole-new"
	online, old := processes["online"].address, processes[oldNode]
	switchRoom := func(node string, revision uint64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			instance, err := tryAccessProcessRPC(t, cluster.NodeID(node), processes[node].address, moleentry.ServiceName, moleentry.CheckRoomTargetCommand, room)
			if err == nil {
				if value := accessOnlineRPC(t, online, onlinerpc.SwitchReadyRoomNodeCommand, "mole", room, node, instance, revision, "test"); value != revision+1 {
					t.Fatalf("地鼠切换修订号不符：%v", value)
				}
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

	switchRoom(oldNode, 0)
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

	switchRoom(newNode, 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		status := accessProcessRPC(t, oldNode, old.address, moleentry.ServiceName, moleentry.GetRoomStatusCommand, room).(map[string]any)
		if status["mode"] == "draining" && status["pending_hits"] == uint64(1) {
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
	record := accessOnlineRPC(t, online, onlinerpc.GetRoomRolloutCommand, "mole", room).(map[string]any)
	var checkpoint accessMoleCheckpoint
	if err := json.Unmarshal(accessProcessRedis(t, ctx, redisAddress, "GET", accessRedisKey+":"+oldNode), &checkpoint); err != nil ||
		record["drained_at_ms"] == nil || checkpoint.Pending != nil || checkpoint.Pool.Hits != 1 {
		t.Fatalf("旧节点退出前未完成唯一入账和排空：%v %+v %v", record, checkpoint, err)
	}
	newHit := accessHitTarget(t, restored, view, "in-new-mole-room")
	*operationIDs = append(*operationIDs, newHit.HitId)
	accessWaitCommitted(t, ctx, db, newHit.HitId)
}
