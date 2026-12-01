package table

import "time"

// Member 是牌桌向目录上报的成员身份。空座的 UserID 为 0。
type Member struct {
	UserID              uint64
	LoginID, Membership string
}

type route struct {
	tableID ID
	member  Member
}

type entry[Address any] struct {
	address Address
	count   int
	sealed  bool
	pending map[uint64]time.Time
}

// Directory 管理可选桌、成员路由和入座预留，由一个目录 Service 串行访问。
type Directory[Address any] struct {
	tables    map[ID]entry[Address]
	routes    map[uint64]route
	available AvailableTables
	seats     int
}

func NewDirectory[Address any](seats int) Directory[Address] {
	return Directory[Address]{
		tables:    make(map[ID]entry[Address]),
		routes:    make(map[uint64]route),
		available: NewAvailableTables(seats),
		seats:     seats,
	}
}

func (d *Directory[Address]) Len() int { return len(d.tables) }

// Add 登记刚创建的空桌，桌号由调用方生成。
func (d *Directory[Address]) Add(id ID, address Address) {
	if _, exists := d.tables[id]; id != "" && !exists {
		d.set(id, entry[Address]{address: address})
	}
}

func (d *Directory[Address]) Address(id ID) (Address, bool) {
	table, exists := d.tables[id]
	return table.address, exists
}

func (d *Directory[Address]) TableFor(uid uint64) ID {
	return d.routes[uid].tableID
}

// Pick 优先返回原桌，否则按当前选桌策略选一张等待桌。
func (d *Directory[Address]) Pick(uid uint64) ID {
	if id := d.TableFor(uid); id != "" {
		return id
	}
	return d.available.Pick()
}

// Reserve 为新成员占位，或刷新原成员在同桌的预留。
func (d *Directory[Address]) Reserve(id ID, member Member, deadline time.Time) bool {
	table, exists := d.tables[id]
	if !exists || member.UserID == 0 {
		return false
	}
	current := d.TableFor(member.UserID)
	if current == "" {
		if table.sealed || table.count >= d.seats {
			return false
		}
		table.count++
	} else if current != id {
		return false
	}
	if table.pending == nil {
		table.pending = make(map[uint64]time.Time)
	}
	table.pending[member.UserID] = deadline
	d.routes[member.UserID] = route{id, member}
	d.set(id, table)
	return true
}

func (d *Directory[Address]) Check(id ID, member Member, now time.Time) bool {
	if current, exists := d.routes[member.UserID]; !exists || current != (route{id, member}) {
		return false
	}
	deadline := d.tables[id].pending[member.UserID]
	return deadline.IsZero() || now.Before(deadline)
}

func (d *Directory[Address]) SetSealed(id ID, sealed bool) {
	if table, exists := d.tables[id]; exists {
		table.sealed = sealed
		d.set(id, table)
	}
}

// Release 返回原座是否可移除。更新过的预留仍在同一张桌时，原身份不能释放它。
func (d *Directory[Address]) Release(id ID, member Member) bool {
	current, exists := d.routes[member.UserID]
	if !exists || current.tableID != id {
		return true
	}
	if current.member != member {
		return false
	}
	table := d.tables[id]
	delete(d.routes, member.UserID)
	delete(table.pending, member.UserID)
	table.count--
	d.saveOccupied(id, table)
	return true
}

// Discard 删除已确认消失的桌及其全部成员路由。
func (d *Directory[Address]) Discard(id ID) {
	d.remove(id)
	for uid, current := range d.routes {
		if current.tableID == id {
			delete(d.routes, uid)
		}
	}
}

// Reconcile 用实际座位确认预留，释放过期占位，或恢复未完成换登录的原成员路由。
func (d *Directory[Address]) Reconcile(id ID, members []Member, now time.Time) bool {
	table, exists := d.tables[id]
	if !exists {
		return false
	}
	for uid, deadline := range table.pending {
		current := d.routes[uid]
		var actual Member
		for _, member := range members {
			if member.UserID == uid {
				actual = member
				break
			}
		}
		if actual == current.member {
			delete(table.pending, uid)
			continue
		}
		if now.Before(deadline) {
			continue
		}
		if actual.UserID != 0 {
			d.routes[uid] = route{id, actual}
		} else {
			delete(d.routes, uid)
			table.count--
		}
		delete(table.pending, uid)
	}
	return d.saveOccupied(id, table)
}

func (d *Directory[Address]) saveOccupied(id ID, table entry[Address]) bool {
	if table.count == 0 {
		d.remove(id)
		return false
	}
	d.set(id, table)
	return true
}

func (d *Directory[Address]) set(id ID, table entry[Address]) {
	if previous, exists := d.tables[id]; exists {
		d.available.Remove(id, previous.count)
	}
	d.tables[id] = table
	if !table.sealed {
		d.available.Add(id, table.count)
	}
}

func (d *Directory[Address]) remove(id ID) {
	if table, exists := d.tables[id]; exists {
		d.available.Remove(id, table.count)
		delete(d.tables, id)
	}
}
