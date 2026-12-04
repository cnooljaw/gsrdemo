package table

import (
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
)

// Stage 由牌桌上报。Cleared 表示座位和待结算已清理，服务仍可能在退出途中。
type Stage uint8

const (
	Waiting Stage = iota
	Playing
	Settling
	Cleaning
	Cleared
)

func (stage Stage) Valid() bool { return stage <= Cleared }

type liveTable struct {
	address runtime.ServiceID
	stage   Stage
}

// LiveTables 由目录 Service 持有。桌的选桌路由移除后，仍跟踪该桌直至服务退出。
type LiveTables struct {
	tables     map[ID]liveTable
	unverified bool
}

func (live *LiveTables) Track(id ID, address runtime.ServiceID) {
	if live.tables == nil {
		live.tables = make(map[ID]liveTable)
	}
	live.tables[id] = liveTable{address: address, stage: Waiting}
}

func (live *LiveTables) Address(id ID) (runtime.ServiceID, bool) {
	current, tracked := live.tables[id]
	return current.address, tracked
}

// Report 保存已校验的阶段。目录仍有预留时，空桌上报 Cleared 只能记作等待。
func (live *LiveTables) Report(id ID, stage Stage, occupied bool) {
	current, tracked := live.tables[id]
	if !tracked {
		return
	}
	if occupied && stage == Cleared {
		stage = Waiting
	}
	current.stage = stage
	live.tables[id] = current
}

// Sweep 唤醒排空或已移除选桌路由的活桌，仅在框架确认服务已消失后移除跟踪。
func (live *LiveTables) Sweep(self gsr.ServiceContext, directory *Directory[runtime.ServiceID], tick runtime.CommandID, draining bool) {
	for id, current := range live.tables {
		if _, exists := directory.Address(id); exists && !draining {
			continue
		}
		err := self.Send(current.address, tick)
		if !errors.Is(err, runtime.ErrServiceClosed) && !errors.Is(err, runtime.ErrServiceNotFound) {
			continue
		}
		if current.stage != Cleared {
			live.unverified = true
			_ = self.Logger().Error("牌桌退出前未确认已清理", "table_id", string(id))
		}
		directory.Discard(id)
		delete(live.tables, id)
	}
}

func (live *LiveTables) DrainUnverified() bool { return live.unverified }

func (live *LiveTables) Drained() bool { return len(live.tables) == 0 && !live.unverified }

type StageCounts struct {
	Waiting, Playing, Settling, Cleaning uint64
}

func (live *LiveTables) Counts() StageCounts {
	var counts [Cleared + 1]uint64
	for _, current := range live.tables {
		counts[current.stage]++
	}
	return StageCounts{
		Waiting: counts[Waiting], Playing: counts[Playing], Settling: counts[Settling],
		Cleaning: counts[Cleaning] + counts[Cleared],
	}
}
