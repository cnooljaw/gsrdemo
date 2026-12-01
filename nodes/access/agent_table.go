package main

import (
	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

var errTableGameUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "access.table_game_unavailable", "game unavailable for this table operation")

func (agent *agent) onEnterTable(self gsr.CommandContext, reply protocol.Context, request *demopb.EnterTableRequest) error {
	game, err := agent.gameForEntry(request.Game)
	if err != nil {
		return err
	}
	snapshot, err := game.EnterTable(self)
	if err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ENTER_TABLE), &demopb.EnterTableResponse{Snapshot: snapshot})
}

// gameForEntry 在同一次遍历中找到目标组件并检查同连接的入桌互斥。
func (agent *agent) gameForEntry(name string) (gameComponent, error) {
	if err := agent.session.snapshot().RequireLogin(); err != nil {
		return nil, err
	}
	var target gameComponent
	for _, game := range agent.games {
		if game.Name() == name {
			target = game
		} else if game.Entered() {
			return nil, errEnterRequired
		}
	}
	if target == nil {
		return nil, errTableGameUnavailable
	}
	return target, nil
}

func (agent *agent) currentTableGame() (gameComponent, error) {
	if err := agent.session.snapshot().RequireLogin(); err != nil {
		return nil, err
	}
	for _, game := range agent.games {
		if game.Entered() {
			return game, nil
		}
	}
	return nil, errEnterRequired
}

func (agent *agent) onGetTableSnapshot(self gsr.CommandContext, reply protocol.Context, _ *demopb.GetTableSnapshotRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	snapshot, err := game.TableSnapshot(self)
	if err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_GET_TABLE_SNAPSHOT), &demopb.GetTableSnapshotResponse{Snapshot: snapshot})
}

func (agent *agent) onReadyTable(self gsr.CommandContext, reply protocol.Context, _ *demopb.ReadyTableRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	ready, ok := game.(interface {
		ReadyTable(gsr.CommandContext) error
	})
	if !ok {
		return errTableGameUnavailable
	}
	return replyActionAck(reply, ready.ReadyTable(self))
}

func (agent *agent) onLeaveTable(self gsr.CommandContext, reply protocol.Context, _ *demopb.LeaveTableRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	return replyActionAck(reply, game.LeaveTable(self))
}

func replyActionAck(reply protocol.Context, err error) error {
	if err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ACTION_ACK), &demopb.ActionAck{})
}
