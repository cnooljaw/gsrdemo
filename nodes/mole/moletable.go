package main

import (
	"container/list"
	"errors"
	"time"

	"github.com/cnooljaw/gsrdemo/common/table"
)

type moleMember struct {
	UserID     uint64
	LoginID    string
	AccessNode string
	AgentName  string
	ClaimID    string
	Seat       int64
}

// moleTable 是 MoleService 私有桌对象，没有独立邮箱或生命周期。
type moleTable struct {
	game         attackGame
	members      map[uint64]moleMember
	nextSpawnAt  time.Time
	spawnElement *list.Element
}

func newMoleTable(tableID table.ID, now time.Time) *moleTable {
	currentTable := &moleTable{game: newAttackGame(tableID), members: make(map[uint64]moleMember), nextSpawnAt: now.Add(spawnPeriod)}
	currentTable.game.spawn(now)
	return currentTable
}
func (currentTable *moleTable) view(userID uint64) map[string]any {
	view := currentTable.game.view(time.Now(), userID)
	players := make([]any, 0, len(currentTable.members))
	for _, member := range currentTable.members {
		players = append(players, map[string]any{"user_id": member.UserID, "seat": member.Seat})
	}
	view["players"], view["seat"] = players, currentTable.members[userID].Seat
	return view
}
func (currentTable *moleTable) hit(accounting *moleAccounting, userID uint64, loginID, actionID string, sequence uint64, hole int64, draining bool) (map[string]any, error) {
	if !validMoleIdentifier(actionID) {
		return nil, errInvalidMoleInput
	}
	record, repeated, err := currentTable.game.hit(time.Now(), userID, loginID, actionID, sequence, hole, draining)
	if err != nil {
		return nil, err
	}
	if record.Status == "accepted" {
		return record.Result.snapshot(), nil
	}
	if record.Status == "rejected" {
		return record.Result.Event.snapshot("rejected"), nil
	}
	result, err := accounting.accept(record.Result.Event, repeated)
	if err != nil {
		if errors.Is(err, errInvalidMoleInput) || errors.Is(err, errMoleConflict) || errors.Is(err, errMoleBusy) || errors.Is(err, errAccountingUnavailable) || errors.Is(err, errInsufficientSilver) {
			currentTable.game.finish(record, "rejected", time.Now())
		}
		return nil, err
	}
	if err := currentTable.game.acceptHit(record, result, time.Now()); err != nil {
		return nil, err
	}
	return result.snapshot(), nil
}
