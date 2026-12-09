package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/redis/go-redis/v9"
)

var (
	errRoomUnavailable        = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_unavailable", "room has no active game node")
	errRoomGameMismatch       = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_game_mismatch", "room belongs to another game")
	errRoomRouteChanged       = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_route_changed", "room route revision has changed")
	errRoomTargetChanged      = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_target_changed", "target game node instance has changed")
	errRoomDrainPending       = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_drain_pending", "previous game node is still draining")
	errRoomDrainSourceChanged = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_drain_source_changed", "drain confirmation does not match the previous instance")
)

// 原子核对目标实例和上一轮排空，再切换接客节点并记录本次操作。
var switchRoomNode = redis.NewScript(`
local owner = redis.call('HGET', KEYS[1], 'game')
if owner and owner ~= ARGV[7] then return -3 end
local revision = redis.call('HGET', KEYS[1], 'revision') or '0'
if revision ~= ARGV[1] then return 0 end
local instance = redis.call('GET', KEYS[2])
if not instance then return -1 end
if instance ~= ARGV[3] then return -2 end
if redis.call('GET', KEYS[3]) ~= ARGV[8] then return -4 end
local previousNode = redis.call('HGET', KEYS[1], 'node') or ''
if previousNode == ARGV[2] then return revision end
local drainingNode = redis.call('HGET', KEYS[1], 'previous_node') or ''
local drainingInstance = redis.call('HGET', KEYS[1], 'previous_instance') or ''
local drainedAt = redis.call('HGET', KEYS[1], 'drained_at_ms') or '0'
if drainingNode ~= '' and drainingInstance ~= '' and drainedAt == '0' and
    redis.call('GET', ARGV[6] .. ':lease:' .. drainingNode) == drainingInstance then return -5 end
local previousInstance = ''
if previousNode ~= '' then
    previousInstance = redis.call('GET', ARGV[6] .. ':node:' .. previousNode) or ''
end
redis.call('HINCRBY', KEYS[1], 'revision', 1)
redis.call('HSET', KEYS[1], 'game', ARGV[7], 'node', ARGV[2], 'instance', instance,
    'previous_node', previousNode, 'previous_instance', previousInstance,
    'operator', ARGV[4], 'switched_at_ms', ARGV[5], 'drained_at_ms', '0')
return redis.call('HGET', KEYS[1], 'revision')
`)

var confirmRoomDrain = redis.NewScript(`
local owner = redis.call('HGET', KEYS[1], 'game')
if not owner then return 0 end
if owner ~= ARGV[5] then return -3 end
if redis.call('HGET', KEYS[1], 'revision') ~= ARGV[1] then return 0 end
if redis.call('HGET', KEYS[1], 'previous_node') ~= ARGV[2] or
    redis.call('HGET', KEYS[1], 'previous_instance') ~= ARGV[3] then return -1 end
local confirmed = redis.call('HGET', KEYS[1], 'drained_at_ms')
if confirmed and confirmed ~= '0' then return confirmed end
if redis.call('GET', KEYS[2]) ~= ARGV[3] then return -2 end
redis.call('HSET', KEYS[1], 'drained_at_ms', ARGV[4])
return ARGV[4]
`)

func (store gameClaimStore) roomKey(room string) string {
	return store.prefix + ":room-id:" + room
}

func (service *onlineService) handleGetRoomNode(_ gsr.CommandContext, game, room string) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	fields, revision, err := service.claims.loadRoom(ctx, game, room)
	if err != nil || fields == nil {
		return nil, err
	}
	route := map[string]any{"game_node": fields["node"], "revision": revision}
	if fields["drained_at_ms"] == "0" && fields["previous_node"] != "" && fields["previous_instance"] != "" {
		route["previous_node"] = fields["previous_node"]
		route["previous_instance_id"] = fields["previous_instance"]
	}
	return route, nil
}

func (service *onlineService) handleGetRoomRollout(_ gsr.CommandContext, game, room string) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	store := service.claims
	fields, revision, err := store.loadRoom(ctx, game, room)
	if err != nil || fields == nil {
		return nil, err
	}
	if fields["switched_at_ms"] == "" {
		return nil, nil
	}
	switchedAt, err := strconv.ParseInt(fields["switched_at_ms"], 10, 64)
	if err != nil || switchedAt <= 0 || !validOnlineIdentifier(fields["instance"]) || !validOnlineIdentifier(fields["operator"]) {
		return nil, errGameClaimUnavailable
	}
	record := map[string]any{
		"game_node": fields["node"], "instance_id": fields["instance"], "revision": revision,
		"previous_node": fields["previous_node"], "previous_instance_id": fields["previous_instance"],
		"operator": fields["operator"], "switched_at_ms": switchedAt,
	}
	if raw := fields["drained_at_ms"]; raw != "" && raw != "0" {
		drainedAt, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || drainedAt <= 0 {
			return nil, errGameClaimUnavailable
		}
		record["drained_at_ms"] = drainedAt
	} else if previousNode := fields["previous_node"]; previousNode != "" {
		lease, err := store.client.Get(ctx, store.prefix+":lease:"+previousNode).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, errGameClaimUnavailable
		}
		record["previous_lease_active"] = lease != "" && lease == fields["previous_instance"]
	}
	return record, nil
}

func (service *onlineService) handleConfirmRoomDrain(_ gsr.CommandContext, game, room, node, instance string, revision uint64) (int64, error) {
	if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) || !validOnlineIdentifier(node) || !validOnlineIdentifier(instance) || revision == 0 {
		return 0, errInvalidOnlineInput
	}
	store := service.claims
	if store.client == nil {
		return 0, errGameClaimUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	keys := []string{store.roomKey(room), store.prefix + ":lease:" + node}
	confirmed, err := confirmRoomDrain.Run(ctx, store.client, keys, strconv.FormatUint(revision, 10), node, instance, time.Now().UnixMilli(), game).Int64()
	if err != nil {
		return 0, errGameClaimUnavailable
	}
	switch confirmed {
	case 0:
		return 0, errRoomRouteChanged
	case -1:
		return 0, errRoomDrainSourceChanged
	case -2:
		return 0, errGameNodeUnavailable
	case -3:
		return 0, errRoomGameMismatch
	default:
		return confirmed, nil
	}
}

func (store gameClaimStore) loadRoom(ctx context.Context, game, room string) (map[string]string, uint64, error) {
	if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) {
		return nil, 0, errInvalidOnlineInput
	}
	if store.client == nil {
		return nil, 0, errGameClaimUnavailable
	}
	fields, err := store.client.HGetAll(ctx, store.roomKey(room)).Result()
	if err != nil {
		return nil, 0, errGameClaimUnavailable
	}
	if len(fields) == 0 {
		return nil, 0, nil
	}
	if fields["game"] != game {
		return nil, 0, errRoomGameMismatch
	}
	node := fields["node"]
	revision, err := strconv.ParseUint(fields["revision"], 10, 64)
	if err != nil || revision == 0 || !validOnlineIdentifier(node) {
		return nil, 0, errGameClaimUnavailable
	}
	return fields, revision, nil
}

func (service *onlineService) handleSwitchReadyRoomNode(_ gsr.CommandContext, game, room, node, instance string, expectedRevision uint64, operator string) (uint64, error) {
	if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) || !validOnlineIdentifier(node) ||
		!validOnlineIdentifier(instance) || !validOnlineIdentifier(operator) {
		return 0, errInvalidOnlineInput
	}
	store := service.claims
	if store.client == nil {
		return 0, errGameClaimUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	leasePrefix := store.prefix + ":lease:"
	keys := []string{store.roomKey(room), leasePrefix + node, store.nodeRoomKey(node)}
	revision, err := switchRoomNode.Run(ctx, store.client, keys,
		strconv.FormatUint(expectedRevision, 10), node, instance, operator, time.Now().UnixMilli(), store.prefix, game, room).Int64()
	if err != nil {
		return 0, errGameClaimUnavailable
	}
	switch revision {
	case 0:
		return 0, errRoomRouteChanged
	case -1:
		return 0, errGameNodeUnavailable
	case -2:
		return 0, errRoomTargetChanged
	case -3:
		return 0, errRoomGameMismatch
	case -4:
		return 0, errGameNodeRoomMismatch
	case -5:
		return 0, errRoomDrainPending
	default:
		return uint64(revision), nil
	}
}

func (service *onlineService) handleClaimRoomGame(_ gsr.CommandContext, userID uint64, loginID, game, room, id string) (any, error) {
	if !validOnlineIdentifier(game) || (room != "" && !validOnlineIdentifier(room)) || !validOnlineIdentifier(id) {
		return nil, errInvalidOnlineInput
	}
	if err := service.checkGameLogin(userID, loginID); err != nil {
		return nil, err
	}
	if room == "" {
		room = service.defaultRooms[game]
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	claim, err := service.claims.claimRoom(ctx, userID, game, room, id)
	if err != nil {
		return nil, err
	}
	return claim.snapshot(), nil
}
