package main

import (
	"context"
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/rpc/settlementread"
)

const gameName = "mole"

//rpc:service moleentry public name=roomServiceName
const (
	roomServiceName                        = "mole-entry"
	moleEnterGameCommand runtime.CommandID = 2
	moleLeaveGameCommand runtime.CommandID = 3
)

// roomService 管理房间分配，协调入桌、占用释放及缺失余额的查询。
type roomService struct {
	room           gamenode.Room
	settlementNode cluster.NodeID
	dispatcher     *gsr.Dispatcher
}

var _ gsr.Service = (*roomService)(nil)

func newRoomService(node, settlementNode cluster.NodeID, roomID, instance string) *roomService {
	service := &roomService{
		room:           gamenode.Room{Game: gameName, ID: roomID, Node: node, Instance: instance, Mode: gamenode.Standby},
		settlementNode: settlementNode,
	}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		moleEnterGameCommand:            service.handleEnterGame,
		moleLeaveGameCommand:            service.handleLeaveGame,
		moleReleaseSettledClaimsCommand: service.handleReleaseSettledClaims,
		moleRefreshRoomCommand:          service.handleRefreshRoom,

		gamenode.CheckRoomTargetCommand: service.handleCheckRoomTarget,
		gamenode.GetRoomStatusCommand:   service.handleGetRoomStatus,
	})
	return service
}
func (service *roomService) OnStart(_ context.Context, self gsr.ServiceContext) error {
	return service.room.Refresh(self, moleCallTimeout)
}
func (*roomService) OnStop(context.Context) error { return nil }
func (service *roomService) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	return service.dispatcher.Handle(self, command, args...)
}
func (service *roomService) handleEnterGame(self gsr.CommandContext, userID uint64, loginID, accessNode, agentName, claimID string, resumeOnly bool) (map[string]any, error) {
	if !validMember(userID, loginID, accessNode, agentName) || !validMoleIdentifier(claimID) {
		return nil, errInvalidMoleInput
	}
	location, err := callOnline(self, onlinerpc.LookupCommand, userID)
	if err != nil {
		return nil, errMoleOnlineUnavailable
	}
	current, ok := location.(map[string]any)
	if !ok || current["login_id"] != loginID || current["access_node"] != accessNode || current["agent_name"] != agentName {
		return nil, errMoleStaleLogin
	}
	value, err := callOnline(self, onlinerpc.GetGameCommand, userID, loginID)
	if err != nil {
		return nil, err
	}
	claim, _ := value.(map[string]any)
	if claim["game"] != gameName || claim["game_node"] != string(service.room.Node) || claim["claim_id"] != claimID ||
		claim["instance_id"] != service.room.Instance || claim["room_id"] != service.room.ID {
		return nil, errMoleClaimMismatch
	}
	if service.room.Mode == gamenode.Standby {
		if err := service.room.Refresh(self, moleCallTimeout); err != nil {
			return nil, err
		}
		if !service.room.AdmitsNewTables() {
			return nil, errMoleRoomUnavailable
		}
	}
	if service.room.Mode == gamenode.Draining {
		if _, err := service.roomProgress(self, true); err != nil {
			return nil, err
		}
	}
	var seed map[string]any
	for attempt := 0; attempt < 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
		value, callErr := self.CallName(ctx, moleServiceName, moleJoinTableCommand, userID, loginID, accessNode, agentName, seed, claimID, resumeOnly)
		cancel()
		if callErr == nil {
			snapshot, ok := value.(map[string]any)
			if !ok {
				return nil, errAccountingUnavailable
			}
			return snapshot, nil
		}
		if errors.Is(callErr, errMoleOriginalTableGone) {
			if err := service.releaseGameClaim(self, userID, claimID); err != nil {
				return nil, err
			}
			return nil, callErr
		}
		if !errors.Is(callErr, errMoleBalanceRequired) || attempt != 0 {
			if errors.Is(callErr, context.DeadlineExceeded) {
				return nil, runtime.ErrCallTimeout
			}
			return nil, callErr
		}
		// 首次 Enter 缺余额时没有修改任何成员、桌或账户；查询失败无需回滚。
		ctx, cancel = context.WithTimeout(context.Background(), moleCallTimeout)
		value, err = self.Cluster().Call(ctx, service.settlementNode, settlementread.ServiceName, settlementread.GetBalanceCommand, userID)
		cancel()
		if err != nil {
			return nil, errAccountingUnavailable
		}
		balance, err := decodeBalance(value)
		if err != nil {
			return nil, err
		}
		seed = balance.snapshot()
	}
	return nil, errAccountingUnavailable
}

func (service *roomService) handleLeaveGame(self gsr.CommandContext, userID uint64, loginID, claimID string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	value, err := self.CallName(ctx, moleServiceName, moleLeaveGameLocalCommand, userID, loginID, claimID)
	cancel()
	if err != nil {
		return false, err
	}
	releaseNow, ok := value.(bool)
	if !ok {
		return false, errAccountingUnavailable
	}
	if releaseNow {
		if err := service.releaseGameClaim(self, userID, claimID); err != nil {
			return false, err
		}
		if err := self.SendName(moleServiceName, moleClaimsReleasedCommand, []moleClaim{{userID: userID, id: claimID}}); err != nil {
			logMoleError(self, "地鼠占用释放确认未接纳", err)
		}
	}
	return true, nil
}

func callOnline(self gsr.ServiceContext, command runtime.CommandID, args ...any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	defer cancel()
	return self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, command, args...)
}

func (service *roomService) releaseGameClaim(self gsr.ServiceContext, userID uint64, claimID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	defer cancel()
	return service.releaseClaim(ctx, self, moleClaim{userID: userID, id: claimID})
}

func (service *roomService) releaseClaim(ctx context.Context, self gsr.ServiceContext, claim moleClaim) error {
	value, err := self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, onlinerpc.ReleaseGameCommand,
		claim.userID, gameName, string(service.room.Node), claim.id)
	if err != nil {
		return err
	}
	// false 表示原占用已不存在；迟到的离开不能影响其他占用。
	if _, ok := value.(bool); !ok {
		return errMoleOnlineUnavailable
	}
	return nil
}
