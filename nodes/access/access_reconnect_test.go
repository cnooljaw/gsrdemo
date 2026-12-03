package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	"github.com/cnooljaw/gsr/runtime"
	molerpc "github.com/cnooljaw/gsrdemo/common/rpc/mole"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

// TestAccessTwoNodesReconnectLiveMySQL 保护双接入重连、依赖节点故障隔离及结算恢复后的唯一入账。
func TestAccessTwoNodesReconnectLiveMySQL(t *testing.T) {
	runAccessClientsLiveMySQL(t, 3, 2, "mole", dhmjOutageNone)
}

func accessProcessResponse(t *testing.T, client *accessClient, id, expected demopb.MsgId, request, response proto.Message) {
	t.Helper()
	envelope := accessRequest(t, client, id, request)
	if envelope.MsgId != uint32(expected) {
		t.Fatalf("request %v: want %v, got %v", id, expected, envelope)
	}
	if expected == demopb.MsgId_S2C_ACTION_ACK && len(envelope.Payload) != 0 {
		t.Fatalf("request %v returned non-empty ActionAck: %v", id, envelope)
	}
	if err := proto.Unmarshal(envelope.Payload, response); err != nil {
		t.Fatal(err)
	}
}

func accessOnlineRPC(t *testing.T, address string, command runtime.CommandID, args ...any) any {
	t.Helper()
	return accessProcessRPC(t, "online", address, onlinerpc.ServiceName, command, args...)
}

func accessProcessRPC(t *testing.T, node cluster.NodeID, address string, service cluster.ServiceName, command runtime.CommandID, args ...any) any {
	t.Helper()
	result, err := tryAccessProcessRPC(t, node, address, service, command, args...)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func tryAccessProcessRPC(t *testing.T, node cluster.NodeID, address string, service cluster.ServiceName, command runtime.CommandID, args ...any) (any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var result any
	main := &accessFixtureCaller{cancel: cancel, work: func(self gsr.ServiceContext) error {
		var err error
		result, err = self.Cluster().Call(ctx, node, service, command, args...)
		return err
	}}
	err := gsr.Run(ctx, gsr.Config{
		Logging: logging.Config{Directory: t.TempDir()},
		Cluster: gsr.ClusterConfig{Nodes: map[cluster.NodeID]string{node: address}},
	}, main)
	return result, err
}

func accessLoginAndEnter(t *testing.T, address string, player *accessDemoPlayer) (*accessClient, *demopb.TableSnapshot) {
	t.Helper()
	return accessLoginMole(t, address, player, false)
}

func accessLoginMole(t *testing.T, address string, player *accessDemoPlayer, originalGone bool) (*accessClient, *demopb.TableSnapshot) {
	t.Helper()
	client := dialAccess(t, address)
	var login demopb.LoginResponse
	accessLoginResponse(t, client, player.username, player.password, &login)
	if login.UserId != player.id {
		t.Fatalf("跨接入身份变化: got=%d want=%d", login.UserId, player.id)
	}
	if game := login.GetResumeGame(); game != "" && game != "mole" {
		t.Fatalf("返回了错误的恢复目标：%v", &login)
	}
	var enter demopb.EnterTableResponse
	newEntry := true
	if originalGone {
		accessExpectOriginalTableGone(t, client, "mole")
	} else if login.GetResumeGame() == "mole" {
		accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE,
			&demopb.EnterTableRequest{Game: "mole", ResumeOnly: true}, &enter)
		newEntry = enter.GetOriginalTableGone() != nil
	}
	if newEntry {
		// 验收程序在确认旧座消失后明确选择一次新入桌。
		accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}, &enter)
	}
	if enter.GetSnapshot().GetTableId() == "" || enter.GetSnapshot().GetMole().GetSilver() == nil {
		t.Fatalf("重连缺少快照或初始余额: %v", &enter)
	}
	return client, enter.GetSnapshot()
}

func accessNextSnapshot(t *testing.T, client *accessClient, tableId string) *demopb.TableSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		envelope := readAccessEnvelope(t, client)
		if envelope.MsgId != uint32(demopb.MsgId_S2C_SNAPSHOT_PUSH) {
			continue
		}
		var push demopb.SnapshotPush
		if err := proto.Unmarshal(envelope.Payload, &push); err != nil {
			t.Fatal(err)
		}
		if push.GetSnapshot().GetTableId() != tableId {
			t.Fatalf("收到其它组推送: %v", &push)
		}
		return push.Snapshot
	}
	t.Fatal("新接入未收到游戏推送")
	return nil
}

// accessWaitCommitted 由验收程序集中核对本次操作，不经过玩家协议；查询仅用于有界的测试收尾。
func accessWaitCommitted(t *testing.T, ctx context.Context, db *sql.DB, hitIDs ...string) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	args := make([]any, 0, len(hitIDs))
	unique := make(map[string]bool, len(hitIDs))
	for _, id := range hitIDs {
		if !unique[id] {
			unique[id] = true
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		t.Fatal("验收必须指定本次操作 ID")
	}
	query := "SELECT operation_id, status FROM settlement_operations WHERE operation_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")"
	for {
		rows, err := db.QueryContext(wait, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for rows.Next() {
			var id, status string
			if err := rows.Scan(&id, &status); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			if !unique[id] || status != "committed" {
				_ = rows.Close()
				t.Fatalf("命中未入账: id=%s status=%s", id, status)
			}
			found++
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		if found == len(args) {
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("本次操作未在期限内全部入账: ids=%v: %v", hitIDs, wait.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func accessHitTarget(t *testing.T, client *accessClient, snapshot *demopb.TableSnapshot, actionID string) *demopb.Hit {
	t.Helper()
	response, _ := accessHitTargetResponse(t, client, snapshot, actionID)
	return response.Hit
}

func accessHitTargetResponse(t *testing.T, client *accessClient, snapshot *demopb.TableSnapshot, actionID string) (*demopb.HitResponse, []*commonv1.Envelope) {
	t.Helper()
	// 其他玩家不发命中请求，等待一个未过期目标，再仅提交一次命中。
	var target *demopb.Target
	deadline := time.Now().Add(5 * time.Second)
	for target == nil && time.Now().Before(deadline) {
		for _, candidate := range snapshot.GetMole().GetTargets() {
			if !candidate.Claimed && candidate.DeadlineMs > time.Now().Add(200*time.Millisecond).UnixMilli() {
				target = candidate
				break
			}
		}
		if target == nil {
			snapshot = accessNextSnapshot(t, client, snapshot.TableId)
		}
	}
	if target == nil {
		t.Fatal("没有可命中的目标")
	}
	var hit demopb.HitResponse
	response, pushes := accessRequestAndPushes(t, client, demopb.MsgId_C2S_HIT,
		&demopb.HitRequest{ActionId: actionID, SpawnSeq: target.SpawnSeq, Hole: target.Hole})
	if err := proto.Unmarshal(response.Payload, &hit); err != nil || response.MsgId != uint32(demopb.MsgId_S2C_HIT) {
		t.Fatalf("命中响应错误: %v %v", response, err)
	}
	if hit.GetHit().GetHitId() == "" || hit.Hit.Status != "accepted" {
		t.Fatalf("命中未被接纳: %v", &hit)
	}
	return &hit, pushes
}

func accessExpectClosed(t *testing.T, client *accessClient) {
	t.Helper()
	_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := client.ReadMessage(); err != nil {
			var networkError net.Error
			if errors.As(err, &networkError) && networkError.Timeout() {
				t.Fatal("旧接入连接未关闭")
			}
			break
		}
	}
}

func verifyAccessReconnect(t *testing.T, ctx context.Context, routes map[string]string, gates []string,
	player *accessDemoPlayer, db *sql.DB, operationIDs *[]string) string {
	t.Helper()
	var initial int64
	if err := db.QueryRowContext(ctx, "SELECT amount FROM silver_balances WHERE user_id = ?", player.id).Scan(&initial); err != nil {
		t.Fatal(err)
	}
	old, snapshot := accessLoginAndEnter(t, gates[0], player)
	previous := accessOnlineRPC(t, routes["online"], onlinerpc.LookupCommand, player.id).(map[string]any)
	if previous["access_node"] != "access-01" {
		t.Fatalf("旧接入路由错误: %v", previous)
	}
	hit := accessHitTarget(t, old, snapshot, "cross-access-hit")
	*operationIDs = append(*operationIDs, hit.HitId)

	// 本段验收连接替换。离桌时仍有待入账的边界由结算中断场景独立覆盖。
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		value := accessProcessRPC(t, "mole", routes["mole"], molerpc.ServiceName, molerpc.MoleOperationStatusCommand, player.id, hit.HitId)
		if record, _ := value.(map[string]any); record["status"] == "committed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("替换连接前未收到原命中回执")
		}
	}
	current, snapshot := accessLoginAndEnter(t, gates[1], player)
	accessExpectClosed(t, old)

	location := accessOnlineRPC(t, routes["online"], onlinerpc.LookupCommand, player.id).(map[string]any)
	if location["access_node"] != "access-02" || location["login_id"] == previous["login_id"] {
		t.Fatalf("新接入绑定错误: %v", location)
	}
	// 主动注入旧 LoginID 的迟到断线，验证真实 Online 不会清理新绑定。
	if removed := accessOnlineRPC(t, routes["online"], onlinerpc.UnbindCommand, player.id, previous["login_id"]); removed != false {
		t.Fatalf("旧 LoginID 清理了新绑定: %v", removed)
	}
	accessNextSnapshot(t, current, snapshot.TableId)
	accessWaitCommitted(t, ctx, db, hit.HitId)

	// 客户端直接断开，再从第一接入登录；不增加自动重连或未知命中重试逻辑。
	_ = current.Close()
	reconnected, snapshot := accessLoginAndEnter(t, gates[0], player)
	if removed := accessOnlineRPC(t, routes["online"], onlinerpc.UnbindCommand, player.id, location["login_id"]); removed != false {
		t.Fatalf("断开连接的迟到清理删除了重连身份: %v", removed)
	}
	rebuilt := accessOnlineRPC(t, routes["online"], onlinerpc.LookupCommand, player.id).(map[string]any)
	if rebuilt["access_node"] != "access-01" || rebuilt["login_id"] == location["login_id"] {
		t.Fatalf("重连绑定错误: %v", rebuilt)
	}
	accessNextSnapshot(t, reconnected, snapshot.TableId)
	accessWaitCommitted(t, ctx, db, hit.HitId)
	var amount int64
	var version uint64
	if err := db.QueryRowContext(ctx, "SELECT amount, version FROM silver_balances WHERE user_id = ?", player.id).Scan(&amount, &version); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM settlement_operations WHERE operation_id = ?", hit.HitId).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || version != 5 || amount != initial-hit.Debit+hit.Credit {
		t.Fatalf("跨接入重复扣款或丢账: count=%d amount=%d version=%d hit=%v", count, amount, version, hit)
	}

	accessProcessResponse(t, reconnected, demopb.MsgId_C2S_LEAVE_TABLE, demopb.MsgId_S2C_ACTION_ACK, &demopb.LeaveTableRequest{}, &demopb.ActionAck{})
	t.Logf("同账号 access-01 → access-02 → access-01：旧连接关闭、迟到解绑被拒、新接入收到推送；验收核对原 HitID 仅一笔入账，余额 %d、版本 %d", amount, version)
	return hit.HitId
}

// verifyAccessProcessCrash 仅强停本用例启动的第一接入，验证存活接入和 Mole/Settlement 继续处理已有及新命中。
func verifyAccessProcessCrash(t *testing.T, ctx context.Context, routes map[string]string, gates []string,
	players []accessDemoPlayer, db *sql.DB, operationIDs *[]string, firstAccess *os.Process, oldHitID string) {
	t.Helper()
	before := make([]struct {
		amount  int64
		version uint64
	}, len(players))
	for index, player := range players {
		if err := db.QueryRowContext(ctx, "SELECT amount, version FROM silver_balances WHERE user_id = ?", player.id).
			Scan(&before[index].amount, &before[index].version); err != nil {
			t.Fatal(err)
		}
	}
	crashed, snapshot := accessLoginAndEnter(t, gates[0], &players[0])
	originalAttack, originalSeat := snapshot.TableId, snapshot.Seat
	previous := accessOnlineRPC(t, routes["online"], onlinerpc.LookupCommand, players[0].id).(map[string]any)
	peer, _ := accessLoginAndEnter(t, gates[1], &players[1])
	// 先完成内存命中响应，随后直接 SIGKILL，跳过 Agent 的 Leave/Unbind 清理。
	crashHit := accessHitTarget(t, crashed, snapshot, "before-access-crash")
	*operationIDs = append(*operationIDs, crashHit.HitId)
	if err := firstAccess.Kill(); err != nil {
		t.Fatal(err)
	}
	accessExpectClosed(t, crashed)
	stale := accessOnlineRPC(t, routes["online"], onlinerpc.LookupCommand, players[0].id).(map[string]any)
	if stale["login_id"] != previous["login_id"] || stale["access_node"] != "access-01" {
		t.Fatalf("骤停演练未保留待覆盖的旧目录: %v", stale)
	}

	// 存活接入上的玩家不重新登录，继续按原连接命中并完成真实入账。
	var fresh demopb.GetTableSnapshotResponse
	accessProcessResponse(t, peer, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}, &fresh)
	healthyHit := accessHitTarget(t, peer, fresh.Snapshot, "after-other-access-crash")
	*operationIDs = append(*operationIDs, healthyHit.HitId)
	accessWaitCommitted(t, ctx, db, healthyHit.HitId)

	recovered, snapshot := accessLoginAndEnter(t, gates[1], &players[0])
	if snapshot.TableId != originalAttack || snapshot.Seat != originalSeat {
		t.Fatalf("跨接入恢复未沿用原组和座位: attack=%s seat=%d snapshot=%v", originalAttack, originalSeat, snapshot)
	}
	location := accessOnlineRPC(t, routes["online"], onlinerpc.LookupCommand, players[0].id).(map[string]any)
	if location["access_node"] != "access-02" || location["login_id"] == previous["login_id"] {
		t.Fatalf("骤停后未覆盖旧位置: %v", location)
	}
	if removed := accessOnlineRPC(t, routes["online"], onlinerpc.UnbindCommand, players[0].id, previous["login_id"]); removed != false {
		t.Fatalf("骤停旧身份清理了恢复连接: %v", removed)
	}
	memberCount := 0
	for _, member := range snapshot.Players {
		if member.UserId == players[0].id {
			memberCount++
		}
	}
	if memberCount != 1 {
		t.Fatalf("骤停后重入重复占座: %v", snapshot)
	}
	accessNextSnapshot(t, recovered, snapshot.TableId)
	accessWaitCommitted(t, ctx, db, crashHit.HitId, oldHitID)

	// 恢复账号在原 Mole 组真正再敲一锤，验证新 LoginID 已可操作。
	accessProcessResponse(t, recovered, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT, &demopb.GetTableSnapshotRequest{}, &fresh)
	recoveredHit := accessHitTarget(t, recovered, fresh.Snapshot, "after-access-reconnect")
	*operationIDs = append(*operationIDs, recoveredHit.HitId)
	accessWaitCommitted(t, ctx, db, recoveredHit.HitId, crashHit.HitId, oldHitID)

	accessWaitCommitted(t, ctx, db, recoveredHit.HitId, healthyHit.HitId)

	for index, hits := range [][]*demopb.Hit{{crashHit, recoveredHit}, {healthyHit}} {
		var amount int64
		var version uint64
		if err := db.QueryRowContext(ctx, "SELECT amount, version FROM silver_balances WHERE user_id = ?", players[index].id).
			Scan(&amount, &version); err != nil {
			t.Fatal(err)
		}
		expected := before[index].amount
		for _, hit := range hits {
			expected += hit.Credit - hit.Debit
		}
		if amount != expected || version != before[index].version+uint64(len(hits)) {
			t.Fatalf("骤停账务差异: player=%d amount=%d version=%d hits=%v", index, amount, version, hits)
		}
		t.Logf("骤停核账：玩家 %d 的 %d 笔新命中均入账，余额 %d，版本 %d → %d", index+1, len(hits), amount, before[index].version, version)
	}
	for _, hitID := range []string{oldHitID, crashHit.HitId, healthyHit.HitId, recoveredHit.HitId} {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM settlement_operations WHERE operation_id = ?", hitID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("骤停丢账或重复: count=%d err=%v", count, err)
		}
	}
	for _, client := range []*accessClient{recovered, peer} {

		accessProcessResponse(t, client, demopb.MsgId_C2S_LEAVE_TABLE, demopb.MsgId_S2C_ACTION_ACK, &demopb.LeaveTableRequest{}, &demopb.ActionAck{})
	}
	t.Log("SIGKILL access-01：已有内存命中继续入账，access-02 原连接继续命中/入账；受影响账号重新登录后在原组和座位再次命中并入账，验收核对旧 HitID 无重复扣款")
}
