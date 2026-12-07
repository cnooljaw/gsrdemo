package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

// TestRoomAdminAllowsSameIDAcrossGames 保护配置可注册新的游戏，同号房间按游戏区分。
func TestRoomAdminAllowsSameIDAcrossGames(t *testing.T) {
	const room = "1001"
	config := roomAdminConfig{
		Address: "127.0.0.1:7890",
		Rooms: []roomAdminRoom{
			{Game: "landlord", ID: room, Nodes: []string{"landlord-02"}},
			{Game: "example", ID: room, Nodes: []string{"example-01"}},
		},
	}
	nodes := map[string]string{"landlord-02": "127.0.0.1:19009", "example-01": "127.0.0.1:19011"}
	if err := config.validate(nodes); err != nil {
		t.Fatalf("新游戏应可通过配置使用同号房间：%v", err)
	}
	config.Rooms = append(config.Rooms, config.Rooms[1])
	if err := config.validate(nodes); err == nil {
		t.Fatal("接受了同一游戏重复的房间")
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
