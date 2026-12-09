package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

// TestRoomAdminRequiresUniqueRoomIDs 保护每个房号只出现一次，并允许新游戏通过配置接入。
func TestRoomAdminRequiresUniqueRoomIDs(t *testing.T) {
	config := roomAdminConfig{
		Address: "127.0.0.1:7890",
		Rooms: []roomAdminRoom{
			{Game: "landlord", ID: "1001", Nodes: []string{"landlord-02"}},
			{Game: "example", ID: "2001", Nodes: []string{"example-01"}},
		},
	}
	nodes := map[string]string{"landlord-02": "127.0.0.1:19009", "example-01": "127.0.0.1:19011"}
	if err := config.validate(nodes); err != nil {
		t.Fatalf("新游戏应可通过配置使用独立房号：%v", err)
	}
	config.Rooms[1].ID = config.Rooms[0].ID
	if err := config.validate(nodes); err == nil {
		t.Fatal("接受了不同游戏的重复房号")
	}
}

// TestRoomAdminNodeBelongsToOneRoom 保护同房可配置多个节点，重复归属在启动时报告两个房号。
func TestRoomAdminNodeBelongsToOneRoom(t *testing.T) {
	config := roomAdminConfig{
		Address: "127.0.0.1:7890",
		Rooms: []roomAdminRoom{
			{Game: "landlord", ID: "1001", Nodes: []string{"landlord-01", "landlord-02"}},
			{Game: "landlord", ID: "1002", Nodes: []string{"landlord-03"}},
		},
	}
	nodes := map[string]string{
		"landlord-01": "127.0.0.1:19008",
		"landlord-02": "127.0.0.1:19009",
		"landlord-03": "127.0.0.1:19010",
	}
	if err := config.validate(nodes); err != nil {
		t.Fatalf("同房多节点配置未通过: %v", err)
	}
	config.Rooms[1].Nodes = []string{"landlord-02"}
	err := config.validate(nodes)
	if err == nil || !strings.Contains(err.Error(), "landlord-02") ||
		!strings.Contains(err.Error(), "1001") || !strings.Contains(err.Error(), "1002") {
		t.Fatalf("应报告冲突节点和两个房号: %v", err)
	}
}

// TestDefaultRoomsRespectGameOwnership 保护默认房号与控制台房号使用同一套游戏归属。
func TestDefaultRoomsRespectGameOwnership(t *testing.T) {
	config := onlineConfig{
		RoomAdmin:    roomAdminConfig{Address: "127.0.0.1:7890", Rooms: []roomAdminRoom{{Game: "landlord", ID: "1001", Nodes: []string{"landlord-02"}}}},
		DefaultRooms: map[string]string{"landlord": "1001", "dhmj": "2001"},
	}
	nodes := map[string]string{"landlord-02": "127.0.0.1:19009"}
	if err := config.validateRooms(nodes); err != nil {
		t.Fatalf("默认房间可引用本游戏的控制台房号: %v", err)
	}
	config.DefaultRooms["dhmj"] = "1001"
	if err := config.validateRooms(nodes); err == nil {
		t.Fatal("默认房间接受了另一游戏的房号")
	}
	config.RoomAdmin = roomAdminConfig{}
	if err := config.validateRooms(nodes); err == nil {
		t.Fatal("没有控制台时仍应拒绝重复的默认房号")
	}
}

// TestRoomAdminPrecheckChecksGame 保护公共 room 入口可预检新游戏，同时拒绝同号房间的其他游戏节点。
func TestRoomAdminPrecheckChecksGame(t *testing.T) {
	target := &roomAdminTargetFixture{node: "example-01", game: "example", room: "1001", instance: "example-instance"}
	address, _ := startClusterFixture(t, cluster.NodeID(target.node), target)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	caller := &onlineAccessCaller{node: "admin", cancel: cancel, work: func(self gsr.ServiceContext) error {
		room := roomAdminRoom{Game: target.game, ID: target.room, Nodes: []string{target.node}}
		instance, err := checkRoomAdminTarget(ctx, self, room, target.node)
		if err != nil || instance != target.instance {
			return fmt.Errorf("公共入口预检新游戏失败: %q %v", instance, err)
		}
		room.Game = "landlord"
		if _, err := checkRoomAdminTarget(ctx, self, room, target.node); !errors.Is(err, errInvalidOnlineInput) {
			return fmt.Errorf("预检应拒绝同号房间的其他游戏: %v", err)
		}
		return nil
	}}
	if err := gsr.Run(ctx, gsr.Config{
		Logging: logging.Config{Directory: t.TempDir()},
		Cluster: gsr.ClusterConfig{Nodes: map[cluster.NodeID]string{caller.node: "127.0.0.1:0", cluster.NodeID(target.node): address}},
	}, caller); err != nil {
		t.Fatal(err)
	}
}

type roomAdminTargetFixture struct{ node, game, room, instance string }

var _ gsr.Service = (*roomAdminTargetFixture)(nil)

func (target *roomAdminTargetFixture) OnStart(_ context.Context, self gsr.ServiceContext) error {
	if err := self.Node().RegisterService(gamenode.RoomServiceName, self.Self()); err != nil {
		return err
	}
	return self.Node().OpenCluster(cluster.NodeID(target.node))
}

func (*roomAdminTargetFixture) OnStop(context.Context) error { return nil }

func (target *roomAdminTargetFixture) Handle(_ gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	if len(args) != 1 || args[0] != target.room {
		return nil, runtime.ErrInvalidCommandArguments
	}
	switch command {
	case gamenode.CheckRoomTargetCommand:
		return target.instance, nil
	case gamenode.GetRoomStatusCommand:
		return map[string]any{"game": target.game, "room_id": target.room, "game_node": target.node, "instance_id": target.instance}, nil
	default:
		return nil, runtime.ErrUnknownCommand
	}
}
