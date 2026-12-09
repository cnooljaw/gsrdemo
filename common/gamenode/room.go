package gamenode

import (
	"context"
	"errors"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
)

// 房间运维命令由游戏节点现有的目录或 Entry 处理。
const (
	RoomServiceName                          = "room"
	CheckRoomTargetCommand runtime.CommandID = 12
	GetRoomStatusCommand   runtime.CommandID = 13
)

type RoomMode string

const (
	Standby  RoomMode = "standby"
	Serving  RoomMode = "serving"
	Draining RoomMode = "draining"
)

// Room 保存本实例身份及观察到的房间分配。进入排空后沿用本次切换修订号。
type Room struct {
	Game          string
	ID            string
	Node          cluster.NodeID
	Instance      string
	Mode          RoomMode
	DrainRevision uint64
}

func (room Room) AdmitsNewTables() bool { return room.Mode == Serving }

func (room *Room) Refresh(self gsr.ServiceContext, timeout time.Duration) error {
	if room.Mode == Draining {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.GetRoomNodeCommand, room.Game, room.ID)
	if err != nil {
		return err
	}
	var target, previousNode, previousInstance string
	var revision uint64
	if value != nil {
		fields, _ := value.(map[string]any)
		target, _ = fields["game_node"].(string)
		previousNode, _ = fields["previous_node"].(string)
		previousInstance, _ = fields["previous_instance_id"].(string)
		revision, _ = fields["revision"].(uint64)
		if target == "" || revision == 0 {
			return errors.New("无效的房间分配回执")
		}
	}
	if target == string(room.Node) {
		room.Mode = Serving
	} else if room.Mode == Serving ||
		(previousInstance != "" && previousInstance == room.Instance && previousNode == string(room.Node)) {
		room.Mode, room.DrainRevision = Draining, revision
	}
	return nil
}

// ConfirmRoomDrain 返回排空确认时间。当前切换已被覆盖时返回零，后续记录由对应实例确认。
func ConfirmRoomDrain(self gsr.ServiceContext, timeout time.Duration, game, room string, node cluster.NodeID, instance string, revision uint64) (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.ConfirmRoomDrainCommand,
		game, room, string(node), instance, revision)
	if err != nil {
		var status *runtime.StatusError
		if errors.As(err, &status) && (status.Code == "online.room_route_changed" || status.Code == "online.room_drain_source_changed") {
			return 0, nil
		}
		return 0, err
	}
	confirmed, _ := value.(int64)
	if confirmed <= 0 {
		return 0, errors.New("无效的排空确认回执")
	}
	return confirmed, nil
}
