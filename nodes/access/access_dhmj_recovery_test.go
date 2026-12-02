package main

import (
	"bytes"
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

type dhmjOutageMode uint8

const (
	dhmjOutageNone dhmjOutageMode = iota
	dhmjOutageRejoin
	dhmjOutageAllOffline
)

// TestAccessDhmjSettlementOutageLiveMySQL 保护结算服中断期间重登与全员离线托管，两者均按原 OperationID 唯一入账。
func TestAccessDhmjSettlementOutageLiveMySQL(t *testing.T) {
	t.Run("停机期间重登", func(t *testing.T) {
		runAccessClientsLiveMySQL(t, 4, 1, "dhmj", dhmjOutageRejoin)
	})
	t.Run("全员离线托管结算", func(t *testing.T) {
		runAccessClientsLiveMySQL(t, 4, 1, "dhmj", dhmjOutageAllOffline)
	})
}

func joinDhmjProcessTable(t *testing.T, gate string, player accessDemoPlayer, resume, checkSwitch bool) (*accessClient, *demopb.TableSnapshot) {
	t.Helper()
	client := dialAccess(t, gate)
	var login demopb.LoginResponse
	accessLoginResponse(t, client, player.username, player.password, &login)
	if login.GetUserId() != player.id {
		t.Fatalf("登录身份错误：%d", login.GetUserId())
	}
	if resume && login.GetResumeGame() != "dhmj" {
		t.Fatalf("原麻将局仍在，重登未提示恢复：%v", &login)
	}
	if checkSwitch {
		rejected := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"})
		if rejected.GetMsgId() != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
			t.Fatalf("换连接后绕过麻将占用进入地鼠：%v", rejected)
		}
	}
	var enter demopb.EnterTableResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, &demopb.EnterTableRequest{Game: "dhmj", ResumeOnly: resume}, &enter)
	if enter.GetSnapshot().GetDhmj() == nil {
		t.Fatal("进桌回执缺少快照")
	}
	return client, enter.GetSnapshot()
}

func dhmjProcessSnapshot(t *testing.T, client *accessClient) *demopb.TableSnapshot {
	t.Helper()
	var response demopb.GetTableSnapshotResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_GET_TABLE_SNAPSHOT, demopb.MsgId_S2C_GET_TABLE_SNAPSHOT,
		&demopb.GetTableSnapshotRequest{}, &response)
	if response.GetSnapshot().GetDhmj() == nil {
		t.Fatal("麻将回执缺少快照")
	}
	return response.GetSnapshot()
}

func dhmjProcessAction(t *testing.T, client *accessClient, id demopb.MsgId, request proto.Message) {
	t.Helper()
	accessProcessResponse(t, client, id, demopb.MsgId_S2C_ACTION_ACK, request, &demopb.ActionAck{})
}

func finishDhmjWithSettlementOffline(t *testing.T, ctx context.Context, seats [4]*accessClient) *demopb.TableSnapshot {
	t.Helper()
	for ctx.Err() == nil {
		view := dhmjProcessSnapshot(t, seats[0])
		if view.GetPhase() == "finished" {
			return view
		}
		if view.GetDhmj().GetOperationPhase() == "respond" {
			for _, client := range seats {
				current := dhmjProcessSnapshot(t, client)
				if current.GetDhmj().GetWindowId() != view.GetDhmj().GetWindowId() || current.GetDhmj().GetOperationPhase() != "respond" {
					break
				}
				if len(current.GetDhmj().GetOffers()) == 0 {
					continue
				}
				action := int64(7) // 其余选项一律过，保留胡牌作为正常终局。
				for _, offer := range current.GetDhmj().GetOffers() {
					if offer == 6 {
						action = offer
					}
				}
				dhmjProcessAction(t, client, demopb.MsgId_C2S_DHMJ_RESPOND, &demopb.DhmjRespondRequest{WindowId: current.GetDhmj().GetWindowId(), Action: action})
			}
			continue
		}
		active := view.GetDhmj().GetActiveSeat()
		if active < 0 || active >= int64(len(seats)) {
			t.Fatal("无效的麻将活动座位", active)
		}
		seat := seats[active]
		own := dhmjProcessSnapshot(t, seat)
		switch {
		case own.GetDhmj().GetCanSelfWin():
			dhmjProcessAction(t, seat, demopb.MsgId_C2S_DHMJ_SELF_WIN, &demopb.DhmjSelfWinRequest{Turn: own.GetDhmj().GetTurn()})
		case own.GetDhmj().GetSelfAction():
			dhmjProcessAction(t, seat, demopb.MsgId_C2S_DHMJ_PASS_SELF, &demopb.DhmjPassSelfRequest{Turn: own.GetDhmj().GetTurn()})
		case own.GetDhmj().GetCanDiscard():
			var tile int64
			for _, card := range own.GetDhmj().GetHand() {
				if card > 0 && card < 0x41 {
					tile = card
					break
				}
			}
			if tile == 0 {
				t.Fatal("可出牌时没有普通牌")
			}
			dhmjProcessAction(t, seat, demopb.MsgId_C2S_DHMJ_DISCARD, &demopb.DhmjDiscardRequest{Turn: own.GetDhmj().GetTurn(), Tile: tile})
		default:
			t.Fatalf("无法推进麻将轮次：%s turn=%d", own.GetDhmj().GetOperationPhase(), own.GetDhmj().GetTurn())
		}
	}
	t.Fatal("等待麻将终局超时")
	return nil
}

func verifyDhmjSettlementOutage(t *testing.T, ctx context.Context, gate string, players []accessDemoPlayer, db *sql.DB,
	ids *[]string, settlement accessNodeProcess, redisAddress string, mode dhmjOutageMode) {
	t.Helper()
	var seats [4]*accessClient
	var members [4]accessDemoPlayer
	var table string
	for i, player := range players {
		client, view := joinDhmjProcessTable(t, gate, player, false, false)
		if i == 0 {
			table = view.GetTableId()
		}
		seat := view.GetSeat()
		if table == "" || view.GetTableId() != table || seat < 0 || seat >= int64(len(seats)) || seats[seat] != nil {
			t.Fatalf("四人未正确入桌：%v", view)
		}
		seats[seat] = client
		members[seat] = player
		dhmjProcessAction(t, client, demopb.MsgId_C2S_READY_TABLE, &demopb.ReadyTableRequest{})
	}
	if mode == dhmjOutageRejoin {
		old := seats[0]
		before := dhmjProcessSnapshot(t, old)
		current, restored := joinDhmjProcessTable(t, gate, members[0], true, true)
		if restored.GetTableId() != table || restored.GetPhase() != "playing" || restored.GetSeat() != 0 ||
			!slices.Equal(restored.GetDhmj().GetHand(), before.GetDhmj().GetHand()) || restored.GetDhmj().GetTrustees()[0] {
			t.Fatalf("换连接未恢复局中原座和本人手牌：%v", restored)
		}
		accessExpectClosed(t, old)
		seats[0] = current
	}
	if err := settlement.process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitAccessProcessListenerClosed(t, settlement.address)
	var finished *demopb.TableSnapshot
	if mode == dhmjOutageAllOffline {
		view := dhmjProcessSnapshot(t, seats[0])
		if view.GetPhase() != "playing" {
			t.Fatalf("全员断开前牌局未开始：%v", view)
		}
		for _, client := range seats {
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		finished = finishDhmjWithSettlementOffline(t, ctx, seats)
		if finished.GetDhmj().GetRoundEnd() == nil {
			t.Fatal("结算服停机影响了麻将裁决")
		}
	}

	var originalID string
	deadline := time.Now().Add(5 * time.Second)
	pollInterval := 20 * time.Millisecond
	if mode == dhmjOutageAllOffline {
		deadline = time.Now().Add(time.Minute)
		pollInterval = 250 * time.Millisecond
	}
	for originalID == "" {
		originalID = string(accessProcessRedis(t, ctx, redisAddress, "HKEYS", accessRedisKey))
		if originalID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("结算服离线时未保存原请求")
		}
		time.Sleep(pollInterval)
	}
	if count := accessProcessRedis(t, ctx, redisAddress, "HLEN", accessRedisKey); string(count) != "1" {
		t.Fatalf("预期只有一笔麻将待结算，实际 %s", count)
	}
	*ids = append(*ids, originalID)
	saved := accessProcessRedis(t, ctx, redisAddress, "HGET", accessRedisKey, originalID)
	var operations int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM settlement_operations WHERE operation_id=?", originalID).Scan(&operations); err != nil || operations != 0 {
		t.Fatalf("结算服离线时已有账务记录：%d %v", operations, err)
	}

	if mode == dhmjOutageRejoin {
		// 同一账号换连接。停机期间只恢复牌桌、终局和待确认状态。
		const seat = 0
		if err := seats[seat].Close(); err != nil {
			t.Fatal(err)
		}
		rejoined, restored := joinDhmjProcessTable(t, gate, members[seat], true, true)
		seats[seat] = rejoined
		if restored.GetTableId() != table || restored.GetSeat() != seat || !proto.Equal(finished.GetDhmj().GetRoundEnd(), restored.GetDhmj().GetRoundEnd()) ||
			restored.GetDhmj().GetSettlement().GetStatus() != "pending" || restored.GetDhmj().GetSettlement().GetOperationId() != originalID {
			t.Fatalf("重登没有恢复原局待结算：%v", restored)
		}
	}
	if again := accessProcessRedis(t, ctx, redisAddress, "HGET", accessRedisKey, originalID); !bytes.Equal(saved, again) || len(saved) == 0 {
		t.Fatal("恢复前的原结算请求丢失或变化")
	}

	startAccessProcess(t, settlement.binary, []string{"-config", settlement.config}, settlement.address)
	accessWaitCommitted(t, ctx, db, originalID)
	deadline = time.Now().Add(5 * time.Second)
	for string(accessProcessRedis(t, ctx, redisAddress, "HLEN", accessRedisKey)) != "0" {
		if time.Now().After(deadline) {
			t.Fatal("确认入账后 Redis 待记录未清理")
		}
		time.Sleep(20 * time.Millisecond)
	}
	receipts := make(map[uint64]*demopb.DhmjSettlement, len(players))
	for seat, client := range seats {
		if mode == dhmjOutageAllOffline {
			rejoined, restored := joinDhmjProcessTable(t, gate, members[seat], true, false)
			seats[seat] = rejoined
			item := restored.GetDhmj().GetSettlement()
			if restored.GetTableId() != table || restored.GetSeat() != int64(seat) || restored.GetPhase() != "finished" ||
				restored.GetDhmj().GetRoundEnd() == nil || item.GetOperationId() != originalID || item.GetStatus() != "committed" ||
				item.GetUserId() != members[seat].id {
				t.Fatalf("全员离线入账后未恢复原桌和本人结果：%v", restored)
			}
			if seat == 0 && (len(restored.GetDhmj().GetTrustees()) != len(seats) || slices.Contains(restored.GetDhmj().GetTrustees(), false)) {
				t.Fatalf("终局缺少四人托管状态：%v", restored.GetDhmj().GetTrustees())
			}
			receipts[item.GetUserId()] = item
			continue
		}
		for {
			envelope := readAccessEnvelope(t, client)
			if envelope.MsgId != uint32(demopb.MsgId_S2C_DHMJ_SETTLEMENT_PUSH) {
				continue
			}
			var push demopb.DhmjSettlementPush
			if err := proto.Unmarshal(envelope.Payload, &push); err != nil {
				t.Fatal(err)
			}
			item := push.GetSettlement()
			if push.GetTableId() != table || item.GetOperationId() != originalID || item.GetStatus() != "committed" || item.GetUserId() != members[seat].id {
				t.Fatalf("回执错桌、换身份或重复：%v", &push)
			}
			receipts[item.GetUserId()] = item
			break
		}
	}
	var paid, received, fee int64
	for _, player := range players {
		item := receipts[player.id]
		var balance int64
		var version uint64
		err := db.QueryRowContext(ctx, "SELECT amount, version FROM silver_balances WHERE user_id=?", player.id).Scan(&balance, &version)
		if item == nil || err != nil || item.GetBalance() != balance || item.GetVersion() != version || version != 2 ||
			item.GetFee() != 50 || balance != 10000-item.GetFee()-item.GetPaid()+item.GetReceived() {
			t.Fatalf("用户 %d 结算未单次入账：%v wallet=%d/%d err=%v", player.id, item, balance, version, err)
		}
		paid, received, fee = paid+item.GetPaid(), received+item.GetReceived(), fee+item.GetFee()
	}
	var recordedDebit, recordedCredit int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(debit),0), COALESCE(SUM(credit),0) FROM settlement_operations WHERE operation_id=?", originalID).
		Scan(&operations, &recordedDebit, &recordedCredit)
	if err != nil || operations != 1 || paid != received || recordedDebit != paid+fee || recordedCredit != received {
		t.Fatalf("原操作入账不唯一或实际扣返不符：%d %d/%d %v", operations, recordedDebit, recordedCredit, err)
	}
	for _, client := range seats {
		dhmjProcessAction(t, client, demopb.MsgId_C2S_LEAVE_TABLE, &demopb.LeaveTableRequest{})
	}
	if mode == dhmjOutageRejoin {
		var enter demopb.EnterTableResponse
		accessProcessResponse(t, seats[0], demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}, &enter)
		if enter.GetSnapshot().GetMole() == nil {
			t.Fatal("确认麻将已离桌后不能切到地鼠")
		}
		dhmjProcessAction(t, seats[0], demopb.MsgId_C2S_LEAVE_TABLE, &demopb.LeaveTableRequest{})
	}
}
