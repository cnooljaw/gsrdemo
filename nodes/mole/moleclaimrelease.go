package main

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
)

const (
	moleReleaseSettledClaimsCommand runtime.CommandID = 4  // Entry
	moleClaimsReleasedCommand       runtime.CommandID = 14 // MoleService
	moleClaimSweepPeriod                              = 200 * time.Millisecond
	moleClaimSweepBudget                              = 40 * time.Millisecond
	maxClaimSweep                                     = 64
)

var errMoleSettlementPending = runtime.NewStatusError(runtime.ErrorClassDomain, "mole.settlement_pending", "mole settlement or claim release is pending")

type moleClaim struct {
	userID uint64
	id     string
}

// sweepClaims 只移交已结清的占用快照，确认前保留原 ClaimID，等待下次重试。
func (service *moleService) sweepClaims(self gsr.ServiceContext, now time.Time) {
	if len(service.heldClaims) == 0 || now.Before(service.nextClaimSweep) {
		return
	}
	service.nextClaimSweep = now.Add(moleClaimSweepPeriod)
	var ready []moleClaim
	for userID, id := range service.heldClaims {
		if !service.accounting.hasPending(userID) {
			ready = append(ready, moleClaim{userID: userID, id: id})
			if len(ready) == maxClaimSweep {
				break
			}
		}
	}
	if len(ready) != 0 {
		if err := self.SendName(moleEntryName, moleReleaseSettledClaimsCommand, ready); err != nil {
			logMoleError(self, "地鼠结算后释放占用未接纳", err)
		}
	}
}

func (service *moleEntryService) handleReleaseSettledClaims(self gsr.CommandContext, claims []moleClaim) error {
	if self.Source() == 0 {
		return runtime.ErrUnknownCommand
	}
	ctx, cancel := context.WithTimeout(context.Background(), moleClaimSweepBudget)
	defer cancel()
	released := 0
	var err error
	for _, claim := range claims {
		if err = service.releaseClaim(ctx, self, claim); err != nil {
			break
		}
		released++
	}
	if released == 0 {
		return err
	}
	return errors.Join(err, self.SendName(moleServiceName, moleClaimsReleasedCommand, slices.Clone(claims[:released])))
}

func (service *moleService) handleClaimsReleased(self gsr.CommandContext, claims []moleClaim) error {
	if self.Source() == 0 {
		return runtime.ErrUnknownCommand
	}
	for _, claim := range claims {
		if service.heldClaims[claim.userID] == claim.id {
			delete(service.heldClaims, claim.userID)
		}
	}
	return nil
}
