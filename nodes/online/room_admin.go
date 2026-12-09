package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
)

type roomAdminConfig struct {
	Address string          `yaml:"address"`
	Rooms   []roomAdminRoom `yaml:"rooms"`
}

type roomAdminRoom struct {
	Game  string   `yaml:"game" json:"game"`
	ID    string   `yaml:"room_id" json:"room_id"`
	Nodes []string `yaml:"nodes" json:"nodes"`
}

func (config roomAdminConfig) validate(nodes map[string]string) error {
	if config.Address == "" {
		if len(config.Rooms) == 0 {
			return nil
		}
		return errors.New("滚服控制台配置需要监听地址")
	}
	host, _, err := net.SplitHostPort(config.Address)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("滚服控制台须监听本机回环 IP")
	}
	if len(config.Rooms) == 0 {
		return errors.New("滚服控制台至少需要配置一个房间")
	}
	seenRooms := make(map[string]bool, len(config.Rooms))
	nodeRooms := make(map[string]string)
	for _, room := range config.Rooms {
		if !validOnlineIdentifier(room.Game) || !validOnlineIdentifier(room.ID) || seenRooms[room.ID] || len(room.Nodes) == 0 {
			return fmt.Errorf("无效或重复的控制台房间配置: %s/%s", room.Game, room.ID)
		}
		seenRooms[room.ID] = true
		for _, node := range room.Nodes {
			if nodes[node] == "" {
				return fmt.Errorf("控制台房间 %q 的节点 %q 未配置地址", room.ID, node)
			}
			if previousRoom := nodeRooms[node]; previousRoom != "" {
				return fmt.Errorf("控制台房间 %q 的节点 %q 已登记到房间 %q", room.ID, node, previousRoom)
			}
			nodeRooms[node] = room.ID
		}
	}
	return nil
}

//rpc:service roomadmin private name=roomAdminName
const (
	roomAdminName                              = "room-admin"
	roomAdminStatusCommand   runtime.CommandID = 1
	roomAdminPrecheckCommand runtime.CommandID = 2
	roomAdminSwitchCommand   runtime.CommandID = 3
)

var errAdminRoomNotFound = errors.New("房间未配置到控制台")

type roomAdminService struct {
	rooms      []roomAdminRoom
	dispatcher *gsr.Dispatcher
}

var _ gsr.Service = (*roomAdminService)(nil)

func newRoomAdminService(rooms []roomAdminRoom) *roomAdminService {
	service := &roomAdminService{rooms: rooms}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		roomAdminStatusCommand:   service.status,
		roomAdminPrecheckCommand: service.precheck,
		roomAdminSwitchCommand:   service.switchRoom,
	})
	return service
}

func (*roomAdminService) OnStart(context.Context, gsr.ServiceContext) error { return nil }
func (*roomAdminService) OnStop(context.Context) error                      { return nil }

func (service *roomAdminService) Handle(self gsr.CommandContext, cmd runtime.CommandID, args ...any) (any, error) {
	return service.dispatcher.Handle(self, cmd, args...)
}

func (service *roomAdminService) room(game, roomID string) (roomAdminRoom, error) {
	for _, room := range service.rooms {
		if room.Game == game && room.ID == roomID {
			return room, nil
		}
	}
	return roomAdminRoom{}, errAdminRoomNotFound
}

type roomAdminStatus struct {
	Route   map[string]any  `json:"route"`
	Rollout map[string]any  `json:"rollout"`
	Nodes   []roomAdminNode `json:"nodes"`
}

type roomAdminNode struct {
	Node   string         `json:"node"`
	Status map[string]any `json:"status"`
}

func (service *roomAdminService) status(self gsr.CommandContext, game, roomID string) (roomAdminStatus, error) {
	room, err := service.room(game, roomID)
	if err != nil {
		return roomAdminStatus{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	record, err := self.CallName(ctx, onlineServiceName, getRoomRolloutCommand, game, roomID)
	if err != nil {
		return roomAdminStatus{}, err
	}
	rollout, _ := record.(map[string]any)
	route := rollout
	if rollout == nil {
		value, err := self.CallName(ctx, onlineServiceName, getRoomNodeCommand, game, roomID)
		if err != nil {
			return roomAdminStatus{}, err
		}
		route, _ = value.(map[string]any)
	}
	status := roomAdminStatus{Route: route, Rollout: rollout, Nodes: make([]roomAdminNode, 0, len(room.Nodes))}
	for _, node := range room.Nodes {
		probe, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		report, _ := readRoomNodeStatus(probe, self, room, node)
		cancel()
		status.Nodes = append(status.Nodes, roomAdminNode{Node: node, Status: report})
	}
	return status, nil
}

type roomAdminPreflight struct {
	CurrentNode string `json:"current_node"`
	Target      string `json:"target"`
	Instance    string `json:"instance_id"`
	Revision    uint64 `json:"revision,string"`
}

func (service *roomAdminService) precheck(self gsr.CommandContext, game, roomID, target string) (roomAdminPreflight, error) {
	room, err := service.room(game, roomID)
	if err != nil {
		return roomAdminPreflight{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	value, err := self.CallName(ctx, onlineServiceName, getRoomNodeCommand, game, roomID)
	if err != nil {
		return roomAdminPreflight{}, err
	}
	fields, _ := value.(map[string]any)
	currentNode, _ := fields["game_node"].(string)
	revision, _ := fields["revision"].(uint64)
	instance, err := checkRoomAdminTarget(ctx, self, room, target)
	if err != nil {
		return roomAdminPreflight{}, err
	}
	return roomAdminPreflight{CurrentNode: currentNode, Target: target, Instance: instance, Revision: revision}, nil
}

func (service *roomAdminService) switchRoom(self gsr.CommandContext, game, roomID, target, instance, operator string, revision uint64) (any, error) {
	room, err := service.room(game, roomID)
	if err != nil {
		return nil, err
	}
	if !validOnlineIdentifier(operator) || !validOnlineIdentifier(instance) {
		return nil, errInvalidOnlineInput
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	current, err := checkRoomAdminTarget(ctx, self, room, target)
	if err != nil {
		return nil, err
	}
	if current != instance {
		return nil, errRoomTargetChanged
	}
	return self.CallName(ctx, onlineServiceName, switchReadyRoomNodeCommand, game, roomID, target, instance, revision, operator)
}

func checkRoomAdminTarget(ctx context.Context, self gsr.ServiceContext, room roomAdminRoom, target string) (string, error) {
	if !slices.Contains(room.Nodes, target) {
		return "", errInvalidOnlineInput
	}
	probe, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	value, err := self.Cluster().Call(probe, cluster.NodeID(target), gamenode.RoomServiceName, gamenode.CheckRoomTargetCommand, room.ID)
	if err != nil {
		return "", fmt.Errorf("目标节点未就绪: %w", err)
	}
	instance, _ := value.(string)
	if !validOnlineIdentifier(instance) {
		return "", errGameNodeUnavailable
	}
	status, err := readRoomNodeStatus(probe, self, room, target)
	if err != nil {
		return "", err
	}
	if status["instance_id"] != instance {
		return "", errRoomTargetChanged
	}
	return instance, nil
}

func readRoomNodeStatus(ctx context.Context, self gsr.ServiceContext, room roomAdminRoom, node string) (map[string]any, error) {
	value, err := self.Cluster().Call(ctx, cluster.NodeID(node), gamenode.RoomServiceName, gamenode.GetRoomStatusCommand, room.ID)
	if err != nil {
		return nil, err
	}
	status, _ := value.(map[string]any)
	if status["game"] != room.Game || status["room_id"] != room.ID || status["game_node"] != node {
		return nil, fmt.Errorf("目标节点返回的游戏、房间或节点与配置不符: %w", errInvalidOnlineInput)
	}
	return status, nil
}
