package main

import (
	"context"
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/cnooljaw/gsrdemo/common/rpc/settlementread"
)

// Entry 协调身份、游戏占用和缺失余额；不持有桌内成员或账务状态。
//
//rpc:service moleentry public name=moleEntryName
const (
	moleEntryName                          = "mole-entry"
	moleEnterCommand     runtime.CommandID = 1
	moleEnterGameCommand runtime.CommandID = 2
	moleLeaveGameCommand runtime.CommandID = 3
)

type moleEntryService struct {
	settlementNode cluster.NodeID
	dispatcher     *gsr.Dispatcher
}

var _ gsr.Service = (*moleEntryService)(nil)

func newMoleEntryService(settlementNode cluster.NodeID) *moleEntryService {
	service := &moleEntryService{settlementNode: settlementNode}
	service.dispatcher = gsr.MustDispatcher(map[runtime.CommandID]any{
		moleEnterCommand:     service.handleEnter,
		moleEnterGameCommand: service.handleEnterGame,
		moleLeaveGameCommand: service.handleLeaveGame,
	})
	return service
}
func (*moleEntryService) OnStart(context.Context, gsr.ServiceContext) error { return nil }
func (*moleEntryService) OnStop(context.Context) error                      { return nil }
func (service *moleEntryService) Handle(self gsr.CommandContext, command runtime.CommandID, args ...any) (any, error) {
	return service.dispatcher.Handle(self, command, args...)
}
func (service *moleEntryService) handleEnter(self gsr.CommandContext, userID uint64, loginID, accessNode, agentName string) (map[string]any, error) {
	return service.enter(self, userID, loginID, accessNode, agentName, "", false)
}

func (service *moleEntryService) handleEnterGame(self gsr.CommandContext, userID uint64, loginID, accessNode, agentName, claimID string, resumeOnly bool) (map[string]any, error) {
	if !validMoleIdentifier(claimID) {
		return nil, errInvalidMoleInput
	}
	value, err := service.enter(self, userID, loginID, accessNode, agentName, claimID, resumeOnly)
	if errors.Is(err, errMoleOriginalTableGone) {
		if releaseErr := releaseGameClaim(self, userID, claimID); releaseErr != nil {
			return nil, releaseErr
		}
	}
	return value, err
}

func (service *moleEntryService) enter(self gsr.CommandContext, userID uint64, loginID, accessNode, agentName, claimID string, resumeOnly bool) (map[string]any, error) {
	if !validMember(userID, loginID, accessNode, agentName) {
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
	if claimID != "" {
		value, err := callOnline(self, onlinerpc.GetGameCommand, userID, loginID)
		if err != nil {
			return nil, err
		}
		claim, _ := value.(map[string]any)
		if claim["game"] != moleServiceName || claim["game_node"] != moleServiceName || claim["claim_id"] != claimID {
			return nil, errMoleClaimMismatch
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

func (service *moleEntryService) handleLeaveGame(self gsr.CommandContext, userID uint64, loginID, claimID string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	value, err := self.CallName(ctx, moleServiceName, moleLeaveGameLocalCommand, userID, loginID, claimID)
	cancel()
	if err != nil {
		return false, err
	}
	if value != true {
		return false, errAccountingUnavailable
	}
	if err := releaseGameClaim(self, userID, claimID); err != nil {
		return false, err
	}
	return true, nil
}

func callOnline(self gsr.ServiceContext, command runtime.CommandID, args ...any) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), moleCallTimeout)
	defer cancel()
	return self.Cluster().Call(ctx, "online", onlinerpc.ServiceName, command, args...)
}

func releaseGameClaim(self gsr.ServiceContext, userID uint64, claimID string) error {
	value, err := callOnline(self, onlinerpc.ReleaseGameCommand, userID, moleServiceName, moleServiceName, claimID)
	if err != nil {
		return err
	}
	// false 表示原占用已不存在；迟到的离开不能影响其他占用。
	if _, ok := value.(bool); !ok {
		return errMoleOnlineUnavailable
	}
	return nil
}
