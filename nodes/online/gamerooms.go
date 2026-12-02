package main

import (
	"context"
	"strconv"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/redis/go-redis/v9"
)

var (
	errRoomUnavailable  = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_unavailable", "room has no active game node")
	errRoomRouteChanged = runtime.NewStatusError(runtime.ErrorClassDomain, "online.room_route_changed", "room route revision has changed")
)

// 用修订号比较并切换接客节点。切换来回之后，迟到的旧请求也不能改写新路由。
var switchRoomNode = redis.NewScript(`
local revision = redis.call('HGET', KEYS[1], 'revision') or '0'
if revision ~= ARGV[1] then return 0 end
if not redis.call('GET', KEYS[2]) then return -1 end
redis.call('HINCRBY', KEYS[1], 'revision', 1)
redis.call('HSET', KEYS[1], 'node', ARGV[2])
return redis.call('HGET', KEYS[1], 'revision')
`)

func (store gameClaimStore) roomKey(game, room string) string {
	return store.prefix + ":room:" + strconv.Itoa(len(game)) + ":" + game + ":" + room
}

func (service *onlineService) handleGetRoomNode(_ gsr.CommandContext, game, room string) (any, error) {
	if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) {
		return nil, errInvalidOnlineInput
	}
	store := service.claims
	if store.client == nil {
		return nil, errGameClaimUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	fields, err := store.client.HGetAll(ctx, store.roomKey(game, room)).Result()
	if err != nil {
		return nil, errGameClaimUnavailable
	}
	if len(fields) == 0 {
		return nil, nil
	}
	node := fields["node"]
	revision, err := strconv.ParseUint(fields["revision"], 10, 64)
	if err != nil || revision == 0 || !validOnlineIdentifier(node) {
		return nil, errGameClaimUnavailable
	}
	return map[string]any{"game_node": node, "revision": revision}, nil
}

// handleSwitchRoomNode 由可信运维调用方在新节点就绪后调用。
func (service *onlineService) handleSwitchRoomNode(_ gsr.CommandContext, game, room, node string, expectedRevision uint64) (uint64, error) {
	if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) || !validOnlineIdentifier(node) {
		return 0, errInvalidOnlineInput
	}
	store := service.claims
	if store.client == nil {
		return 0, errGameClaimUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	keys := []string{store.roomKey(game, room), store.prefix + ":lease:" + node}
	revision, err := switchRoomNode.Run(ctx, store.client, keys, strconv.FormatUint(expectedRevision, 10), node).Int64()
	if err != nil {
		return 0, errGameClaimUnavailable
	}
	switch revision {
	case 0:
		return 0, errRoomRouteChanged
	case -1:
		return 0, errGameNodeUnavailable
	default:
		return uint64(revision), nil
	}
}

func (service *onlineService) handleClaimRoomGame(_ gsr.CommandContext, userID uint64, loginID, game, room, id string) (any, error) {
	if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) || !validOnlineIdentifier(id) {
		return nil, errInvalidOnlineInput
	}
	if err := service.checkGameLogin(userID, loginID); err != nil {
		return nil, err
	}
	store := service.claims
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	keys := []string{store.key(userID), store.roomKey(game, room)}
	claim, err := store.claimAt(ctx, keys, game, id, room, errRoomUnavailable)
	if err != nil {
		return nil, err
	}
	return claim.snapshot(), nil
}
