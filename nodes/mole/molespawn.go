package main

import (
	"time"

	"github.com/cnooljaw/gsr"
)

const (
	maxMoleRefreshTables = 128
	moleRefreshBudget    = 2 * time.Millisecond
)

func (service *moleService) addTable(currentTable *moleTable) {
	service.tables[currentTable.game.tableID] = currentTable
	currentTable.spawnElement = service.spawnOrder.PushBack(currentTable)
}

func (service *moleService) removeTable(currentTable *moleTable) {
	service.spawnOrder.Remove(currentTable.spawnElement)
	currentTable.spawnElement = nil
	delete(service.tables, currentTable.game.tableID)
}

func (service *moleService) handleRefresh(self gsr.CommandContext) error {
	if self.Source() != self.Self() {
		return errInvalidMoleInput
	}
	if !service.refreshQueued {
		return nil
	}
	service.refreshQueued = false
	if !service.draining {
		service.refreshTables(self)
	}
	return nil
}

// refreshTables 每批有桌数上限和软时间预算；单桌完成后让出邮箱，不把预算当作抢占或硬超时。
func (service *moleService) refreshTables(self gsr.ServiceContext) {
	deadline := time.Now().Add(moleRefreshBudget)
	for range maxMoleRefreshTables {
		first := service.spawnOrder.Front()
		if first == nil {
			return
		}
		currentTable, now := first.Value.(*moleTable), time.Now()
		if now.Before(currentTable.nextSpawnAt) {
			return
		}
		currentTable.game.spawn(now)
		currentTable.nextSpawnAt = now.Add(spawnPeriod)
		// 所有桌的周期相同；新截止时间不早于尾部，移动到尾部即可保持到期顺序。
		service.spawnOrder.MoveToBack(first)
		service.broadcast(self, currentTable)
		if !time.Now().Before(deadline) {
			break
		}
	}
	first := service.spawnOrder.Front()
	if first == nil || time.Now().Before(first.Value.(*moleTable).nextSpawnAt) {
		return
	}
	if err := self.Send(self.Self(), moleRefreshCommand); err == nil {
		service.refreshQueued = true
	}
	// 未接纳时不留下虚假的在途标记，下一次 Pulse 会重新安排到期工作。
}
