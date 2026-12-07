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

func (claim gameClaim) valid() bool {
	return validOnlineIdentifier(claim.game) && validOnlineIdentifier(claim.node) && validOnlineIdentifier(claim.id) &&
		(claim.instance == "" || validOnlineIdentifier(claim.instance)) &&
		(claim.room == "" || (claim.instance != "" && validOnlineIdentifier(claim.room)))
}

func (claim gameClaim) snapshot() map[string]any {
	fields := map[string]any{"game": claim.game, "game_node": claim.node, "claim_id": claim.id}
	if claim.instance != "" {
		fields["instance_id"] = claim.instance
	}
	if claim.room != "" {
		fields["room_id"] = claim.room
	}
	return fields
}

func (claim gameClaim) releaseIdentity() string {
	return claim.game + " " + claim.node + " " + claim.id
}

func decodeGameClaim(raw string) (gameClaim, error) {
	parts := strings.Split(raw, " ")
	if len(parts) >= 3 && len(parts) <= 5 {
		claim := gameClaim{game: parts[0], node: parts[1], id: parts[2]}
		if len(parts) >= 4 {
			if parts[3] == "" {
				return gameClaim{}, errGameClaimUnavailable
			}
			claim.instance = parts[3]
		}
		if len(parts) == 5 {
			if parts[4] == "" {
				return gameClaim{}, errGameClaimUnavailable
			}
			claim.room = parts[4]
		}
		if claim.valid() {
			return claim, nil
		}
	}
	return gameClaim{}, errGameClaimUnavailable
}

// gameClaimStore 每个账号最多保存一条占用，节点宿主负责 Redis 客户端生命周期。
type gameClaimStore struct {
	client *redis.Client
	prefix string
}

// 读取和申请共用实例核对，查询、删除旧占用和申请新占用在 Redis 内原子执行。
const liveGameClaim = `
local function activeClaim()
    local raw = redis.call('GET', KEYS[1])
    if not raw then return false end
    local node, instance = string.match(raw, '^%S+ (%S+) %S+ (%S+)$')
    if not node then node, instance = string.match(raw, '^%S+ (%S+) %S+ (%S+) %S+$') end
    if node then
        if redis.call('GET', ARGV[1] .. ':lease:' .. node) == instance then return raw end
    else
        node = string.match(raw, '^%S+ (%S+) %S+$')
        if not node or redis.call('EXISTS', ARGV[1] .. ':node:' .. node) == 0 then return raw end
    end
    redis.call('DEL', KEYS[1])
    return false
end
`

var getGame = redis.NewScript(liveGameClaim + `return activeClaim()`)

var claimGame = redis.NewScript(liveGameClaim + `
local existing = activeClaim()
if existing then return existing end
local node = ARGV[4]
local room = nil
if KEYS[2] then
    room = node
    if room == '' or redis.call('HGET', KEYS[2], 'game') ~= ARGV[2] then return false end
    node = redis.call('HGET', KEYS[2], 'node')
    if not node then return false end
end
local wanted = ARGV[2] .. ' ' .. node .. ' ' .. ARGV[3]
local instance = redis.call('GET', ARGV[1] .. ':lease:' .. node)
if instance then
    wanted = wanted .. ' ' .. instance
    if room then wanted = wanted .. ' ' .. room end
elseif room or redis.call('EXISTS', ARGV[1] .. ':node:' .. node) ~= 0 then
    return false
end
redis.call('SET', KEYS[1], wanted)
return wanted
`)

var releaseGame = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if not raw then return 0 end
if raw ~= ARGV[1] and string.match(raw, '^(%S+ %S+ %S+) %S+$') ~= ARGV[1]
    and string.match(raw, '^(%S+ %S+ %S+) %S+ %S+$') ~= ARGV[1] then return 0 end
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

func (store gameClaimStore) claim(ctx context.Context, userID uint64, want gameClaim) (gameClaim, error) {
	return store.claimAt(ctx, []string{store.key(userID)}, want.game, want.id, want.node, errGameNodeUnavailable)
}

func (store gameClaimStore) claimAt(ctx context.Context, keys []string, game, id, target string, unavailable error) (gameClaim, error) {
	if store.client == nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	raw, err := claimGame.Run(ctx, store.client, keys, store.prefix, game, id, target).Text()
	if errors.Is(err, redis.Nil) {
		return gameClaim{}, unavailable
	}
	if err != nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	return decodeGameClaim(raw)
}

func (store gameClaimStore) release(ctx context.Context, userID uint64, claim gameClaim) (bool, error) {
	if store.client == nil {
		return false, errGameClaimUnavailable
	}
	removed, err := releaseGame.Run(ctx, store.client, []string{store.key(userID)}, claim.releaseIdentity()).Int()
	if err != nil {
		return false, errGameClaimUnavailable
	}
	return removed == 1, nil
}
