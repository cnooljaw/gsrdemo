package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

// TestOnlineRoomSwitchKeepsExistingClaims 保护滚服后原占用仍留在旧节点，同游戏的另一间房独立接客。
func TestOnlineRoomSwitchKeepsExistingClaims(t *testing.T) {
	const game, room, oldNode, newNode = "landlord", "1001", "landlord-01", "landlord-02"
	const otherRoom, otherNode, otherInstance = "1002", "landlord-04", "other"
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:rooms"}
	openTestRoom(t, newOnlineService(store), game, otherRoom, otherNode, otherInstance)
	address, _ := startClusterFixture(t, "online", NewMain("online", store, map[string]string{game: room}, roomAdminConfig{}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const getRoom, switchRoom, claimRoom = onlinerpc.GetRoomNodeCommand, onlinerpc.SwitchReadyRoomNodeCommand, onlinerpc.ClaimRoomGameCommand
	oldClaim := map[string]any{"game": game, "room_id": room, "game_node": oldNode, "instance_id": "old", "claim_id": "claim-1"}
	newClaim := map[string]any{"game": game, "room_id": room, "game_node": newNode, "instance_id": "new", "claim_id": "claim-2"}
	if err := runOnlineAccess(ctx, address, "access-01", t.TempDir(), func(self gsr.ServiceContext) error {
		check := expectOnlineCall
		otherRollout, err := callOnline(self, onlinerpc.GetRoomRolloutCommand, game, otherRoom)
		if err != nil || otherRollout == nil {
			return fmt.Errorf("未读到第二间房的开房记录: %v %v", otherRollout, err)
		}
		if err := check(self, getRoom, nil, game, room); err != nil {
			return err
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), oldNode, room, "old", ""); err != nil {
			return err
		}
		if err := check(self, switchRoom, uint64(1), game, room, oldNode, "old", uint64(0), "test"); err != nil {
			return err
		}
		if err := check(self, onlinerpc.BindCommand, nil, uint64(1), "login-1", "access-01", "agent-1"); err != nil {
			return err
		}
		if err := check(self, claimRoom, oldClaim, uint64(1), "login-1", game, "", "claim-1"); err != nil {
			return err
		}
		if _, err := callOnline(self, switchRoom, game, room, newNode, "new", uint64(1), "test"); !errors.Is(err, errGameNodeUnavailable) {
			return fmt.Errorf("未就绪节点接管了房间: %v", err)
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), newNode, room, "new", ""); err != nil {
			return err
		}
		if _, err := callOnline(self, switchRoom, "other-game", room, newNode, "new", uint64(0), "test"); !errors.Is(err, errRoomGameMismatch) {
			return fmt.Errorf("另一游戏可以使用已开房号: %v", err)
		}
		if _, err := callOnline(self, getRoom, "other-game", room); !errors.Is(err, errRoomGameMismatch) {
			return fmt.Errorf("另一游戏可以读取该房间分配: %v", err)
		}
		if err := check(self, switchRoom, uint64(2), game, room, newNode, "new", uint64(1), "test"); err != nil {
			return err
		}
		wantRoom := map[string]any{
			"game_node": newNode, "revision": uint64(2), "previous_node": oldNode, "previous_instance_id": "old",
		}
		if err := check(self, getRoom, wantRoom, game, room); err != nil {
			return err
		}
		if err := check(self, onlinerpc.GetRoomRolloutCommand, otherRollout, game, otherRoom); err != nil {
			return fmt.Errorf("切换改动了同游戏另一间房: %w", err)
		}
		if err := check(self, onlinerpc.BindCommand, wantLocation("login-1", "access-01", "agent-1"), uint64(1), "login-3", "access-01", "agent-3"); err != nil {
			return err
		}
		if err := check(self, onlinerpc.GetGameCommand, oldClaim, uint64(1), "login-3"); err != nil {
			return err
		}
		if err := check(self, claimRoom, oldClaim, uint64(1), "login-3", game, room, "retry"); err != nil {
			return err
		}
		if err := check(self, claimRoom, oldClaim, uint64(1), "login-3", game, otherRoom, "another-room"); err != nil {
			return fmt.Errorf("跨房申请没有沿用原占用: %w", err)
		}
		if err := check(self, claimRoom, oldClaim, uint64(1), "login-3", "other-game", "", "retry"); err != nil {
			return err
		}
		if err := check(self, onlinerpc.BindCommand, nil, uint64(2), "login-2", "access-01", "agent-2"); err != nil {
			return err
		}
		if _, err := callOnline(self, claimRoom, uint64(2), "login-2", "other-game", "", "unavailable"); !errors.Is(err, errRoomUnavailable) {
			return fmt.Errorf("没有默认房间仍创建了占用: %v", err)
		}
		if _, err := callOnline(self, claimRoom, uint64(2), "login-2", "other-game", room, "wrong-room"); !errors.Is(err, errRoomUnavailable) {
			return fmt.Errorf("另一游戏可以申请该房间的占用: %v", err)
		}
		if err := check(self, claimRoom, newClaim, uint64(2), "login-2", game, room, "claim-2"); err != nil {
			return err
		}
		if _, err := callOnline(self, switchRoom, game, room, oldNode, "old", uint64(2), "test"); !errors.Is(err, errRoomDrainPending) {
			return fmt.Errorf("当前旧节点未排空却允许再次切换或返回错误状态: %v", err)
		}
		if _, err := callOnline(self, switchRoom, game, room, newNode, "new", uint64(1), "test"); !errors.Is(err, errRoomRouteChanged) {
			return fmt.Errorf("迟到的滚服请求覆盖了当前路由: %v", err)
		}
		if err := check(self, onlinerpc.ReleaseGameCommand, false, uint64(2), game, oldNode, "claim-2"); err != nil {
			return err
		}
		if err := check(self, onlinerpc.ReleaseGameCommand, true, uint64(2), game, newNode, "claim-2"); err != nil {
			return err
		}
		otherClaim := map[string]any{
			"game": game, "room_id": otherRoom, "game_node": otherNode, "instance_id": otherInstance, "claim_id": "claim-3",
		}
		if err := check(self, claimRoom, otherClaim, uint64(2), "login-2", game, otherRoom, "claim-3"); err != nil {
			return err
		}
		const otherNextNode, otherNextInstance = "landlord-05", "other-next"
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), otherNextNode, otherRoom, otherNextInstance, ""); err != nil {
			return err
		}
		if err := check(self, switchRoom, uint64(2), game, otherRoom, otherNextNode, otherNextInstance, uint64(1), "test"); err != nil {
			return fmt.Errorf("第一间房仍在排空时，第二间房不能独立切换: %w", err)
		}
		return check(self, getRoom, wantRoom, game, room)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRoomSwitchWaitsForPreviousDrain 保护排空期间的切换记录和运维状态，排空确认、租约到期或换代后可继续滚服。
func TestRoomSwitchWaitsForPreviousDrain(t *testing.T) {
	const game, room = "landlord", "1001"
	const oldNode, currentNode, nextNode = "landlord-01", "landlord-02", "landlord-03"
	client := startClaimRedis(t)
	for _, reason := range []string{"confirmed", "expired", "replaced"} {
		t.Run(reason, func(t *testing.T) {
			store := gameClaimStore{client: client, prefix: "test:drain:" + reason}
			service := newOnlineService(store)
			openTestRoom(t, service, game, room, oldNode, "old")
			for node, instance := range map[string]string{currentNode: "current", nextNode: "next"} {
				if _, err := service.handleStartGameNode(nil, node, room, instance, ""); err != nil {
					t.Fatal(err)
				}
			}
			revision, err := service.handleSwitchReadyRoomNode(nil, game, room, currentNode, "current", 1, "first")
			if err != nil || revision != 2 {
				t.Fatalf("首次切换失败: %d %v", revision, err)
			}
			before, err := service.handleGetRoomRollout(nil, game, room)
			if err != nil || before == nil || before.(map[string]any)["previous_lease_active"] != true {
				t.Fatalf("首次切换未报告待排空实例持有租约: %v %v", before, err)
			}
			if _, err := service.handleSwitchReadyRoomNode(nil, game, room, nextNode, "next", revision, "second"); !errors.Is(err, errRoomDrainPending) {
				t.Fatalf("原实例未排空仍能切换: %v", err)
			}
			if got, err := service.handleSwitchReadyRoomNode(nil, game, room, currentNode, "current", revision, "repeat"); err != nil || got != revision {
				t.Fatalf("重复指定接客节点应保留当前分配: %d %v", got, err)
			}
			after, err := service.handleGetRoomRollout(nil, game, room)
			if err != nil || after == nil || !maps.Equal(before.(map[string]any), after.(map[string]any)) {
				t.Fatalf("被拒的切换修改了房间分配或记录: %v → %v, %v", before, after, err)
			}
			switch reason {
			case "confirmed":
				if _, err := service.handleConfirmRoomDrain(nil, game, room, oldNode, "old", revision); err != nil {
					t.Fatal(err)
				}
			case "expired":
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if expired, err := client.PExpireAt(ctx, store.prefix+":lease:"+oldNode, time.Unix(1, 0)).Result(); !expired || err != nil {
					t.Fatalf("模拟旧实例租约到期失败: %v %v", expired, err)
				}
			case "replaced":
				if remaining, err := service.handleStartGameNode(nil, oldNode, room, "replacement", "old"); remaining <= 0 || err != nil {
					t.Fatalf("同节点换代失败: %d %v", remaining, err)
				}
			}
			status, err := service.handleGetRoomRollout(nil, game, room)
			if err != nil || status == nil {
				t.Fatalf("未读到排空状态: %v %v", status, err)
			}
			rollout := status.(map[string]any)
			if reason == "confirmed" {
				if rollout["drained_at_ms"] == nil || rollout["previous_lease_active"] != nil {
					t.Fatalf("排空确认后应返回完成时间: %v", rollout)
				}
			} else if rollout["previous_lease_active"] != false || rollout["drained_at_ms"] != nil {
				t.Fatalf("旧实例失效应解除等待并保留排空未确认: %v", rollout)
			}
			if got, err := service.handleSwitchReadyRoomNode(nil, game, room, nextNode, "next", revision, "second"); err != nil || got != revision+1 {
				t.Fatalf("上一轮解除限制后仍无法切换: %d %v", got, err)
			}
		})
	}
}

// TestStandbyGameNodeDetectsDrainAfterMissedAssignment 保护错过接客分配的旧实例能排空，同名新实例继续待命。
func TestStandbyGameNodeDetectsDrainAfterMissedAssignment(t *testing.T) {
	const game, room, oldNode, currentNode = "landlord", "1001", "landlord-01", "landlord-02"
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:missed-assignment"}
	service := newOnlineService(store)
	openTestRoom(t, service, game, room, oldNode, "old")
	if _, err := service.handleStartGameNode(nil, currentNode, room, "current", ""); err != nil {
		t.Fatal(err)
	}
	revision, err := service.handleSwitchReadyRoomNode(nil, game, room, currentNode, "current", 1, "test")
	if err != nil || revision != 2 {
		t.Fatalf("切换失败: %d %v", revision, err)
	}
	address, _ := startOnline(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := runOnlineAccess(ctx, address, "admin", t.TempDir(), func(self gsr.ServiceContext) error {
		old := gamenode.Room{Game: game, ID: room, Node: oldNode, Instance: "old", Mode: gamenode.Standby}
		replacement := old
		replacement.Instance = "replacement"
		if err := replacement.Refresh(self, time.Second); err != nil {
			return err
		}
		if replacement.Mode != gamenode.Standby || replacement.DrainRevision != 0 {
			return fmt.Errorf("同名新实例误领了旧排空任务: %+v", replacement)
		}
		if err := old.Refresh(self, time.Second); err != nil {
			return err
		}
		if old.Mode != gamenode.Draining || old.DrainRevision != revision {
			return fmt.Errorf("错过接客分配的原实例未进入排空: %+v", old)
		}
		confirmed, err := gamenode.ConfirmRoomDrain(self, time.Second, game, room, old.Node, old.Instance, revision)
		if err != nil || confirmed <= 0 {
			return fmt.Errorf("原实例排空未获确认: %d %v", confirmed, err)
		}
		return expectOnlineCall(self, onlinerpc.GetRoomNodeCommand,
			map[string]any{"game_node": currentNode, "revision": revision}, game, room)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestRoomClaimRequiresActiveRoute 保护未配置或租约已到期的房间不会产生新的账号占用。
func TestRoomClaimRequiresActiveRoute(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:inactive-room"}
	service := newOnlineService(store)
	const game, room, node = "landlord", "1001", "landlord-01"
	const userID = uint64(7)
	service.defaultRooms = map[string]string{game: room}
	if _, err := service.handleBind(nil, userID, "login", "access-01", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.handleClaimRoomGame(nil, userID, "login", game, room, "claim"); !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("无配置时未拒绝申请: %v", err)
	}
	if _, err := service.handleStartGameNode(nil, node, room, "instance", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := service.handleSwitchReadyRoomNode(nil, game, room, node, "instance", 0, "test"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if expired, err := store.client.PExpireAt(ctx, store.prefix+":lease:"+node, time.Unix(1, 0)).Result(); !expired || err != nil {
		t.Fatalf("模拟租约到期失败: %v %v", expired, err)
	}
	if _, err := service.handleClaimRoomGame(nil, userID, "login", game, "", "claim"); !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("默认房间的接客节点租约到期后未拒绝申请: %v", err)
	}
	if claim, err := service.handleGetGame(nil, userID, "login"); claim != nil || err != nil {
		t.Fatalf("拒绝申请却留下占用: %v %v", claim, err)
	}
}

// TestRoomRolloutRequiresPrecheckedInstance 保护目标换代时拒绝旧预检，切换后节点重启仍能读取准确的切换记录。
func TestRoomRolloutRequiresPrecheckedInstance(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:rollout"}
	address, stop := startOnline(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const game, room = "dhmj", "1001"
	const oldNode, newNode = "dhmj-01", "dhmj-02"
	if err := runOnlineAccess(ctx, address, "admin", t.TempDir(), func(self gsr.ServiceContext) error {
		check := expectOnlineCall
		if err := check(self, onlinerpc.GetRoomRolloutCommand, nil, game, room); err != nil {
			return err
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), oldNode, room, "old-instance", ""); err != nil {
			return err
		}
		if err := check(self, onlinerpc.SwitchReadyRoomNodeCommand, uint64(1), game, room, oldNode, "old-instance", uint64(0), "test"); err != nil {
			return err
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), newNode, room, "candidate-1", ""); err != nil {
			return err
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), newNode, room, "candidate-2", "candidate-1"); err != nil {
			return err
		}
		if _, err := callOnline(self, onlinerpc.SwitchReadyRoomNodeCommand, game, room, newNode, "candidate-1", uint64(1), "operator"); !errors.Is(err, errRoomTargetChanged) {
			return fmt.Errorf("目标换代后仍使用旧预检切换: %v", err)
		}
		if err := check(self, onlinerpc.GetRoomNodeCommand, map[string]any{"game_node": oldNode, "revision": uint64(1)}, game, room); err != nil {
			return err
		}
		if expired, err := store.client.PExpireAt(ctx, store.prefix+":lease:"+oldNode, time.Unix(1, 0)).Result(); !expired || err != nil {
			return fmt.Errorf("模拟原节点租约到期失败: %v %v", expired, err)
		}
		if err := check(self, onlinerpc.SwitchReadyRoomNodeCommand, uint64(2), game, room, newNode, "candidate-2", uint64(1), "operator"); err != nil {
			return err
		}
		if _, err := callOnline(self, onlinerpc.SwitchReadyRoomNodeCommand, game, room, oldNode, "old-instance", uint64(1), "late-operator"); !errors.Is(err, errRoomRouteChanged) {
			return fmt.Errorf("旧页面的操作覆盖了最新分配: %v", err)
		}
		return check(self, onlinerpc.SwitchReadyRoomNodeCommand, uint64(2), game, room, newNode, "candidate-2", uint64(2), "repeat")
	}); err != nil {
		t.Fatal(err)
	}

	stop()
	address, _ = startOnline(t, store)
	if err := runOnlineAccess(ctx, address, "admin", t.TempDir(), func(self gsr.ServiceContext) error {
		value, err := callOnline(self, onlinerpc.GetRoomRolloutCommand, game, room)
		if err != nil {
			return err
		}
		record, _ := value.(map[string]any)
		switchedAt, _ := record["switched_at_ms"].(int64)
		if record["previous_node"] != oldNode || record["previous_instance_id"] != "old-instance" ||
			record["game_node"] != newNode || record["instance_id"] != "candidate-2" || record["operator"] != "operator" ||
			record["revision"] != uint64(2) || switchedAt <= 0 {
			return fmt.Errorf("切换记录不完整或重复操作改写了记录: %v", record)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestGameNodeServesOnlyItsRoom 保护开房失败时保留原房间分配，并拒绝通过错误分配创建占用。
func TestGameNodeServesOnlyItsRoom(t *testing.T) {
	const game, node, instance, room, otherRoom = "landlord", "landlord-02", "instance", "1001", "1002"
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:node-room"}
	service := newOnlineService(store)
	openTestRoom(t, service, game, room, node, instance)
	if _, err := service.handleSwitchReadyRoomNode(nil, game, otherRoom, node, instance, 0, "test"); !errors.Is(err, errGameNodeRoomMismatch) {
		t.Fatalf("给另一房间分配该节点应返回房号冲突: %v", err)
	}
	if route, err := service.handleGetRoomNode(nil, game, otherRoom); route != nil || err != nil {
		t.Fatalf("失败的开房写入了第二个房间: %v %v", route, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := store.client.HSet(ctx, store.roomKey(otherRoom), "game", game, "node", node, "revision", 1).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.claimRoom(ctx, 1, game, otherRoom, "other"); !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("错误房间分配产生了新占用: %v", err)
	}
	if err := store.client.Set(ctx, store.key(1), game+" "+node+" wrong "+instance+" "+otherRoom, 0).Err(); err != nil {
		t.Fatal(err)
	}
	if claim, err := store.get(ctx, 1); err != nil || claim != (gameClaim{}) {
		t.Fatalf("房号不符的原占用仍然有效: %+v %v", claim, err)
	}
	if claim, err := store.claimRoom(ctx, 1, game, room, "correct"); err != nil || claim.room != room || claim.instance != instance {
		t.Fatalf("原房间分配受到影响: %+v %v", claim, err)
	}
}

// TestRoomDrainConfirmationSurvivesRestart 保护排空完成只由本次切换的原进程确认，确认回执丢失后可以安全重试。
func TestRoomDrainConfirmationSurvivesRestart(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:drain"}
	service := newOnlineService(store)
	const game, room = "landlord", "1001"
	for _, node := range []string{"old", "new"} {
		if _, err := service.handleStartGameNode(nil, node, room, node+"-1", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.handleSwitchReadyRoomNode(nil, game, room, "old", "old-1", 0, "test"); err != nil {
		t.Fatal(err)
	}
	revision, err := service.handleSwitchReadyRoomNode(nil, game, room, "new", "new-1", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.handleConfirmRoomDrain(nil, game, room, "old", "old-1", 1); !errors.Is(err, errRoomRouteChanged) {
		t.Fatalf("旧修订号确认了排空: %v", err)
	}
	if _, err := service.handleConfirmRoomDrain(nil, game, room, "new", "new-1", revision); !errors.Is(err, errRoomDrainSourceChanged) {
		t.Fatalf("新节点代替旧节点确认了排空: %v", err)
	}
	if _, err := service.handleConfirmRoomDrain(nil, "mole", room, "old", "old-1", revision); !errors.Is(err, errRoomGameMismatch) {
		t.Fatalf("另一游戏确认了该房间排空: %v", err)
	}
	confirmed, err := service.handleConfirmRoomDrain(nil, game, room, "old", "old-1", revision)
	if err != nil || confirmed <= 0 {
		t.Fatalf("原节点无法确认排空: %d %v", confirmed, err)
	}
	const unconfirmedRoom, unconfirmedOld, unconfirmedNew = "1002", "unconfirmed-old", "unconfirmed-new"
	openTestRoom(t, service, game, unconfirmedRoom, unconfirmedOld, "old-2")
	if _, err := service.handleStartGameNode(nil, unconfirmedNew, unconfirmedRoom, "new-2", ""); err != nil {
		t.Fatal(err)
	}
	unconfirmedRevision, err := service.handleSwitchReadyRoomNode(nil, game, unconfirmedRoom, unconfirmedNew, "new-2", 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := store.client.Del(ctx, store.prefix+":lease:old", store.prefix+":lease:"+unconfirmedOld).Err(); err != nil {
		t.Fatal(err)
	}
	service = newOnlineService(store)
	if _, err := service.handleConfirmRoomDrain(nil, game, unconfirmedRoom, unconfirmedOld, "old-2", unconfirmedRevision); !errors.Is(err, errGameNodeUnavailable) {
		t.Fatalf("已失效的旧实例首次标记了排空完成: %v", err)
	}
	if got, err := service.handleConfirmRoomDrain(nil, game, room, "old", "old-1", revision); err != nil || got != confirmed {
		t.Fatalf("退出后重复确认应返回原时间: %d %v", got, err)
	}
	if value, err := service.handleGetRoomRollout(nil, game, room); err != nil || value.(map[string]any)["drained_at_ms"] != confirmed {
		t.Fatalf("重启后未读到排空完成时间: %v %v", value, err)
	}
}
