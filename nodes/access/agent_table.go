package main

import (
	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

// tableGame 只描述桌生命周期。Agent 从现有组件列表定位当前桌。
type tableGame interface {
	gameComponent
	EnterTable(gsr.CommandContext) (*demopb.TableSnapshot, error)
	LeaveTable(gsr.CommandContext) error
	TableSnapshot(gsr.CommandContext) (*demopb.TableSnapshot, error)
}

var errTableGameUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "access.table_game_unavailable", "game unavailable for this table operation")

func (agent *agent) tableProtocolHandlers() map[uint32]any {
	return map[uint32]any{
		uint32(demopb.MsgId_C2S_ENTER_TABLE):        agent.onEnterTable,
		uint32(demopb.MsgId_C2S_READY_TABLE):        agent.onReadyTable,
		uint32(demopb.MsgId_C2S_LEAVE_TABLE):        agent.onLeaveTable,
		uint32(demopb.MsgId_C2S_GET_TABLE_SNAPSHOT): agent.onGetTableSnapshot,
	}
}

func (agent *agent) onEnterTable(self gsr.CommandContext, reply protocol.Context, request *demopb.EnterTableRequest) error {
	if err := agent.allowEnter(request.Game); err != nil {
		return err
	}
	for _, component := range agent.games {
		if component.Name() != request.Game {
			continue
		}
		game, ok := component.(tableGame)
		if !ok {
			break
		}
		snapshot, err := game.EnterTable(self)
		if err != nil {
			return err
		}
		return reply.Response(uint32(demopb.MsgId_S2C_ENTER_TABLE), &demopb.EnterTableResponse{Snapshot: snapshot})
	}
	return errTableGameUnavailable
}

func (agent *agent) currentTableGame() (tableGame, error) {
	if err := agent.session.snapshot().RequireLogin(); err != nil {
		return nil, err
	}
	for _, component := range agent.games {
		if game, ok := component.(tableGame); ok && game.Entered() {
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
	if err := ready.ReadyTable(self); err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ACTION_ACK), &demopb.ActionAck{})
}

func (agent *agent) onLeaveTable(self gsr.CommandContext, reply protocol.Context, _ *demopb.LeaveTableRequest) error {
	game, err := agent.currentTableGame()
	if err != nil {
		return err
	}
	if err := game.LeaveTable(self); err != nil {
		return err
	}
	return reply.Response(uint32(demopb.MsgId_S2C_ACTION_ACK), &demopb.ActionAck{})
}
