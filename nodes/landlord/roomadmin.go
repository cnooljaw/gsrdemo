package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsr/runtime"
	landlordrpc "github.com/cnooljaw/gsrdemo/common/rpc/landlord"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

type roomAdmin struct {
	roomID     string
	target     string
	roomStatus bool
	nodeStatus bool
	expected   uint64
	operator   string
	stop       context.CancelFunc
}

var _ gsr.Service = (*roomAdmin)(nil)

func runRoomAdmin(ctx context.Context, cluster gsr.ClusterConfig, config landlordConfig, roomStatus, nodeStatus bool, switchRoom, operator string) error {
	if config.RoomID == "" {
		return errors.New("房间操作需要在配置中设置 room_id")
	}
	if roomStatus && nodeStatus || switchRoom != "" && (roomStatus || nodeStatus) {
		return errors.New("room-status、node-status 和 switch-room 只能指定一个")
	}
	admin := &roomAdmin{roomID: config.RoomID, target: config.Node.Listen, roomStatus: roomStatus, nodeStatus: nodeStatus, operator: operator}
	if switchRoom != "" {
		expected, err := strconv.ParseUint(switchRoom, 10, 64)
		if err != nil {
			return fmt.Errorf("无效的房间修订号: %w", err)
		}
		admin.expected = expected
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	admin.stop = stop
	return gsr.Run(ctx, gsr.Config{Cluster: cluster, Logging: logging.Config{Writer: os.Stderr}}, admin)
}

func (admin *roomAdmin) OnStart(_ context.Context, self gsr.ServiceContext) error {
	switch {
	case admin.roomStatus:
		value, err := remote(self, "online", onlinerpc.ServiceName, onlinerpc.GetRoomNodeCommand, landlordName, admin.roomID)
		if err != nil {
			return err
		}
		if value == nil {
			fmt.Printf("room_id=%s revision=0\n", admin.roomID)
		} else {
			fields, ok := value.(map[string]any)
			node, nodeOK := fields["game_node"].(string)
			revision, revisionOK := fields["revision"].(uint64)
			if !ok || !nodeOK || !revisionOK {
				return errLandlordInput
			}
			fmt.Printf("room_id=%s game_node=%s revision=%d\n", admin.roomID, node, revision)
		}
	case admin.nodeStatus:
		value, err := remote(self, admin.target, landlordrpc.ServiceName, landlordrpc.GetRoomStatusCommand, admin.roomID)
		if err != nil {
			return err
		}
		if err := json.NewEncoder(os.Stdout).Encode(value); err != nil {
			return err
		}
	default:
		value, err := remote(self, admin.target, landlordrpc.ServiceName, landlordrpc.CheckRoomTargetCommand, admin.roomID)
		if err != nil {
			return fmt.Errorf("目标节点未就绪: %w", err)
		}
		instance, ok := value.(string)
		if !ok || !validIdentity(instance) {
			return errLandlordInput
		}
		value, err = remote(self, "online", onlinerpc.ServiceName, onlinerpc.SwitchReadyRoomNodeCommand, landlordName, admin.roomID, admin.target, instance, admin.expected, admin.operator)
		if err != nil {
			return err
		}
		revision, ok := value.(uint64)
		if !ok {
			return errLandlordInput
		}
		fmt.Printf("room_id=%s game_node=%s revision=%d\n", admin.roomID, admin.target, revision)
	}
	admin.stop()
	self.Exit()
	return nil
}

func (*roomAdmin) OnStop(context.Context) error { return nil }

func (*roomAdmin) Handle(gsr.CommandContext, runtime.CommandID, ...any) (any, error) {
	return nil, runtime.ErrUnknownCommand
}
