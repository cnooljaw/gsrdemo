package main

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/rpc/accessagent"
	"github.com/cnooljaw/gsrdemo/common/rpc/dhmjattack"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"
)

// TestAccessMoleRequestsUseCurrentIdentityAndPush 保护命中转发保留当前身份和 ActionID，拒绝结果不伪造余额，推送过滤旧登录。
func TestAccessMoleRequestsUseCurrentIdentityAndPush(t *testing.T) {
	gateAddress, backend, hits := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if response := accessLogin(t, client, "alice", "password"); response.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(response)
	}
	location := accessFixtureRPC(t, backend, 99).(map[string]any)
	if response := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}); response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(response)
	}
	for range 2 {
		response := accessRequest(t, client, demopb.MsgId_C2S_HIT, &demopb.HitRequest{ActionId: "same-action", SpawnSeq: 9, Hole: 2})
		if response.MsgId != uint32(demopb.MsgId_S2C_HIT) {
			t.Fatal(response)
		}
		args := <-hits
		if args[0] != uint64(7) || args[1] != location["login_id"] || args[2] != "same-action" || args[3] != uint64(9) || args[4] != int64(2) {
			t.Fatalf("hit args=%v", args)
		}
	}
	rejected := accessRequest(t, client, demopb.MsgId_C2S_HIT, &demopb.HitRequest{ActionId: "rejected-action", SpawnSeq: 9, Hole: 2})
	var rejectedHit demopb.HitResponse
	if err := proto.Unmarshal(rejected.Payload, &rejectedHit); err != nil || rejected.MsgId != uint32(demopb.MsgId_S2C_HIT) || rejectedHit.GetHit().GetStatus() != "rejected" || rejectedHit.Silver != nil {
		t.Fatalf("拒绝重试不能伪造余额: %v %v", &rejectedHit, err)
	}
	accessFixtureRPC(t, backend, 98, uint64(accessagent.MoleBalanceCorrectionPushCommand), "old-login", map[string]any{"table_id": "attack", "balance": int64(1), "available": int64(1), "revision": uint64(99)})
	accessFixtureRPC(t, backend, 98, uint64(accessagent.MoleBalanceCorrectionPushCommand), location["login_id"], map[string]any{"table_id": "old-attack", "balance": int64(1), "available": int64(1), "revision": uint64(99)})
	accessFixtureRPC(t, backend, 98, uint64(accessagent.MoleBalanceCorrectionPushCommand), location["login_id"], map[string]any{"table_id": "attack", "balance": int64(900), "available": int64(900), "revision": uint64(3)})
	response := readAccessEnvelope(t, client)
	var push demopb.BalancePush
	if response.RequestId != 0 || response.MsgId != uint32(demopb.MsgId_S2C_BALANCE_PUSH) {
		t.Fatal(response)
	}
	if err := proto.Unmarshal(response.Payload, &push); err != nil || push.GetSilver().GetBalance() != 900 {
		t.Fatalf("push=%v err=%v", &push, err)
	}
}

// TestAccessSharedTableSnapshot 保护同一请求按当前桌选择快照、保留座位状态，且回包先于查询期间到达的推送。
func TestAccessSharedTableSnapshot(t *testing.T) {
	barrier := newAccessEntryBarrier()
	gateAddress, backend, _ := startAccessBusinessFixture(t, "landlord-snapshot-order", barrier)
	t.Cleanup(barrier.release)
	client := dialAccess(t, gateAddress)
	if response := accessLogin(t, client, "alice", "password"); response.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(response)
	}
	location := accessFixtureRPC(t, backend, 99).(map[string]any)
	if response := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "landlord"}); response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(response)
	}
	payload, err := proto.Marshal(&commonv1.Envelope{MsgId: uint32(demopb.MsgId_C2S_GET_TABLE_SNAPSHOT), RequestId: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.WriteMessage(websocket.BinaryMessage, client.authenticatedFrame(payload)); err != nil {
		t.Fatal(err)
	}
	barrier.wait(t)
	accessFixtureRPC(t, backend, 98, uint64(accessagent.LandlordPlayPushCommand), location["login_id"], map[string]any{"table_id": "room", "revision": uint64(2), "user_id": uint64(7), "turn": uint64(2)})
	barrier.release()
	response, push := readAccessEnvelope(t, client), readAccessEnvelope(t, client)
	if response.RequestId != 2 || response.MsgId != uint32(demopb.MsgId_S2C_GET_TABLE_SNAPSHOT) || push.RequestId != 0 || push.MsgId != uint32(demopb.MsgId_S2C_LANDLORD_PLAY_PUSH) {
		t.Fatalf("消息顺序错误: response=%v push=%v", response, push)
	}
	var old demopb.GetTableSnapshotResponse
	var newer demopb.LandlordPlayPush
	if err := proto.Unmarshal(response.Payload, &old); err != nil {
		t.Fatal(err)
	}
	if err := proto.Unmarshal(push.Payload, &newer); err != nil {
		t.Fatal(err)
	}
	snapshot := old.GetSnapshot()
	if snapshot.GetTableId() != "room" || snapshot.GetRevision() != 1 || snapshot.GetLandlord().GetTurn() != 1 || newer.GetTurn() != 2 {
		t.Fatalf("快照轮次错误: response=%v push=%v", &old, &newer)
	}
	players := snapshot.GetPlayers()
	if len(players) != 2 || players[0].GetLandlord().GetRemaining() != 4 ||
		players[1].GetSeat() != 2 || !players[1].GetReady() || !players[1].GetLandlord().GetTrustee() || players[1].GetLandlord().GetRemaining() != 2 {
		t.Fatalf("斗地主快照没有保留对应座位的玩法状态：%v", players)
	}
	dhmj := &demopb.EnterTableRequest{Game: "dhmj"}
	accessExpectResumeGame(t, client, dhmj, "landlord")
	accessProcessResponse(t, client, demopb.MsgId_C2S_LEAVE_TABLE, demopb.MsgId_S2C_ACTION_ACK, &demopb.LeaveTableRequest{}, &demopb.ActionAck{})
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, dhmj, &demopb.EnterTableResponse{})
	var current demopb.GetTableSnapshotResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}, &current)
	if current.GetSnapshot().GetTableId() != "dhmj-1" || current.GetSnapshot().GetDhmj() == nil {
		t.Fatalf("切换后未按当前麻将桌取快照：%v", &current)
	}
	accessProcessResponse(t, client, demopb.MsgId_C2S_LEAVE_TABLE, demopb.MsgId_S2C_ACTION_ACK, &demopb.LeaveTableRequest{}, &demopb.ActionAck{})
	var mole demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}, &mole)
	moleSnapshot := mole.GetSnapshot()
	if moleSnapshot.GetTableId() != "attack" || moleSnapshot.GetPhase() != "playing" ||
		len(moleSnapshot.GetPlayers()) != 1 || moleSnapshot.GetPlayers()[0].GetUserId() != 7 ||
		moleSnapshot.GetMole().GetSilver().GetBalance() != 1000 {
		t.Fatalf("地鼠入桌缺少公共座位或余额基线：%v", &mole)
	}
	if got := accessRequest(t, client, demopb.MsgId_C2S_READY_TABLE, &demopb.ReadyTableRequest{}); got.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("地鼠接受了准备请求：%v", got)
	}
	var moleView demopb.GetTableSnapshotResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}, &moleView)
	moleDetail := moleView.GetSnapshot().GetMole()
	if len(moleDetail.GetTargets()) != 1 || moleDetail.GetTargets()[0].GetSpawnSeq() != 10 || moleDetail.GetSilver() != nil {
		t.Fatalf("当前地鼠桌快照应仅恢复场景：%v", &moleView)
	}
}

// TestAccessReplacedConnectionCannotUnbindNewLogin 保护重复登录后旧 Agent 退出及迟到断线不会清理新 LoginID。
func TestAccessReplacedConnectionCannotUnbindNewLogin(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	old := dialAccess(t, gateAddress)
	first := accessLogin(t, old, "alice", "password")
	if first.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(first)
	}
	previous := accessFixtureRPC(t, backend, 99).(map[string]any)
	current := dialAccess(t, gateAddress)
	second := accessLogin(t, current, "alice", "password")
	if second.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(second)
	}
	_ = old.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := old.ReadMessage(); err == nil {
		t.Fatal("旧连接未关闭")
	}
	now := accessFixtureRPC(t, backend, 99).(map[string]any)
	if now["login_id"] == previous["login_id"] || now["access_node"] != "access-01" {
		t.Fatal(fmt.Sprint(now))
	}
	_ = old.Close()
	if response := accessRequest(t, current, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}); response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(response)
	}
}

// TestAccessOnlineFailureDoesNotOpenGame 保护认证成功但 Online 绑定失败时关闭连接，不留下已认证可游戏的 Agent。
func TestAccessOnlineFailureDoesNotOpenGame(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	accessFixtureRPC(t, backend, 97, true)
	client := dialAccess(t, gateAddress)
	payload, err := proto.Marshal(&demopb.LoginRequest{AccessToken: accessAuthenticate(t, client, "alice", "password").AccessToken})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := proto.Marshal(&commonv1.Envelope{MsgId: uint32(demopb.MsgId_C2S_LOGIN), RequestId: 1, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	_ = client.SetWriteDeadline(time.Now().Add(time.Second))
	if err := client.WriteMessage(websocket.BinaryMessage, client.authenticatedFrame(frame)); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, contents, readErr := client.ReadMessage()
	if readErr != nil {
		t.Fatalf("Online 绑定失败应先返回错误: %v", readErr)
	}
	var envelope commonv1.Envelope
	if err := proto.Unmarshal(contents, &envelope); err != nil || envelope.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("Online 失败不应返回登录成功: %v %v", &envelope, err)
	}
	accessExpectClosed(t, client)
	if current := accessFixtureRPC(t, backend, 99); current != nil {
		t.Fatal(current)
	}
	accessFixtureRPC(t, backend, 97, false)
	healthy := dialAccess(t, gateAddress)
	if response := accessLogin(t, healthy, "alice", "password"); response.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal("恢复后新连接不能登录", response)
	}
}

// TestAccessOnlyKnownTargetRefusalCanContinue 保护只有明确的目标失效才返回可继续响应，超时、繁忙和错误类别不被当成未扣款。
func TestAccessOnlyKnownTargetRefusalCanContinue(t *testing.T) {
	gateAddress, _, hits := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if response := accessLogin(t, client, "alice", "password"); response.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(response)
	}
	if response := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}); response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(response)
	}
	for _, action := range []string{"target-gone", "timeout", "busy", "wrong-class"} {
		response := accessRequest(t, client, demopb.MsgId_C2S_HIT, &demopb.HitRequest{ActionId: action, SpawnSeq: 9, Hole: 2})
		<-hits
		if action != "target-gone" {
			if response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
				t.Fatalf("%s 不能变为明确拒绝: %v", action, response)
			}
			continue
		}
		var hit demopb.HitResponse
		if err := proto.Unmarshal(response.Payload, &hit); err != nil || response.MsgId != uint32(demopb.MsgId_S2C_HIT) || hit.Rejection != "target_unavailable" || hit.Hit != nil || hit.Silver != nil {
			t.Fatalf("目标失效不应有奖励或余额: %v %v", &hit, err)
		}
	}
}

// TestAccessDhmjReconnectAndLeave 保护真实 WebSocket 麻将接线、互斥，以及旧连接断开时按旧登录清理。
func TestAccessDhmjReconnectAndLeave(t *testing.T) {
	gateAddress, backend, calls := startAccessBusiness(t)
	old := dialAccess(t, gateAddress)
	if got := accessLogin(t, old, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	oldLogin := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, old, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}
	accessExpectResumeGame(t, old, &demopb.EnterTableRequest{Game: "mole"}, "dhmj")
	current := dialAccess(t, gateAddress)
	var login demopb.LoginResponse
	accessLoginResponse(t, current, "alice", "password", &login)
	if login.GetResumeGame() != "dhmj" {
		t.Fatalf("换连接丢失原游戏：%v", &login)
	}
	accessExpectResumeGame(t, current, &demopb.EnterTableRequest{Game: "mole"}, "dhmj")
	response := accessRequest(t, current, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj", ResumeOnly: true})
	var joined demopb.EnterTableResponse
	if err := proto.Unmarshal(response.Payload, &joined); err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) ||
		joined.GetSnapshot().GetTableId() != "dhmj-1" || len(joined.GetSnapshot().GetDhmj().GetHand()) != 2 {
		t.Fatalf("重登未恢复本人快照：%v %v", response, err)
	}
	select {
	case call := <-calls:
		if call[0] != "leave-dhmj" || call[1] != uint64(7) || call[2] != oldLogin {
			t.Fatalf("清理未使用旧登录：%v", call)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("旧连接未离开麻将")
	}
	if got := accessRequest(t, current, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}); got.MsgId != uint32(demopb.MsgId_S2C_GET_TABLE_SNAPSHOT) {
		t.Fatalf("旧连接清理影响了当前快照：%v", got)
	}
	if got := accessRequest(t, current, demopb.MsgId_C2S_LEAVE_TABLE, &demopb.LeaveTableRequest{}); got.MsgId != uint32(demopb.MsgId_S2C_ACTION_ACK) {
		t.Fatal(got)
	}
	if got := accessRequest(t, current, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatalf("麻将离桌后互斥占位仍存在：%v", got)
	}
}

// TestAccessResumeNeverCreatesNewGame 保护原占用已经释放时，迟到的恢复请求不会抢占账号或另选新桌。
func TestAccessResumeNeverCreatesNewGame(t *testing.T) {
	gateAddress, _, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	accessLoginResponse(t, client, "alice", "password", &demopb.LoginResponse{})
	accessExpectOriginalTableGone(t, client, "landlord")
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE,
		&demopb.EnterTableRequest{Game: "mole"}, &demopb.EnterTableResponse{})
}

// TestAccessResumeAfterConcurrentRelease 保护原占用在读取后、恢复前被旧连接释放时，明确返回原座消失。
func TestAccessResumeAfterConcurrentRelease(t *testing.T) {
	gateAddress, backend, _ := startAccessBusinessFixture(t, "release-before-resume", nil)
	client := dialAccess(t, gateAddress)
	accessLoginResponse(t, client, "alice", "password", &demopb.LoginResponse{})
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	accessFixtureRPC(t, backend, onlinerpc.ClaimGameCommand, uint64(7), login, "mole", "mole", "original-claim")
	accessExpectOriginalTableGone(t, client, "mole")
	var enter demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}, &enter)
	if enter.GetSnapshot() == nil {
		t.Fatalf("重新选择后应正常入桌：%v", &enter)
	}
}

// TestAccessCanSwitchWhenLeaveReplyIsLost 保护占用已释放但离桌回执丢失时，原连接可直接进入其他游戏。
func TestAccessCanSwitchWhenLeaveReplyIsLost(t *testing.T) {
	gateAddress, _, _ := startAccessBusinessFixture(t, "leave-reply-lost", nil)
	client := dialAccess(t, gateAddress)
	accessLoginResponse(t, client, "alice", "password", &demopb.LoginResponse{})
	var enter demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE,
		&demopb.EnterTableRequest{Game: "mole"}, &enter)
	if enter.GetSnapshot().GetMole() == nil {
		t.Fatalf("地鼠入桌缺少快照：%v", &enter)
	}
	leave := accessRequest(t, client, demopb.MsgId_C2S_LEAVE_TABLE, &demopb.LeaveTableRequest{})
	if leave.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("离桌回执丢失应走通用错误：%v", leave)
	}
	request := &demopb.EnterTableRequest{Game: "dhmj"}
	var switched demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, request, &switched)
	if switched.GetSnapshot().GetDhmj() == nil {
		t.Fatalf("占用已经释放，未能直接切换到麻将：%v", &switched)
	}
	var current demopb.GetTableSnapshotResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT,
		&demopb.GetTableSnapshotRequest{}, &current)
	if current.GetSnapshot().GetDhmj() == nil || current.GetSnapshot().GetTableId() != switched.GetSnapshot().GetTableId() {
		t.Fatalf("换游戏后仍按旧桌读取快照：%v", &current)
	}
}

// TestAccessUnconfirmedGameClaim 保护占用申请回执丢失时，只清理本次申请，保留更早的占用。
func TestAccessUnconfirmedGameClaim(t *testing.T) {
	for _, test := range []struct {
		name, scenario string
		originalClaim  bool
	}{
		{name: "调用超时", scenario: "claim-reply-lost"},
		{name: "存储响应丢失", scenario: "claim-store-reply-lost"},
		{name: "已有同游戏占用", scenario: "claim-reply-lost", originalClaim: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			address, backend, _ := startAccessBusinessFixture(t, test.scenario, nil)
			client := dialAccess(t, address)
			accessLoginResponse(t, client, "alice", "password", &demopb.LoginResponse{})
			if test.originalClaim {
				login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
				accessFixtureRPC(t, backend, onlinerpc.ClaimGameCommand, uint64(7), login, "mole", "mole", "original-claim")
			}
			failed := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"})
			if failed.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
				t.Fatalf("占用申请结果未知应返回原错误：%v", failed)
			}
			request := &demopb.EnterTableRequest{Game: "dhmj"}
			if test.originalClaim {
				accessExpectResumeGame(t, client, request, "mole")
				return
			}
			var entered demopb.EnterTableResponse
			accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, request, &entered)
			if entered.GetSnapshot().GetDhmj() == nil {
				t.Fatalf("只写入占用却挡住改选麻将：%v", &entered)
			}
		})
	}
}

// TestAccessResumeAfterClaimCleanupTimeout 保护候选占用清理失败时，仍由原游戏确认无座并释放占用。
func TestAccessResumeAfterClaimCleanupTimeout(t *testing.T) {
	address, _, _ := startAccessBusinessFixture(t, "claim-and-release-timeout", nil)
	client := dialAccess(t, address)
	accessLoginResponse(t, client, "alice", "password", &demopb.LoginResponse{})
	failed := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"})
	if failed.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("占用申请超时应返回通用错误：%v", failed)
	}
	request := &demopb.EnterTableRequest{Game: "dhmj"}
	accessExpectResumeGame(t, client, request, "mole")
	accessExpectOriginalTableGone(t, client, "mole")
	var entered demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, request, &entered)
	if entered.GetSnapshot().GetDhmj() == nil {
		t.Fatalf("地鼠确认无原座后应可改选麻将：%v", &entered)
	}
}

// TestAccessSwitchClaimTimeoutKeepsCurrentTable 保护 Online 未确认换游戏时，原连接仍按原桌读取场景。
func TestAccessSwitchClaimTimeoutKeepsCurrentTable(t *testing.T) {
	gate, _, _ := startAccessBusinessFixture(t, "claim-reply-lost", nil)
	client := dialAccess(t, gate)
	accessLoginResponse(t, client, "alice", "password", &demopb.LoginResponse{})
	var original demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE,
		&demopb.EnterTableRequest{Game: "dhmj"}, &original)
	response := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"})
	if response.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("换游戏申请超时应返回错误：%v", response)
	}
	var snapshot demopb.GetTableSnapshotResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT,
		&demopb.GetTableSnapshotRequest{}, &snapshot)
	if snapshot.GetSnapshot().GetDhmj() == nil || snapshot.GetSnapshot().GetTableId() != original.GetSnapshot().GetTableId() {
		t.Fatalf("换游戏结果未知时丢失原桌路由：%v", &snapshot)
	}
}

func accessExpectResumeGame(t *testing.T, client *accessClient, request *demopb.EnterTableRequest, game string) {
	t.Helper()
	var response demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, request, &response)
	if response.GetResumeGame() != game {
		t.Fatalf("应提示恢复 %q：%v", game, &response)
	}
}

func accessExpectOriginalTableGone(t *testing.T, client *accessClient, game string) {
	t.Helper()
	var response demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE,
		&demopb.EnterTableRequest{Game: game, ResumeOnly: true}, &response)
	if response.GetOriginalTableGone() == nil {
		t.Fatalf("应确认 %q 原桌已消失：%v", game, &response)
	}
}

// TestAccessDhmjActionRequests 保护六种客户端动作的 RPC 类型与参数顺序、通用成功回包和麻将规则错误。
func TestAccessDhmjActionRequests(t *testing.T) {
	gateAddress, backend, calls := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_DHMJ_DISCARD, &demopb.DhmjDiscardRequest{Turn: 1, Tile: 5}); got.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatalf("未入桌的连接提交了麻将动作：%v", got)
	}
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}

	const turn uint64 = 1<<54 + 1
	const windowID uint64 = 1<<55 + 3
	for _, action := range []struct {
		id      demopb.MsgId
		request proto.Message
		command runtime.CommandID
		args    []any
	}{
		{demopb.MsgId_C2S_DHMJ_DISCARD, &demopb.DhmjDiscardRequest{Turn: turn, Tile: 5}, dhmjattack.TableDiscardCommand, []any{turn, int64(5)}},
		{demopb.MsgId_C2S_DHMJ_RESPOND, &demopb.DhmjRespondRequest{WindowId: windowID, Action: 6}, dhmjattack.TableRespondCommand, []any{windowID, int64(6)}},
		{demopb.MsgId_C2S_DHMJ_SELF_WIN, &demopb.DhmjSelfWinRequest{Turn: turn}, dhmjattack.TableSelfWinCommand, []any{turn}},
		{demopb.MsgId_C2S_DHMJ_KONG, &demopb.DhmjKongRequest{Turn: turn, Tile: 7}, dhmjattack.TableKongCommand, []any{turn, int64(7)}},
		{demopb.MsgId_C2S_DHMJ_PASS_SELF, &demopb.DhmjPassSelfRequest{Turn: turn}, dhmjattack.TablePassSelfCommand, []any{turn}},
		{demopb.MsgId_C2S_DHMJ_TRUSTEE, &demopb.DhmjTrusteeRequest{Enabled: true}, dhmjattack.TableTrusteeCommand, []any{true}},
	} {
		got := accessRequest(t, client, action.id, action.request)
		if got.MsgId != uint32(demopb.MsgId_S2C_ACTION_ACK) || got.RequestId != 1 || len(got.Payload) != 0 {
			t.Fatalf("%s 未返回空确认：%v", action.id, got)
		}
		want := append([]any{action.command, uint64(7), login}, action.args...)
		select {
		case call := <-calls:
			if !reflect.DeepEqual(call, want) {
				t.Fatalf("%s 的 RPC 参数：%#v，预期 %#v", action.id, call, want)
			}
		default:
			t.Fatalf("%s 未走麻将 RPC", action.id)
		}
	}

	if got := accessRequest(t, client, demopb.MsgId_C2S_DHMJ_DISCARD, &demopb.DhmjDiscardRequest{Tile: 5}); got.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) || got.RequestId != 1 {
		t.Fatalf("麻将拒绝旧轮次后仍返回成功：%v", got)
	}
	if got := accessRequest(t, client, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}); got.MsgId != uint32(demopb.MsgId_S2C_GET_TABLE_SNAPSHOT) {
		t.Fatalf("业务拒绝后无法恢复牌桌：%v", got)
	}
}

// TestAccessDhmjSettlementPushFiltersRecipient 保护本人结算经过真实 Cluster 和 WebSocket，只向当前桌的当前登录推送。
func TestAccessDhmjSettlementPushFiltersRecipient(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}

	const balance int64 = 1<<54 + 30
	const version uint64 = 1<<55 + 2
	push := func(target any, table string, uid uint64, operationID string, fees any) {
		t.Helper()
		accessFixtureRPC(t, backend, 98, uint64(dhmjSettlementPushCommand), target, map[string]any{
			"table_id": table,
			"settlement": map[string]any{
				"operation_id": operationID, "status": "committed", "user_id": uid,
				"fee": fees, "paid": int64(10), "received": int64(0), "balance": balance, "version": version,
			},
		})
	}
	push("old-login", "dhmj-1", 7, "old-login", int64(50))
	push(login, "another-table", 7, "old-table", int64(50))
	push(login, "dhmj-1", 8, "another-user", int64(50))
	push(login, "dhmj-1", 7, "bad-fee", nil)
	push(login, "dhmj-1", 7, "round-1", int64(50))

	response := readAccessEnvelope(t, client)
	var body demopb.DhmjSettlementPush
	if err := proto.Unmarshal(response.Payload, &body); err != nil || response.MsgId != uint32(demopb.MsgId_S2C_DHMJ_SETTLEMENT_PUSH) || response.RequestId != 0 {
		t.Fatalf("没有收到麻将结算推送：%v %v", response, err)
	}
	silver := body.GetSettlement()
	if body.GetTableId() != "dhmj-1" || silver.GetOperationId() != "round-1" || silver.GetUserId() != 7 ||
		silver.GetFee() != 50 || silver.GetPaid() != 10 || silver.GetBalance() != balance || silver.GetVersion() != version {
		t.Fatalf("收到错误的麻将回执：%v", &body)
	}
}

// TestAccessDhmjDiscardPush 保护出牌事件仅转给当前桌和当前登录，且包含快照恢复所需的事件序号。
func TestAccessDhmjDiscardPush(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	response := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"})
	var entry demopb.EnterTableResponse
	if err := proto.Unmarshal(response.Payload, &entry); err != nil || response.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) ||
		entry.GetSnapshot().GetRevision() != 8 {
		t.Fatalf("进桌快照缺少事件序号：%v %v", response, err)
	}

	push := func(target any, table string, revision uint64, seat int64) {
		t.Helper()
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjDiscardPushCommand), target, map[string]any{
			"table_id": table, "revision": revision, "seat": seat, "turn": uint64(7), "tile": int64(0x25),
		})
	}
	push("old-login", "dhmj-1", 9, 0)
	push(login, "another-table", 9, 1)
	push(login, "dhmj-1", 0, 2)
	push(login, "dhmj-1", 9, 4)
	push(login, "dhmj-1", 9, 3)

	response = readAccessEnvelope(t, client)
	var discard demopb.DhmjDiscardPush
	if err := proto.Unmarshal(response.Payload, &discard); err != nil || response.MsgId != uint32(demopb.MsgId_S2C_DHMJ_DISCARD_PUSH) || response.RequestId != 0 {
		t.Fatalf("未收到麻将出牌推送：%v %v", response, err)
	}
	if discard.GetTableId() != "dhmj-1" || discard.GetRevision() != 9 || discard.GetSeat() != 3 ||
		discard.GetTurn() != 7 || discard.GetTile() != 0x25 {
		t.Fatalf("出牌推送错误：%v", &discard)
	}
}

// TestAccessDhmjTilePushHidesOtherSeats 保护摸牌和补花的公开信息仍可送达，其他座位的暗牌在 Access 被剔除。
func TestAccessDhmjTilePushHidesOtherSeats(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}
	for i, seat := range []int64{2, 0} {
		revision := uint64(9 + i*2)
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjFlowerPushCommand), login, map[string]any{
			"table_id": "dhmj-1", "revision": revision, "seat": seat, "remaining": int64(13), "from_draw": true, "hand_count": int64(13),
			"flowers": []any{int64(0x41), int64(0x42)}, "replacements": []any{int64(0x42), int64(5)},
		})
		got := readAccessEnvelope(t, client)
		var flower demopb.DhmjFlowerPush
		if err := proto.Unmarshal(got.Payload, &flower); err != nil || got.MsgId != uint32(demopb.MsgId_S2C_DHMJ_FLOWER_PUSH) || got.RequestId != 0 ||
			flower.GetSeat() != seat || flower.GetRevision() != revision || !flower.GetFromDraw() || flower.GetRemaining() != 13 ||
			flower.GetHandCount() != 13 || !reflect.DeepEqual(flower.GetFlowers(), []int64{0x41, 0x42}) {
			t.Fatalf("补花公开信息错误：%v %v", got, err)
		}
		var wantReplacements []int64
		if seat == 0 {
			wantReplacements = []int64{0x42, 5}
		}
		if !reflect.DeepEqual(flower.GetReplacements(), wantReplacements) {
			t.Fatalf("补花替换牌可见性错误：%v", &flower)
		}

		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjDrawPushCommand), login, map[string]any{
			"table_id": "dhmj-1", "revision": revision + 1, "seat": seat, "remaining": int64(13), "turn": uint64(7), "tile": int64(5),
		})
		got = readAccessEnvelope(t, client)
		var draw demopb.DhmjDrawPush
		if err := proto.Unmarshal(got.Payload, &draw); err != nil || got.MsgId != uint32(demopb.MsgId_S2C_DHMJ_DRAW_PUSH) || got.RequestId != 0 ||
			draw.GetSeat() != seat || draw.GetRevision() != revision+1 || draw.GetTurn() != 7 || draw.GetRemaining() != 13 {
			t.Fatalf("摸牌公开信息错误：%v %v", got, err)
		}
		if (seat == 0 && draw.GetTile() != 5) || (seat != 0 && draw.Tile != nil) {
			t.Fatalf("摸到的暗牌可见性错误：%v", &draw)
		}
	}
}

// TestAccessDhmjDealPush 保护开局发牌只转给当前桌的本人，拒绝错座、错用户或不完整的起手牌。
func TestAccessDhmjDealPush(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}

	ids := []any{uint64(7), uint64(8), uint64(9), uint64(10)}
	hand := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 0x11, 0x12, 0x13, 0x41}
	push := func(table string, seat int64, ids []any, tiles []int64) {
		t.Helper()
		cards := make([]any, len(tiles))
		for i, tile := range tiles {
			cards[i] = tile
		}
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjDealPushCommand), login, map[string]any{
			"table_id": table, "revision": uint64(1), "seat": seat, "dealer_seat": int64(2),
			"remaining": int64(92), "player_ids": ids, "hand": cards,
		})
	}
	push("another-table", 0, ids, hand)
	push("dhmj-1", 1, ids, hand)
	push("dhmj-1", 0, []any{uint64(11), uint64(8), uint64(9), uint64(10)}, hand)
	push("dhmj-1", 0, ids, hand[:12])
	push("dhmj-1", 0, ids, hand)

	got := readAccessEnvelope(t, client)
	var deal demopb.DhmjDealPush
	if err := proto.Unmarshal(got.Payload, &deal); err != nil || got.MsgId != uint32(demopb.MsgId_S2C_DHMJ_DEAL_PUSH) || got.RequestId != 0 {
		t.Fatalf("未收到发牌推送：%v %v", got, err)
	}
	if deal.GetTableId() != "dhmj-1" || deal.GetRevision() != 1 || deal.GetSeat() != 0 ||
		deal.GetDealerSeat() != 2 || deal.GetRemaining() != 92 ||
		!reflect.DeepEqual(deal.GetPlayerIds(), []uint64{7, 8, 9, 10}) || !reflect.DeepEqual(deal.GetHand(), hand) {
		t.Fatalf("错误发牌信息：%v", &deal)
	}
}

// TestAccessDhmjTurnPush 保护窗口、抢杠和轮次事件只转给当前座位，并拒绝错误的阶段或私有选项。
func TestAccessDhmjTurnPush(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}
	push := func(seat int64, revision uint64, phase string, fields map[string]any) {
		t.Helper()
		payload := map[string]any{"table_id": "dhmj-1", "revision": revision, "seat": seat,
			"phase": phase, "active_seat": int64(2), "turn": uint64(3), "server_ms": int64(100), "deadline_ms": int64(200)}
		for key, value := range fields {
			payload[key] = value
		}
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjTurnPushCommand), login, payload)
	}
	read := func(phase string, revision uint64) *demopb.DhmjTurnPush {
		t.Helper()
		got := readAccessEnvelope(t, client)
		var turn demopb.DhmjTurnPush
		if err := proto.Unmarshal(got.Payload, &turn); err != nil || got.MsgId != uint32(demopb.MsgId_S2C_DHMJ_TURN_PUSH) ||
			got.RequestId != 0 || turn.GetPhase() != phase || turn.GetRevision() != revision {
			t.Fatalf("错误的轮次推送：%v %v", got, err)
		}
		return &turn
	}

	response := map[string]any{"window_id": uint64(5), "window_tile": int64(0x14), "rob_kong": true, "offers": []any{int64(6), int64(7)}}
	push(1, 9, "respond", response)
	push(0, 9, "respond", nil)
	push(0, 9, "self", map[string]any{"can_self_win": true})
	push(0, 9, "respond", response)
	window := read("respond", 9)
	if window.GetWindowId() != 5 || !window.GetRobKong() || window.GetWindowTile() != 0x14 ||
		window.GetDeadlineMs() != 200 || !reflect.DeepEqual(window.GetOffers(), []int64{6, 7}) {
		t.Fatalf("抢杠窗口内容错误：%v", window)
	}

	push(0, 10, "self", map[string]any{"active_seat": int64(0), "can_self_win": true, "concealed_kongs": []any{int64(0x11)}})
	if self := read("self", 10); !self.GetCanSelfWin() || !reflect.DeepEqual(self.GetConcealedKongs(), []int64{0x11}) {
		t.Fatalf("本人自选动作未送达：%v", self)
	}
	push(0, 11, "discard", map[string]any{"active_seat": int64(0), "turn": uint64(4), "can_discard": true})
	if next := read("discard", 11); next.GetWindowId() != 0 || !next.GetCanDiscard() || next.GetTurn() != 4 {
		t.Fatalf("窗口关闭后没有恢复出牌：%v", next)
	}
}

// TestAccessDhmjRulingPushes 保护已完成的副露和一炮多响终局按原事件字段转发。
func TestAccessDhmjRulingPushes(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}

	pushMeld := func(table string, tiles []any) {
		t.Helper()
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjMeldPushCommand), login, map[string]any{
			"table_id": table, "revision": uint64(10), "seat": int64(1), "meld_index": int64(0),
			"meld": map[string]any{"kind": "added_kong", "source_seat": int64(2), "tiles": tiles},
		})
	}
	tiles := []any{int64(5), int64(5), int64(5), int64(5)}
	pushMeld("another-table", tiles)
	pushMeld("dhmj-1", tiles[:3])
	pushMeld("dhmj-1", tiles)
	got := readAccessEnvelope(t, client)
	var meld demopb.DhmjMeldPush
	if err := proto.Unmarshal(got.Payload, &meld); err != nil || got.MsgId != uint32(demopb.MsgId_S2C_DHMJ_MELD_PUSH) ||
		got.RequestId != 0 || meld.GetTableId() != "dhmj-1" || meld.GetRevision() != 10 || meld.GetSeat() != 1 ||
		meld.GetMeldIndex() != 0 || meld.GetMeld().GetKind() != "added_kong" || meld.GetMeld().GetSourceSeat() != 2 ||
		!reflect.DeepEqual(meld.GetMeld().GetTiles(), []int64{5, 5, 5, 5}) {
		t.Fatalf("副露裁决推送错误：%v %v", got, err)
	}

	pushEnd := func(revision uint64, secondSeat int64) {
		t.Helper()
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjRoundEndPushCommand), login, map[string]any{
			"table_id": "dhmj-1", "revision": revision, "round_end": map[string]any{
				"kind": "discard_hu", "source_seat": int64(1), "tile": int64(7), "rob_kong": true,
				"winners": []any{map[string]any{"seat": int64(0), "point": int64(3)}, map[string]any{"seat": secondSeat, "point": int64(2)}},
			},
		})
	}
	pushEnd(11, 0)
	pushEnd(12, 3)
	got = readAccessEnvelope(t, client)
	var roundEnd demopb.DhmjRoundEndPush
	if err := proto.Unmarshal(got.Payload, &roundEnd); err != nil || got.MsgId != uint32(demopb.MsgId_S2C_DHMJ_ROUND_END_PUSH) ||
		got.RequestId != 0 || roundEnd.GetRevision() != 12 {
		t.Fatalf("终局裁决推送错误：%v %v", got, err)
	}
	result := roundEnd.GetRoundEnd()
	winners := result.GetWinners()
	if result.GetKind() != "discard_hu" || result.GetSourceSeat() != 1 || result.GetTile() != 7 || !result.GetRobKong() ||
		len(winners) != 2 || winners[0].GetSeat() != 0 || winners[0].GetPoint() != 3 || winners[1].GetSeat() != 3 {
		t.Fatalf("抢杠终局信息错误：%v", result)
	}
}

// TestAccessDhmjSeatAndTrusteePush 保护麻将座位和托管事件转发，并过滤无效的座位变化。
func TestAccessDhmjSeatAndTrusteePush(t *testing.T) {
	gateAddress, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, gateAddress)
	if got := accessLogin(t, client, "alice", "password"); got.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal(got)
	}
	login := accessFixtureRPC(t, backend, 99).(map[string]any)["login_id"]
	if got := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj"}); got.MsgId != uint32(demopb.MsgId_S2C_ENTER_TABLE) {
		t.Fatal(got)
	}
	const uid uint64 = 1<<54 + 7
	push := func(target any, table string, revision uint64, joined, ready bool) {
		t.Helper()
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjSeatPushCommand), target, map[string]any{
			"table_id": table, "revision": revision, "seat": int64(3), "user_id": uid, "joined": joined, "ready": ready,
		})
	}
	push("old-login", "dhmj-1", 9, true, true)
	push(login, "another-table", 9, true, true)
	push(login, "dhmj-1", 9, false, true)
	push(login, "dhmj-1", 10, true, true)
	push(login, "dhmj-1", 11, false, false)
	for _, expected := range []struct {
		revision uint64
		joined   bool
	}{{10, true}, {11, false}} {
		envelope := readAccessEnvelope(t, client)
		var event demopb.DhmjSeatPush
		err := proto.Unmarshal(envelope.Payload, &event)
		if err != nil || envelope.MsgId != uint32(demopb.MsgId_S2C_DHMJ_SEAT_PUSH) || envelope.RequestId != 0 ||
			event.GetTableId() != "dhmj-1" || event.GetRevision() != expected.revision || event.GetSeat() != 3 ||
			event.GetUserId() != uid || event.GetJoined() != expected.joined || event.GetReady() != expected.joined {
			t.Fatalf("错误的麻将座位推送：%v %v", &event, err)
		}
	}
	for i, enabled := range []bool{true, false} {
		revision := uint64(12 + i)
		accessFixtureRPC(t, backend, 98, uint64(accessagent.DhmjTrusteePushCommand), login, map[string]any{
			"table_id": "dhmj-1", "revision": revision, "seat": int64(3), "enabled": enabled,
		})
		envelope := readAccessEnvelope(t, client)
		var event demopb.DhmjTrusteePush
		err := proto.Unmarshal(envelope.Payload, &event)
		if err != nil || envelope.MsgId != uint32(demopb.MsgId_S2C_DHMJ_TRUSTEE_PUSH) || envelope.RequestId != 0 ||
			event.GetTableId() != "dhmj-1" || event.GetRevision() != revision || event.GetSeat() != 3 || event.GetEnabled() != enabled {
			t.Fatalf("错误的麻将托管推送：%v %v", &event, err)
		}
	}
}
