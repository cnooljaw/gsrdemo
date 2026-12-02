package main

import (
	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

// gameComponent 是连接内游戏接入组件的最小契约，由所属 Agent 串行调用。
// 注册表在构造时提供；Disconnect 报错不会阻止其他组件及 Online 的清理。
type gameComponent interface {
	Name() string
	ProtocolHandlers() map[uint32]any
	CommandHandlers() map[runtime.CommandID]any
	Entered() bool
	ClearTableRoute() // 只清理本连接的路由，不调用游戏节点或 Online。
	EnterTable(gsr.CommandContext, gameEntry) (*demopb.TableSnapshot, error)
	TableSnapshot(gsr.CommandContext) (*demopb.TableSnapshot, error)
	LeaveTable(gsr.CommandContext) error
	Disconnect(gsr.ServiceContext) error
}

// agentIdentity 是当前连接身份的独立值快照，唯一写入者仍是所属 Agent。
type agentIdentity struct {
	UserID     uint64
	LoginID    string
	AccessNode cluster.NodeID
	AgentName  cluster.ServiceName
}

// RequireLogin 拒绝未登录的游戏请求。
func (identity agentIdentity) RequireLogin() error {
	if identity.UserID == 0 {
		return errLoginRequired
	}
	return nil
}

// componentDependencies 只注入组件实际需要的能力，构造后不能变更。
// Call 必须有限等待；self 仅在当前回调中使用，不能由依赖保存或异步使用。
// Identity 每次读取当前快照。
type componentDependencies struct {
	Identity func() agentIdentity
	Call     backendCall
	Push     func(uint32, proto.Message) error
}

type backendCall func(self gsr.ServiceContext, node cluster.NodeID, name cluster.ServiceName, command runtime.CommandID, args ...any) (any, error)

var (
	// errLoginRequired 表示当前连接尚未登录。
	errLoginRequired = runtime.NewStatusError(runtime.ErrorClassDomain, "access.login_required", "login required")
	// errEnterRequired 表示缺少所需游戏路由，或需要先离开当前游戏。
	errEnterRequired = runtime.NewStatusError(runtime.ErrorClassDomain, "access.enter_required", "game entry required or another game is active")
	// errInvalidBackendReply 表示内部响应不满足当前协议契约。
	errInvalidBackendReply = runtime.NewStatusError(runtime.ErrorClassDomain, "access.invalid_backend_reply", "invalid backend reply")
)
