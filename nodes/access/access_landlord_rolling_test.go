package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

const (
	landlordOtherRoom = "1002"
	landlordOtherNode = "landlord-other"
)

// TestAccessLandlordRollingRoomLiveMySQL 保护滚服时恢复原桌、跨房请求及结算后排空。
func TestAccessLandlordRollingRoomLiveMySQL(t *testing.T) {
	runAccessProcessFixture(t, 5, 2, "landlord", dhmjOutageNone, true)
}

type accessRoomAdminReport struct {
	Rollout map[string]any `json:"rollout"`
	Nodes   []struct {
		Node   string         `json:"node"`
		Status map[string]any `json:"status"`
	} `json:"nodes"`
}

func accessRoomAdminRequest(t *testing.T, ctx context.Context, address, path string, body map[string]string) []byte {
	t.Helper()
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+address+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("控制台请求 %s 失败: %s %v %s", path, response.Status, err, data)
	}
	return data
}

func switchAccessRoomOnConsole(t *testing.T, ctx context.Context, address, path, currentNode, target string, revision uint64) {
	t.Helper()
	var preflight map[string]string
	body := accessRoomAdminRequest(t, ctx, address, path+"/precheck", map[string]string{"target": target})
	if err := json.Unmarshal(body, &preflight); err != nil || preflight["revision"] != strconv.FormatUint(revision, 10) ||
		preflight["target"] != target || preflight["instance_id"] == "" {
		t.Fatalf("控制台未预检对应节点实例和修订号: %v %v", preflight, err)
	}
	if source, ok := preflight["current_node"]; !ok || source != currentNode {
		t.Fatalf("控制台预检应返回修订号 %d 对应的接客节点 %q，实际为 %v", revision, currentNode, preflight)
	}
	delete(preflight, "current_node")
	preflight["operator"] = "rolling-test"
	result := accessRoomAdminRequest(t, ctx, address, path+"/switch", preflight)
	if strings.TrimSpace(string(result)) != strconv.FormatUint(revision+1, 10) {
		t.Fatalf("切换后未返回对应修订号: %s", result)
	}
}

func verifyLandlordRollingRoom(t *testing.T, ctx context.Context, gates []string, players []accessDemoPlayer, db *sql.DB,
	operationIDs *[]string, processes map[string]accessNodeProcess, redisAddress, roomAdminAddress string) {
	t.Helper()
	room := testRoomIDs["landlord"]
	old, next, settlement := processes["landlord-old"], processes["landlord-new"], processes["settlement"]
	switchRoom := func(node accessNodeProcess, revision, want string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, node.binary, "-config", node.config, "-switch-room", revision, "-operator", "rolling-test").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "room_id="+room+" "+want) {
			t.Fatalf("房间切换失败: %v %s", err, out)
		}
	}
	type status struct {
		Instance string `json:"instance_id"`
		Mode     string `json:"mode"`
		Playing  uint64 `json:"playing_tables"`
		Settling uint64 `json:"settling_tables"`
	}
	readStatus := func(node accessNodeProcess) status {
		t.Helper()
		out, err := exec.CommandContext(ctx, node.binary, "-config", node.config, "-node-status").Output()
		var view status
		if err != nil {
			t.Fatalf("节点状态查询失败: %v", err)
		}
		if err := json.Unmarshal(out, &view); err != nil || view.Instance == "" {
			t.Fatalf("节点状态无效: %v %s", err, out)
		}
		return view
	}
	waitStatus := func(node accessNodeProcess, mode string, playing, settling uint64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			view := readStatus(node)
			if view.Mode == mode && view.Playing == playing && view.Settling == settling {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("节点进度不符: %+v", view)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	login := func(index int, gate string) *accessClient {
		t.Helper()
		client := dialAccess(t, gate)
		var reply demopb.LoginResponse
		player := &players[index]
		accessLoginResponse(t, client, player.username, player.password, &reply)
		if reply.UserId != player.id {
			t.Fatalf("登录用户变化: %d", reply.UserId)
		}
		return client
	}
	enter := func(client *accessClient, resume bool) landlordTestView {
		t.Helper()
		view := landlordProcessView(t, client, demopb.MsgId_C2S_ENTER_TABLE,
			&demopb.EnterTableRequest{Game: "landlord", RoomId: room, ResumeOnly: resume})
		if view.RoomId != room {
			t.Fatalf("同房切换改变房间号: %q", view.RoomId)
		}
		return view
	}
	switchRoom(old, "0", "game_node=landlord-old revision=1")
	switchAccessRoomOnConsole(t, ctx, roomAdminAddress, "/api/rooms/landlord/"+landlordOtherRoom, "", landlordOtherNode, 0)
	clients, bySeat, active := seatAccessLandlordRound(t, gates, players[:3], room)
	if active.GetPhase() != "playing" {
		t.Fatalf("老桌未开局: %s", active.GetPhase())
	}
	*operationIDs = append(*operationIDs, "landlord-"+active.GetTableId())
	waiting := login(3, gates[0])
	waitingView := enter(waiting, false)
	if waitingView.GetPhase() != "waiting" || waitingView.TableId == active.TableId {
		t.Fatal("未建成独立等待桌")
	}

	if page := accessRoomAdminRequest(t, ctx, roomAdminAddress, "/", nil); !strings.Contains(string(page), "节点进度") || !strings.Contains(string(page), "确认切换") {
		t.Fatal("控制台页面缺少切换和进度入口")
	}
	roomPath := "/api/rooms/landlord/" + room
	switchAccessRoomOnConsole(t, ctx, roomAdminAddress, roomPath, "landlord-old", "landlord-new", 1)
	oldInstance, newInstance := readStatus(old).Instance, readStatus(next).Instance
	record, _ := accessOnlineRPC(t, processes["online"].address, onlinerpc.GetRoomRolloutCommand, "landlord", room).(map[string]any)
	if record["operator"] != "rolling-test" || record["previous_instance_id"] != oldInstance || record["instance_id"] != newInstance {
		t.Fatalf("切换记录没有采用预检确认的节点实例: %v", record)
	}
	waitStatus(old, "draining", 1, 0)
	out, err := exec.CommandContext(ctx, next.binary, "-config", next.config, "-room-status").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "room_id="+room+" game_node=landlord-new revision=2") {
		t.Fatalf("切换后读取房间失败: %v %s", err, out)
	}
	newTable := enter(login(4, gates[1]), false)
	claimKey := func(index int) string {
		return accessGameClaimKey + ":" + strconv.FormatUint(players[index].id, 10)
	}
	if newTable.TableId == active.TableId || newTable.TableId == waitingView.TableId ||
		!strings.Contains(string(accessProcessRedis(t, ctx, redisAddress, "GET", claimKey(4))), "landlord-new") {
		t.Fatal("切换后新玩家未去新节点")
	}
	resumed := login(0, gates[1])
	view := enter(resumed, true)
	if view.TableId != active.TableId || view.GetPlayers()[view.Seat].GetLandlord().GetTrustee() {
		t.Fatal("切换后未恢复原桌并解除托管")
	}
	otherRoomRequest := &demopb.EnterTableRequest{Game: "landlord", RoomId: landlordOtherRoom}
	originalView := landlordProcessView(t, resumed, demopb.MsgId_C2S_ENTER_TABLE, otherRoomRequest)
	if originalView.GetRoomId() != room || originalView.GetTableId() != active.TableId || originalView.Seat != view.Seat {
		t.Fatalf("有原占用时显式选另一房应继续恢复原房原座: %s / %s / %d", originalView.GetRoomId(), originalView.GetTableId(), originalView.Seat)
	}
	clients[0] = resumed
	bySeat[view.Seat] = resumed

	deadline := time.Now().Add(5 * time.Second)
	for len(accessProcessRedis(t, ctx, redisAddress, "GET", claimKey(3))) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("旧节点未释放等待桌占用")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := enter(waiting, false); got.TableId != newTable.TableId {
		t.Fatal("释放等待桌后未在原连接进入新桌")
	}

	if err := settlement.process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitAccessProcessListenerClosed(t, settlement.address)
	_, pending := finishAccessLandlordRound(t, clients, bySeat, active, false)
	operation := pending.GetSettlement().GetOperationId()
	key := accessRedisKey + ":landlord-old"
	if operation != (*operationIDs)[len(*operationIDs)-1] ||
		len(accessProcessRedis(t, ctx, redisAddress, "HGET", key, operation)) == 0 {
		t.Fatal("旧节点未保存原结算请求")
	}
	waitStatus(old, "draining", 0, 1)
	var awaiting accessRoomAdminReport
	if err := json.Unmarshal(accessRoomAdminRequest(t, ctx, roomAdminAddress, roomPath, nil), &awaiting); err != nil || awaiting.Rollout["drained_at_ms"] != nil {
		t.Fatalf("待结算时提前确认了排空: %v %v", awaiting, err)
	}
	conn, err := net.DialTimeout("tcp", old.address, time.Second)
	if err != nil {
		t.Fatalf("旧节点在待结算时退出: %v", err)
	}
	_ = conn.Close()
	startAccessProcess(t, settlement.binary, []string{"-config", settlement.config}, settlement.address)
	accessWaitCommitted(t, ctx, db, operation)
	waitAccessProcessListenerClosed(t, old.address)
	var report accessRoomAdminReport
	err = json.Unmarshal(accessRoomAdminRequest(t, ctx, roomAdminAddress, roomPath, nil), &report)
	drainedAt, _ := report.Rollout["drained_at_ms"].(float64)
	switchedAt, _ := report.Rollout["switched_at_ms"].(float64)
	if err != nil || len(report.Nodes) != 2 || report.Nodes[0].Node != "landlord-old" || report.Nodes[0].Status != nil ||
		report.Rollout["revision"] != float64(2) || report.Rollout["previous_instance_id"] != oldInstance ||
		switchedAt <= 0 || drainedAt < switchedAt {
		t.Fatalf("旧节点退出后，控制台应仍能查到本次排空完成: %v %v", report, err)
	}
	if string(accessProcessRedis(t, ctx, redisAddress, "HLEN", key)) != "0" {
		t.Fatal("旧节点退出时仍有待结算记录")
	}
	for index := range 3 {
		if len(accessProcessRedis(t, ctx, redisAddress, "GET", claimKey(index))) != 0 {
			t.Fatalf("旧节点退出时仍有在局占用: %d", players[index].id)
		}
	}
	otherView := landlordProcessView(t, resumed, demopb.MsgId_C2S_ENTER_TABLE, otherRoomRequest)
	if otherView.GetRoomId() != landlordOtherRoom || otherView.GetTableId() == active.TableId || otherView.GetPhase() != "waiting" {
		t.Fatalf("原占用释放后应通过原连接进入另一房间: %s / %s / %s", otherView.GetRoomId(), otherView.GetTableId(), otherView.GetPhase())
	}
}
