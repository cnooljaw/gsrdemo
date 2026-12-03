package main

import (
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/protocol"
	"github.com/cnooljaw/gsr/runtime"
	molerpc "github.com/cnooljaw/gsrdemo/common/rpc/mole"
	"github.com/cnooljaw/gsrdemo/common/rpc/moleentry"
	"github.com/cnooljaw/gsrdemo/common/table"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
)

const moleGame = "mole"

// comMole 保存当前地鼠节点和桌标识，由所属 Agent 串行调用。
type comMole struct {
	deps      componentDependencies
	tableNode cluster.NodeID
	tableID   table.ID
	roomID    string
	claimID   string // 未确认入桌时也保留，断线清理不依赖桌号。
}

var _ gameComponent = (*comMole)(nil)

// newComMole 创建每连接独立的游戏接入组件，构造时不调用注入能力。
func newComMole(deps componentDependencies) *comMole {
	return &comMole{deps: deps}
}

// Name 返回用于接入互斥与日志的游戏名称。
func (mole *comMole) Name() string {
	return moleGame
}

var errMoleTargetUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.target_unavailable", "target is unavailable")

func (mole *comMole) EnterTable(self gsr.CommandContext, entry gameEntry) (*demopb.TableSnapshot, error) {
	identity := mole.deps.Identity()
	value, err := mole.deps.Call(self, entry.node, moleentry.ServiceName, moleentry.MoleEnterGameCommand,
		identity.UserID, identity.LoginID, string(identity.AccessNode), string(identity.AgentName), entry.claimID, entry.resumeOnly)
	if err == nil || enterOutcomeUnknown(err) {
		mole.tableNode, mole.roomID, mole.claimID = entry.node, entry.roomID, entry.claimID
	}
	if err != nil {
		return nil, enterFailure(err)
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errInvalidBackendReply
	}
	tableID, ok := fields["table_id"].(string)
	if !ok || tableID == "" {
		return nil, errInvalidBackendReply
	}
	// 记录桌标识用于请求与推送校验；断线 Leave 不依赖已经收到桌 ID。
	mole.tableID = table.ID(tableID)
	snapshot, err := clientMoleSnapshot(value)
	if err != nil {
		return nil, err
	}
	silver, err := clientBalance(fields["silver"])
	if err != nil {
		return nil, err
	}
	snapshot.GetMole().Silver = silver
	snapshot.RoomId = mole.roomID
	return snapshot, nil
}

func (mole *comMole) requireGame(identity agentIdentity) error {
	if err := identity.RequireLogin(); err != nil {
		return err
	}
	if mole.tableID == "" {
		return errEnterRequired
	}
	return nil
}

// Entered 从本游戏路由判断是否已进入，不另存状态。
func (mole *comMole) Entered() bool {
	return mole.tableID != ""
}

func (mole *comMole) ClearTableRoute() {
	mole.tableNode, mole.tableID, mole.roomID, mole.claimID = "", "", "", ""
}

func (mole *comMole) onHit(self gsr.CommandContext, reply protocol.Context, request *demopb.HitRequest) error {
	identity := mole.deps.Identity()
	if err := mole.requireGame(identity); err != nil {
		return err
	}
	// 不换 ActionID、不自动重试；未知结果停止操作，重入刷新余额，原操作留给受控工具核查。
	value, err := mole.deps.Call(self, mole.tableNode, molerpc.ServiceName, molerpc.MoleHitCommand, identity.UserID, identity.LoginID, string(mole.tableID),
		request.GetActionId(), request.GetSpawnSeq(), request.GetHole())
	if errors.Is(err, errMoleTargetUnavailable) {
		// 该拒绝发生在 comMole 接纳记账之前；不伪造 HitID、奖励或余额。
		return reply.Response(uint32(demopb.MsgId_S2C_HIT), &demopb.HitResponse{Rejection: "target_unavailable"})
	}
	if err != nil {
		return err
	}
	hit, err := clientHit(value)
	if err != nil {
		return err
	}
	var silver *demopb.Balance
	if hit.Status == "accepted" {
		silver, err = clientBalance(value)
		if err != nil {
			return err
		}
	}
	return reply.Response(uint32(demopb.MsgId_S2C_HIT), &demopb.HitResponse{Hit: hit, Silver: silver})
}

func (mole *comMole) TableSnapshot(self gsr.CommandContext) (*demopb.TableSnapshot, error) {
	identity := mole.deps.Identity()
	if err := mole.requireGame(identity); err != nil {
		return nil, err
	}
	value, err := mole.deps.Call(self, mole.tableNode, molerpc.ServiceName, molerpc.MoleSnapshotCommand, identity.UserID, identity.LoginID, string(mole.tableID))
	if err != nil {
		return nil, err
	}
	snapshot, err := clientMoleSnapshot(value)
	if err != nil {
		return nil, err
	}
	if table.ID(snapshot.TableId) != mole.tableID {
		return nil, errInvalidBackendReply
	}
	snapshot.RoomId = mole.roomID
	return snapshot, nil
}

func (mole *comMole) LeaveTable(self gsr.CommandContext) error {
	identity := mole.deps.Identity()
	if err := mole.requireGame(identity); err != nil {
		return err
	}
	value, err := mole.deps.Call(self, mole.tableNode, moleentry.ServiceName, moleentry.MoleLeaveGameCommand, identity.UserID, identity.LoginID, mole.claimID)
	if err := actionResult(value, err); err != nil {
		return err
	}
	mole.ClearTableRoute()
	return nil
}

func (mole *comMole) handleSnapshotPush(_ gsr.CommandContext, loginID string, payload map[string]any) error {
	if matches, err := mole.matchesEvent(loginID, payload); !matches {
		return err
	}
	snapshot, err := clientMoleSnapshot(payload)
	if err != nil {
		return err
	}
	snapshot.RoomId = mole.roomID
	return mole.deps.Push(uint32(demopb.MsgId_S2C_SNAPSHOT_PUSH), &demopb.SnapshotPush{Snapshot: snapshot})
}

func (mole *comMole) handleBalanceCorrectionPush(_ gsr.CommandContext, loginID string, payload map[string]any) error {
	if matches, err := mole.matchesEvent(loginID, payload); !matches {
		return err
	}
	silver, err := clientBalance(payload)
	if err != nil {
		return err
	}
	return mole.deps.Push(uint32(demopb.MsgId_S2C_BALANCE_PUSH), &demopb.BalancePush{Silver: silver})
}

func (mole *comMole) matchesEvent(loginID string, payload map[string]any) (bool, error) {
	identity := mole.deps.Identity()
	if identity.UserID == 0 || loginID != identity.LoginID || !mole.Entered() {
		return false, nil
	}
	id, ok := payload["table_id"].(string)
	if !ok || id == "" {
		return false, errInvalidBackendReply
	}
	return table.ID(id) == mole.tableID, nil
}

// ProtocolHandlers 返回本游戏的客户端协议入口。
func (mole *comMole) ProtocolHandlers() map[uint32]any {
	return map[uint32]any{
		uint32(demopb.MsgId_C2S_HIT): mole.onHit,
	}
}

// CommandHandlers 返回本游戏的节点推送入口。
func (mole *comMole) CommandHandlers() map[runtime.CommandID]any {
	return map[runtime.CommandID]any{
		moleSnapshotPushCommand:          mole.handleSnapshotPush,
		moleBalanceCorrectionPushCommand: mole.handleBalanceCorrectionPush,
	}
}

// Disconnect 尽力离开并清空路由；失败由所属 Agent 记录，组件不关闭连接。
func (mole *comMole) Disconnect(self gsr.ServiceContext) error {
	defer mole.ClearTableRoute()
	identity := mole.deps.Identity()
	if identity.UserID == 0 || identity.LoginID == "" || mole.claimID == "" {
		return nil
	}
	_, err := mole.deps.Call(self, mole.tableNode, moleentry.ServiceName, moleentry.MoleLeaveGameCommand, identity.UserID, identity.LoginID, mole.claimID)
	return err
}
