package main

import (
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
)

var errInvalidActionInput = runtime.NewStatusError(runtime.ErrorClassDomain, "dhmj.invalid_action", "非法麻将动作参数")

func (service *attackService) playerSeat(uid uint64, login string) (int, error) {
	for seat, user := range service.users {
		if user == uid && uid != 0 && login != "" && service.logins[seat] == login {
			return seat, nil
		}
	}
	return -1, errStaleLogin
}

func playableTile(value int64) (byte, bool) {
	if value < 1 || value > 0x37 {
		return 0, false
	}
	tile := byte(value)
	_, ok := countHand([]byte{tile})
	return tile, ok
}

func (service *attackService) playerDiscard(self gsr.CommandContext, uid uint64, login string, turn uint64, value int64) (bool, error) {
	tile, valid := playableTile(value)
	if !valid {
		return false, errInvalidActionInput
	}
	seat, err := service.playerSeat(uid, login)
	if err != nil {
		return false, err
	}
	return service.actionResult(self, service.game.discard(seat, turn, tile, time.Now()))
}

func (service *attackService) playerRespond(self gsr.CommandContext, uid uint64, login string, windowID uint64, action int64) (bool, error) {
	if action < int64(eatRight) || action > int64(pass) {
		return false, errInvalidActionInput
	}
	seat, err := service.playerSeat(uid, login)
	if err != nil {
		return false, err
	}
	return service.actionResult(self, service.game.respond(seat, windowID, responseAction(action), time.Now()))
}

func (service *attackService) playerSelfWin(self gsr.CommandContext, uid uint64, login string, turn uint64) (bool, error) {
	seat, err := service.playerSeat(uid, login)
	if err != nil {
		return false, err
	}
	return service.actionResult(self, service.game.selfWin(seat, turn, time.Now()))
}

func (service *attackService) playerKong(self gsr.CommandContext, uid uint64, login string, turn uint64, value int64) (bool, error) {
	tile, valid := playableTile(value)
	if !valid {
		return false, errInvalidActionInput
	}
	seat, err := service.playerSeat(uid, login)
	if err != nil {
		return false, err
	}
	return service.actionResult(self, service.game.declareKong(seat, turn, tile, time.Now()))
}

func (service *attackService) playerPassSelf(self gsr.CommandContext, uid uint64, login string, turn uint64) (bool, error) {
	seat, err := service.playerSeat(uid, login)
	if err != nil {
		return false, err
	}
	return service.actionResult(self, service.game.passSelf(seat, turn, time.Now()))
}

func (service *attackService) playerTrustee(self gsr.CommandContext, uid uint64, login string, enabled bool) (bool, error) {
	seat, err := service.playerSeat(uid, login)
	if err != nil {
		return false, err
	}
	return service.handleTrustee(self, seat, enabled)
}
