package table

// FindSeat 返回用户所在的座位。用户 ID 为 0 时查找第一个空位。
// 座位和玩家数据仍由调用方的 Service 持有和修改。
func FindSeat[Player any](players []Player, userID uint64, occupant func(Player) uint64) (int, bool) {
	for seat, player := range players {
		if occupant(player) == userID {
			return seat, true
		}
	}
	return -1, false
}
