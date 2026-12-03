package main

import (
	"context"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
)

// onlineService 对外提供登录位置和账号游戏占用目录。
//
//rpc:service online public name=onlineServiceName
const (
	// onlineServiceName 是 online 节点内的位置目录名称。
	onlineServiceName = "online"
	// bindCommand 接收 UserID、LoginID、AccessNode、AgentName，返回被替换的位置或 nil。
	bindCommand runtime.CommandID = 1
	// lookupCommand 接收 UserID，返回当前的位置快照或 nil。
	lookupCommand runtime.CommandID = 2
	// unbindCommand 接收 UserID、LoginID，返回是否删除了匹配的绑定。
	unbindCommand runtime.CommandID = 3
	// getGameCommand 接收 UserID、当前 LoginID，返回账号的游戏占用或 nil。
	getGameCommand runtime.CommandID = 4
	// claimGameCommand 接收 UserID、当前 LoginID、游戏名、游戏节点、候选占用 ID，返回唯一占用。
	claimGameCommand runtime.CommandID = 5
	// releaseGameCommand 接收 UserID、游戏名、游戏节点、占用 ID，仅删除完全匹配的占用。
	releaseGameCommand runtime.CommandID = 6
	// startGameNodeCommand 接收节点、实例 ID 和已确认退出的旧实例 ID。
	startGameNodeCommand runtime.CommandID = 7
	// renewGameNodeCommand 接收节点和实例 ID，只续有效租约。
	renewGameNodeCommand runtime.CommandID = 8
	// getRoomNodeCommand 读取房间当前接客节点和修订号。
	getRoomNodeCommand runtime.CommandID = 9
	// switchRoomNodeCommand 按修订号切换房间接客节点。
	switchRoomNodeCommand runtime.CommandID = 10
	// claimRoomGameCommand 按房间当前节点申请占用，有原占用时返回原占用。
	claimRoomGameCommand runtime.CommandID = 11
	// switchReadyRoomNodeCommand 按房间修订号与预检实例切换。
	switchReadyRoomNodeCommand runtime.CommandID = 12
	// getRoomRolloutCommand 读取房间最近一次切换记录。
	getRoomRolloutCommand runtime.CommandID = 13
	// confirmRoomDrainCommand 记录本次切换的原实例已排空。
	confirmRoomDrainCommand runtime.CommandID = 14
)

var (
	errInvalidOnlineInput = runtime.NewStatusError(runtime.ErrorClassDomain, "online.invalid_request", "invalid online input")
	errLoginIDConflict    = runtime.NewStatusError(runtime.ErrorClassDomain, "online.login_id_conflict", "login ID already bound to another connection")
	errStaleOnlineLogin   = runtime.NewStatusError(runtime.ErrorClassDomain, "online.stale_login", "login is not current")
)

// onlineLocation 是一条连接的位置；AgentName 仅在 AccessNode 内唯一。
type onlineLocation struct {
	LoginID    string
	AccessNode string
	AgentName  string
}

func (location onlineLocation) snapshot() map[string]any {
	return map[string]any{
		"login_id":    location.LoginID,
		"access_node": location.AccessNode,
		"agent_name":  location.AgentName,
	}
}

// onlineService 独占登录位置和游戏占用的消息入口，不拥有连接或牌桌。
type onlineService struct {
	locations  map[uint64]onlineLocation
	claims     gameClaimStore
	dispatcher *gsr.Dispatcher
}

var _ gsr.Service = (*onlineService)(nil)

func newOnlineService(claims gameClaimStore) *onlineService {
	service := &onlineService{locations: make(map[uint64]onlineLocation), claims: claims}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		bindCommand:                service.handleBind,
		lookupCommand:              service.handleLookup,
		unbindCommand:              service.handleUnbind,
		getGameCommand:             service.handleGetGame,
		claimGameCommand:           service.handleClaimGame,
		releaseGameCommand:         service.handleReleaseGame,
		startGameNodeCommand:       service.handleStartGameNode,
		renewGameNodeCommand:       service.handleRenewGameNode,
		getRoomNodeCommand:         service.handleGetRoomNode,
		switchRoomNodeCommand:      service.handleSwitchRoomNode,
		claimRoomGameCommand:       service.handleClaimRoomGame,
		switchReadyRoomNodeCommand: service.handleSwitchReadyRoomNode,
		getRoomRolloutCommand:      service.handleGetRoomRollout,
		confirmRoomDrainCommand:    service.handleConfirmRoomDrain,
	})
	return service
}

func (service *onlineService) OnStart(_ context.Context, _ gsr.ServiceContext) error {
	return nil
}

func (service *onlineService) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	return service.dispatcher.Handle(self, command, args...)
}

func (service *onlineService) handleBind(_ gsr.CommandContext, userID uint64, loginID, accessNode, agentName string) (any, error) {
	if userID == 0 || !validOnlineIdentifier(loginID) || !validOnlineIdentifier(accessNode) || !validOnlineIdentifier(agentName) {
		return nil, errInvalidOnlineInput
	}
	location := onlineLocation{LoginID: loginID, AccessNode: accessNode, AgentName: agentName}
	previous, exists := service.locations[userID]
	if exists && previous.LoginID == loginID {
		if previous != location {
			return nil, errLoginIDConflict
		}
		// 当前连接的重复提交没有替换任何连接，不能返回自身供调用方踢除。
		return nil, nil
	}
	service.locations[userID] = location
	if !exists {
		return nil, nil
	}
	return previous.snapshot(), nil
}

func (service *onlineService) handleLookup(_ gsr.CommandContext, userID uint64) (any, error) {
	if userID == 0 {
		return nil, errInvalidOnlineInput
	}
	location, exists := service.locations[userID]
	if !exists {
		return nil, nil
	}
	return location.snapshot(), nil
}

func (service *onlineService) handleUnbind(_ gsr.CommandContext, userID uint64, loginID string) (bool, error) {
	if userID == 0 || !validOnlineIdentifier(loginID) {
		return false, errInvalidOnlineInput
	}
	location, exists := service.locations[userID]
	if !exists || location.LoginID != loginID {
		return false, nil
	}
	delete(service.locations, userID)
	return true, nil
}

func (service *onlineService) handleGetGame(_ gsr.CommandContext, userID uint64, loginID string) (any, error) {
	if err := service.checkGameLogin(userID, loginID); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	claim, err := service.claims.get(ctx, userID)
	if err != nil || claim == (gameClaim{}) {
		return nil, err
	}
	return claim.snapshot(), nil
}

func (service *onlineService) handleClaimGame(_ gsr.CommandContext, userID uint64, loginID, game, node, id string) (any, error) {
	want := gameClaim{game: game, node: node, id: id}
	if !want.valid() {
		return nil, errInvalidOnlineInput
	}
	if err := service.checkGameLogin(userID, loginID); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	claim, err := service.claims.claim(ctx, userID, want)
	if err != nil {
		return nil, err
	}
	return claim.snapshot(), nil
}

func (service *onlineService) handleReleaseGame(_ gsr.CommandContext, userID uint64, game, node, id string) (bool, error) {
	claim := gameClaim{game: game, node: node, id: id}
	if userID == 0 || !claim.valid() {
		return false, errInvalidOnlineInput
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	return service.claims.release(ctx, userID, claim)
}

func (service *onlineService) checkGameLogin(userID uint64, loginID string) error {
	if userID == 0 || !validOnlineIdentifier(loginID) {
		return errInvalidOnlineInput
	}
	if service.locations[userID].LoginID != loginID {
		return errStaleOnlineLogin
	}
	return nil
}

func (service *onlineService) OnStop(_ context.Context) error {
	service.locations = nil
	return nil
}

// validOnlineIdentifier 接受 1..128 字节可见 ASCII，不裁剪或规范化连接地址。
func validOnlineIdentifier(identifier string) bool {
	if len(identifier) == 0 || len(identifier) > 128 {
		return false
	}
	for index := range identifier {
		if identifier[index] < 0x21 || identifier[index] > 0x7e {
			return false
		}
	}
	return true
}
