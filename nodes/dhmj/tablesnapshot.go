package main

import "time"

func (service *attackService) snapshot(seat int) map[string]any {
	members := make([]any, 0, seatCount)
	for i, player := range service.players {
		if player.UserID != 0 {
			members = append(members, map[string]any{"user_id": player.UserID, "seat": int64(i), "ready": player.ready})
		}
	}
	reply := map[string]any{"table_id": string(service.tableID), "seat": int64(seat), "players": members}
	if !service.started {
		reply["phase"] = "waiting"
		reply["revision"] = service.game.revision
		return reply
	}
	game := &service.game
	state := game.currentTurn()
	reply["phase"] = "playing"
	if game.end != nil {
		reply["phase"] = "finished"
		reply["round_end"] = game.end.wire()
		if settlement := service.settlement; settlement != nil {
			reply["settlement"] = map[string]any{"operation_id": settlement.operation.ID, "status": "pending"}
			if settlement.receipt != nil {
				reply["settlement"] = settlement.receipt[seat].wire(settlement.operation.ID)
			}
		}
	}
	reply["hand"] = wireTiles(game.hands[seat])
	reply["dealer_seat"], reply["remaining"] = int64(game.dealer), int64(game.remaining())
	reply["active_seat"], reply["turn"], reply["window_id"] = int64(state.active), state.turn, state.windowID
	reply["revision"] = game.revision
	reply["server_ms"], reply["deadline_ms"] = time.Now().UnixMilli(), int64(0)
	if !state.deadline.IsZero() {
		reply["deadline_ms"] = state.deadline.UnixMilli()
	}
	discards, handCounts, trustees := make([]any, seatCount), make([]any, seatCount), make([]any, seatCount)
	seatTiles := make([]any, seatCount)
	for i := range seatCount {
		discards[i] = wireTiles(game.out[i])
		handCounts[i] = int64(len(game.hands[i]))
		trustees[i] = game.trustees[i]
		melds := make([]any, 0, len(game.melds[i]))
		for _, meld := range game.melds[i] {
			melds = append(melds, meld.wire())
		}
		seatTiles[i] = map[string]any{"melds": melds, "flowers": wireTiles(game.flowers[i])}
	}
	reply["discards"], reply["hand_counts"], reply["trustees"] = discards, handCounts, trustees
	reply["seat_tiles"] = seatTiles
	reply["window_tile"] = int64(state.windowTile)
	reply["offers"] = wireOffers(game.offersFor(seat))
	reply["operation_phase"], reply["rob_kong"], reply["can_discard"] = state.phase, state.robKong, state.discard && seat == state.active
	selfAction := state.self && seat == state.active
	reply["self_action"] = selfAction
	var canWin bool
	var concealed, added []byte
	if selfAction {
		canWin, concealed, added = game.selfOptions(seat)
	}
	reply["can_self_win"] = canWin
	reply["concealed_kongs"], reply["added_kongs"] = wireTiles(concealed), wireTiles(added)
	return reply
}

func (m meld) wire() map[string]any {
	var kind string
	switch m.action {
	case eatRight, eatMiddle, eatLeft:
		kind = "eat"
	case pong:
		kind = "pong"
	case directKong:
		kind = "direct_kong"
	case concealedKong:
		kind = "concealed_kong"
	case addedKong:
		kind = "added_kong"
	}
	return map[string]any{"kind": kind, "source_seat": int64(m.source), "tiles": wireTiles(m.tiles)}
}

func wireTiles(tiles []byte) []any {
	result := make([]any, len(tiles))
	for i, tile := range tiles {
		result[i] = int64(tile)
	}
	return result
}
