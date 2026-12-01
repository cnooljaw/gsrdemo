package main

import (
	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsrdemo/common/table"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

// matchesEvent 过滤旧连接、旧桌事件，并检查当前连接收到的公共字段。
func (landlord *comLandlord) matchesEvent(login string, payload map[string]any) (bool, error) {
	identity := landlord.deps.Identity()
	if identity.UserID == 0 || login != identity.LoginID || !landlord.Entered() {
		return false, nil
	}
	tableID, tableOK := payload["table_id"].(string)
	revision, revisionOK := payload["revision"].(uint64)
	if !tableOK || tableID == "" || !revisionOK || revision == 0 {
		return false, errInvalidBackendReply
	}
	return table.ID(tableID) == landlord.tableID, nil
}

func (landlord *comLandlord) pushEvent(payload map[string]any, id demopb.MsgId, message proto.Message) error {
	if err := clientMessage(payload, message); err != nil {
		return err
	}
	return landlord.deps.Push(uint32(id), message)
}

// pushUserEvent 发送带有动作玩家 UserID 的桌内事件。
func (landlord *comLandlord) pushUserEvent(login string, payload map[string]any, id demopb.MsgId, message proto.Message) error {
	if matches, err := landlord.matchesEvent(login, payload); !matches {
		return err
	}
	if userID, ok := payload["user_id"].(uint64); !ok || userID == 0 {
		return errInvalidBackendReply
	}
	return landlord.pushEvent(payload, id, message)
}

func (landlord *comLandlord) handleSeatPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	return landlord.pushUserEvent(login, payload, demopb.MsgId_S2C_LANDLORD_SEAT_PUSH, &demopb.LandlordSeatPush{})
}

func (landlord *comLandlord) handleReadyPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	return landlord.pushUserEvent(login, payload, demopb.MsgId_S2C_LANDLORD_READY_PUSH, &demopb.LandlordReadyPush{})
}

func (landlord *comLandlord) handleDealPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := landlord.matchesEvent(login, payload); !matches {
		return err
	}
	if hand, ok := payload["hand"].([]any); !ok || len(hand) != 17 {
		return errInvalidBackendReply
	}
	return landlord.pushEvent(payload, demopb.MsgId_S2C_LANDLORD_DEAL_PUSH, &demopb.LandlordDealPush{})
}

func (landlord *comLandlord) handleBidPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	return landlord.pushUserEvent(login, payload, demopb.MsgId_S2C_LANDLORD_BID_PUSH, &demopb.LandlordBidPush{})
}

func (landlord *comLandlord) handlePlayPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	return landlord.pushUserEvent(login, payload, demopb.MsgId_S2C_LANDLORD_PLAY_PUSH, &demopb.LandlordPlayPush{})
}

func (landlord *comLandlord) handleSettlementPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := landlord.matchesEvent(login, payload); !matches {
		return err
	}
	settlement, ok := payload["settlement"].(map[string]any)
	operationID, validID := settlement["operation_id"].(string)
	if !ok || settlement["status"] != "committed" || !validID || operationID == "" {
		return errInvalidBackendReply
	}
	return landlord.pushEvent(payload, demopb.MsgId_S2C_LANDLORD_SETTLEMENT_PUSH, &demopb.LandlordSettlementPush{})
}

func (landlord *comLandlord) handleTrusteePush(_ gsr.CommandContext, login string, payload map[string]any) error {
	return landlord.pushUserEvent(login, payload, demopb.MsgId_S2C_LANDLORD_TRUSTEE_PUSH, &demopb.LandlordTrusteePush{})
}

func (landlord *comLandlord) handleTurnPush(_ gsr.CommandContext, login string, payload map[string]any) error {
	if matches, err := landlord.matchesEvent(login, payload); !matches {
		return err
	}
	if turn, ok := payload["turn"].(uint64); !ok || turn == 0 {
		return errInvalidBackendReply
	}
	return landlord.pushEvent(payload, demopb.MsgId_S2C_LANDLORD_TURN_PUSH, &demopb.LandlordTurnPush{})
}
