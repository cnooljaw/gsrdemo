package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/cnooljaw/gsr/runtime"
	"github.com/redis/go-redis/v9"
)

const gameStoreTimeout = 500 * time.Millisecond

var (
	errGameClaimUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "online.game_claim_unavailable", "game claim storage is unavailable")
	errGameNodeUnavailable  = runtime.NewStatusError(runtime.ErrorClassDomain, "online.game_node_unavailable", "game node has no active lease")
)

// gameClaim 不含 LoginID：连接替换不改变归属，只有游戏确认可切换后才能释放。
type gameClaim struct {
	game     string
	node     string
	id       string
	instance string
	room     string
}

func (claim gameClaim) snapshot() map[string]any {
	return map[string]any{
		"game": claim.game, "game_node": claim.node, "claim_id": claim.id,
		"instance_id": claim.instance, "room_id": claim.room,
	}
}

func decodeGameClaim(raw string) (gameClaim, error) {
	parts := strings.Split(raw, " ")
	if len(parts) != 5 {
		return gameClaim{}, errGameClaimUnavailable
	}
	for _, part := range parts {
		if !validOnlineIdentifier(part) {
			return gameClaim{}, errGameClaimUnavailable
		}
	}
	return gameClaim{game: parts[0], node: parts[1], id: parts[2], instance: parts[3], room: parts[4]}, nil
}

// gameClaimStore 每个账号最多保存一条占用，节点宿主负责 Redis 客户端生命周期。
type gameClaimStore struct {
	client *redis.Client
	prefix string
}

// 读取和申请共用实例与房号核对，查询、删除旧占用和申请新占用在 Redis 内原子执行。
const liveGameClaim = `
local function activeClaim()
    local raw = redis.call('GET', KEYS[1])
    if not raw then return false end
    local node, instance, room = string.match(raw, '^%S+ (%S+) %S+ (%S+) (%S+)$')
    if node then
        if redis.call('GET', ARGV[1] .. ':lease:' .. node) == instance and
            redis.call('GET', ARGV[1] .. ':node-room:' .. node) == room then return raw end
    elseif not string.match(raw, '^%S+ %S+ %S+$') and not string.match(raw, '^%S+ %S+ %S+ %S+$') then
        -- 未识别的格式由调用方返回存储错误。
        return raw
    end
    redis.call('DEL', KEYS[1])
    return false
end
`

var getGame = redis.NewScript(liveGameClaim + `return activeClaim()`)

var claimRoomGame = redis.NewScript(liveGameClaim + `
local existing = activeClaim()
if existing then return existing end
local game, room, id = ARGV[2], ARGV[3], ARGV[4]
if room == '' or redis.call('HGET', KEYS[2], 'game') ~= game then return false end
local node = redis.call('HGET', KEYS[2], 'node')
if not node or redis.call('GET', ARGV[1] .. ':node-room:' .. node) ~= room then return false end
local instance = redis.call('GET', ARGV[1] .. ':lease:' .. node)
if not instance then return false end
local wanted = game .. ' ' .. node .. ' ' .. id .. ' ' .. instance .. ' ' .. room
redis.call('SET', KEYS[1], wanted)
return wanted
`)

var releaseGame = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw then return 0 end
if string.match(raw, '^(%S+ %S+ %S+) %S+ %S+$') ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])
`)

func (store gameClaimStore) key(userID uint64) string {
	return store.prefix + ":" + strconv.FormatUint(userID, 10)
}

func (store gameClaimStore) get(ctx context.Context, userID uint64) (gameClaim, error) {
	if store.client == nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	raw, err := getGame.Run(ctx, store.client, []string{store.key(userID)}, store.prefix).Text()
	if errors.Is(err, redis.Nil) {
		return gameClaim{}, nil
	}
	if err != nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	return decodeGameClaim(raw)
}

func (store gameClaimStore) claimRoom(ctx context.Context, userID uint64, game, room, id string) (gameClaim, error) {
	if store.client == nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	keys := []string{store.key(userID), store.roomKey(room)}
	raw, err := claimRoomGame.Run(ctx, store.client, keys, store.prefix, game, room, id).Text()
	if errors.Is(err, redis.Nil) {
		return gameClaim{}, errRoomUnavailable
	}
	if err != nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	return decodeGameClaim(raw)
}

func (store gameClaimStore) release(ctx context.Context, userID uint64, game, node, id string) (bool, error) {
	if store.client == nil {
		return false, errGameClaimUnavailable
	}
	removed, err := releaseGame.Run(ctx, store.client, []string{store.key(userID)}, game+" "+node+" "+id).Int()
	if err != nil {
		return false, errGameClaimUnavailable
	}
	return removed == 1, nil
}
