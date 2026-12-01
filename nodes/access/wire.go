package main

import (
	"encoding/json"
	"maps"

	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// actionResult 只接受后端明确返回 true 的动作确认。
func actionResult(value any, err error) error {
	if err != nil {
		return err
	}
	if value != true {
		return errInvalidBackendReply
	}
	return nil
}

// clientMessage 仅在客户端协议边界转换已有内部快照，不改变 Cluster 参数和类型。
// encoding/json 直接写整数十进制，protojson 直接解析到 int64/uint64，不经过 float64。
func clientMessage(value any, message proto.Message) error {
	if _, ok := value.(map[string]any); !ok {
		return errInvalidBackendReply
	}
	contents, err := json.Marshal(value)
	if err != nil {
		return errInvalidBackendReply
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(contents, message); err != nil {
		return errInvalidBackendReply
	}
	return nil
}

// tableSnapshotFields 拆出公共桌信息，游戏字段随 Protobuf oneof 返回。
func tableSnapshotFields(fields map[string]any, game string) (header, detail map[string]any) {
	detail = maps.Clone(fields)
	header = map[string]any{game: detail}
	for _, key := range []string{"table_id", "seat", "phase", "players", "revision"} {
		if value, ok := detail[key]; ok {
			header[key] = value
			delete(detail, key)
		}
	}
	return header, detail
}

func clientMoleSnapshot(value any) (*demopb.TableSnapshot, error) {
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errInvalidBackendReply
	}
	header, detail := tableSnapshotFields(fields, "mole")
	delete(detail, "silver")
	snapshot := &demopb.TableSnapshot{}
	header["phase"] = "playing"
	if err := clientMessage(header, snapshot); err != nil {
		return nil, err
	}
	if snapshot.TableId == "" {
		return nil, errInvalidBackendReply
	}
	return snapshot, nil
}

func clientHit(value any) (*demopb.Hit, error) {
	hit := &demopb.Hit{}
	if err := clientMessage(value, hit); err != nil {
		return nil, err
	}
	if hit.HitId == "" || hit.ActionId == "" || (hit.Status != "accepted" && hit.Status != "rejected") {
		return nil, errInvalidBackendReply
	}
	return hit, nil
}

func clientBalance(value any) (*demopb.Balance, error) {
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errInvalidBackendReply
	}
	amount, amountOK := fields["balance"].(int64)
	available, availableOK := fields["available"].(int64)
	revision, revisionOK := fields["revision"].(uint64)
	if !amountOK || amount < 0 || !availableOK || available < 0 || !revisionOK || revision == 0 {
		return nil, errInvalidBackendReply
	}
	confirmedAmount, hasAmount := fields["confirmed_balance"]
	confirmedVersion, hasVersion := fields["version"]
	if hasAmount != hasVersion {
		return nil, errInvalidBackendReply
	}
	balance := &demopb.Balance{}
	if err := clientMessage(value, balance); err != nil {
		return nil, err
	}
	if hasAmount {
		confirmed, amountOK := confirmedAmount.(int64)
		version, versionOK := confirmedVersion.(uint64)
		if !amountOK || confirmed < 0 || !versionOK {
			return nil, errInvalidBackendReply
		}
		balance.Confirmed = &demopb.ConfirmedSilver{Amount: confirmed, Version: version}
	}
	return balance, nil
}
