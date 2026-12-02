package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

// TestOnlineRoomSwitchKeepsExistingClaims 保护同一房间滚服时旧玩家留在原节点，新占用分给新节点。
func TestOnlineRoomSwitchKeepsExistingClaims(t *testing.T) {
	store := gameClaimStore{client: startClaimRedis(t), prefix: "test:rooms"}
	address, _ := startOnline(t, store)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const getRoom, switchRoom, claimRoom = onlinerpc.GetRoomNodeCommand, onlinerpc.SwitchRoomNodeCommand, onlinerpc.ClaimRoomGameCommand
	const game, room, oldNode, newNode = "landlord", "1001", "landlord-01", "landlord-02"
	oldClaim := map[string]any{"game": game, "room_id": room, "game_node": oldNode, "instance_id": "old", "claim_id": "claim-1"}
	newClaim := map[string]any{"game": game, "room_id": room, "game_node": newNode, "instance_id": "new", "claim_id": "claim-2"}
	if err := runOnlineAccess(ctx, address, "access-01", t.TempDir(), func(self gsr.ServiceContext) error {
		check := expectOnlineCall
		if err := check(self, getRoom, nil, game, room); err != nil {
			return err
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), oldNode, "old", ""); err != nil {
			return err
		}
		if err := check(self, switchRoom, uint64(1), game, room, oldNode, uint64(0)); err != nil {
			return err
		}
		if err := check(self, onlinerpc.BindCommand, nil, uint64(1), "login-1", "access-01", "agent-1"); err != nil {
			return err
		}
		if err := check(self, claimRoom, oldClaim, uint64(1), "login-1", game, room, "claim-1"); err != nil {
			return err
		}
		if _, err := callOnline(self, switchRoom, game, room, newNode, uint64(1)); !errors.Is(err, errGameNodeUnavailable) {
			return fmt.Errorf("未就绪节点接管了房间: %v", err)
		}
		if err := check(self, onlinerpc.StartGameNodeCommand, int64(30000), newNode, "new", ""); err != nil {
			return err
		}
		if err := check(self, switchRoom, uint64(2), game, room, newNode, uint64(1)); err != nil {
			return err
		}
		wantRoom := map[string]any{"game_node": newNode, "revision": uint64(2)}
		if err := check(self, getRoom, wantRoom, game, room); err != nil {
			return err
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
		if err := check(self, onlinerpc.BindCommand, nil, uint64(2), "login-2", "access-01", "agent-2"); err != nil {
			return err
		}
		if err := check(self, claimRoom, newClaim, uint64(2), "login-2", game, room, "claim-2"); err != nil {
			return err
		}
		if err := check(self, switchRoom, uint64(3), game, room, oldNode, uint64(2)); err != nil {
			return err
		}
		if _, err := callOnline(self, switchRoom, game, room, newNode, uint64(1)); !errors.Is(err, errRoomRouteChanged) {
			return fmt.Errorf("迟到的滚服请求覆盖了当前路由: %v", err)
		}
		if err := check(self, onlinerpc.ReleaseGameCommand, false, uint64(2), game, oldNode, "claim-2"); err != nil {
			return err
		}
		return check(self, onlinerpc.ReleaseGameCommand, true, uint64(2), game, newNode, "claim-2")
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
	if _, err := service.handleBind(nil, userID, "login", "access-01", "agent"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.handleClaimRoomGame(nil, userID, "login", game, room, "claim"); !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("无配置时未拒绝申请: %v", err)
	}
	if _, err := service.handleStartGameNode(nil, node, "instance", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := service.handleSwitchRoomNode(nil, game, room, node, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if expired, err := store.client.PExpireAt(ctx, store.prefix+":lease:"+node, time.Unix(1, 0)).Result(); !expired || err != nil {
		t.Fatalf("模拟租约到期失败: %v %v", expired, err)
	}
	if _, err := service.handleClaimRoomGame(nil, userID, "login", game, room, "claim"); !errors.Is(err, errRoomUnavailable) {
		t.Fatalf("租约到期后未拒绝申请: %v", err)
	}
	if claim, err := service.handleGetGame(nil, userID, "login"); claim != nil || err != nil {
		t.Fatalf("拒绝申请却留下占用: %v %v", claim, err)
	}
}
