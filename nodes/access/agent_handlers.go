package main

import (
	"fmt"
	"strings"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/gate"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

func (agent *agent) protocolHandlers() map[uint32]any {
	return map[uint32]any{
		uint32(demopb.MsgId_C2S_PASSWORD_AUTH):      agent.onPasswordAuth,
		uint32(demopb.MsgId_C2S_LOGIN):              agent.onLogin,
		uint32(demopb.MsgId_C2S_ENTER_TABLE):        agent.onEnterTable,
		uint32(demopb.MsgId_C2S_READY_TABLE):        agent.onReadyTable,
		uint32(demopb.MsgId_C2S_GET_TABLE_SNAPSHOT): agent.onGetTableSnapshot,
		uint32(demopb.MsgId_C2S_LEAVE_TABLE):        agent.onLeaveTable,
	}
}

// mustMergeHandlers 只用于静态接线；不同协议组的重复 ID 必须在构造 Dispatcher 前暴露。
func mustMergeHandlers[ID ~uint32](groups ...map[ID]any) map[ID]any {
	handlers := make(map[ID]any)
	for _, group := range groups {
		for id, handler := range group {
			if _, exists := handlers[id]; exists {
				panic(fmt.Sprintf("access: duplicate handler ID %d", id))
			}
			handlers[id] = handler
		}
	}
	return handlers
}

// mustBindHandlers 只在连接构造时接线，名称和编号冲突属于静态编程错误。
func (agent *agent) mustBindHandlers(registry *protocol.Registry) {
	names := make(map[string]bool, len(agent.games))
	commands := []map[runtime.CommandID]any{{replacedCommand: agent.handleReplaced}}
	protocols := []map[uint32]any{agent.protocolHandlers()}
	for _, game := range agent.games {
		name := game.Name()
		if strings.TrimSpace(name) == "" || names[name] {
			panic(fmt.Sprintf("access: empty or duplicate game name %q", name))
		}
		names[name] = true
		commands = append(commands, game.CommandHandlers())
		protocols = append(protocols, game.ProtocolHandlers())
	}
	commandHandlers := mustMergeHandlers(commands...)
	if _, exists := commandHandlers[gate.ClientDisconnectedCommand]; exists {
		panic(fmt.Sprintf("access: reserved command ID %d", gate.ClientDisconnectedCommand))
	}
	agent.commandDispatcher = gsr.MustDispatcher(commandHandlers)
	agent.protocolDispatcher = protocol.MustDispatcher[gsr.CommandContext](
		registry, agent.client, mustMergeHandlers(protocols...),
		protocol.WithErrorPolicy(agent.clientErrorPolicy),
	)
}
