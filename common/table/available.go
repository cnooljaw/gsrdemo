package table

// AvailableTables 按占位人数索引可加入的桌。桌状态及索引更新由同一个 Service 管理。
type AvailableTables struct {
	byOccupancy []map[ID]struct{}
}

func NewAvailableTables(seats int) AvailableTables {
	tables := AvailableTables{byOccupancy: make([]map[ID]struct{}, seats)}
	for occupied := range tables.byOccupancy {
		tables.byOccupancy[occupied] = make(map[ID]struct{})
	}
	return tables
}

// Add 只接纳还有空位的桌。人数变化时，调用方先按原人数移除旧索引。
func (tables *AvailableTables) Add(id ID, occupied int) {
	if id != "" && occupied >= 0 && occupied < len(tables.byOccupancy) {
		tables.byOccupancy[occupied][id] = struct{}{}
	}
}

func (tables *AvailableTables) Remove(id ID, occupied int) {
	if occupied >= 0 && occupied < len(tables.byOccupancy) {
		delete(tables.byOccupancy[occupied], id)
	}
}

// Pick 优先补人数最多的桌，同人数任选。无可用桌时返回空 ID。
func (tables *AvailableTables) Pick() ID {
	for occupied := len(tables.byOccupancy) - 1; occupied >= 0; occupied-- {
		for id := range tables.byOccupancy[occupied] {
			return id
		}
	}
	return ""
}
