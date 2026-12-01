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

var errGameClaimUnavailable = runtime.NewStatusError(runtime.ErrorClassDomain, "online.game_claim_unavailable", "game claim storage is unavailable")

// gameClaim 不含 LoginID：连接替换不改变归属，只有游戏确认可切换后才能释放。
type gameClaim struct {
	game string
	node string
	id   string
}

func (claim gameClaim) valid() bool {
	return validOnlineIdentifier(claim.game) && validOnlineIdentifier(claim.node) && validOnlineIdentifier(claim.id)
}

func (claim gameClaim) snapshot() map[string]any {
	return map[string]any{"game": claim.game, "game_node": claim.node, "claim_id": claim.id}
}

func (claim gameClaim) encode() string {
	return claim.game + " " + claim.node + " " + claim.id
}

func decodeGameClaim(raw string) (gameClaim, error) {
	parts := strings.Split(raw, " ")
	if len(parts) == 3 {
		claim := gameClaim{game: parts[0], node: parts[1], id: parts[2]}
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

var claimGame = redis.NewScript(`
local existing = redis.call('GET', KEYS[1])
if existing then return existing end
redis.call('SET', KEYS[1], ARGV[1])
return ARGV[1]
`)

var releaseGame = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])
`)

func (store gameClaimStore) key(userID uint64) string {
	return store.prefix + ":" + strconv.FormatUint(userID, 10)
}

func (store gameClaimStore) get(ctx context.Context, userID uint64) (gameClaim, error) {
	if store.client == nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	raw, err := store.client.Get(ctx, store.key(userID)).Result()
	if errors.Is(err, redis.Nil) {
		return gameClaim{}, nil
	}
	if err != nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	return decodeGameClaim(raw)
}

func (store gameClaimStore) claim(ctx context.Context, userID uint64, want gameClaim) (gameClaim, error) {
	if store.client == nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	raw, err := claimGame.Run(ctx, store.client, []string{store.key(userID)}, want.encode()).Text()
	if err != nil {
		return gameClaim{}, errGameClaimUnavailable
	}
	return decodeGameClaim(raw)
}

func (store gameClaimStore) release(ctx context.Context, userID uint64, claim gameClaim) (bool, error) {
	if store.client == nil {
		return false, errGameClaimUnavailable
	}
	removed, err := releaseGame.Run(ctx, store.client, []string{store.key(userID)}, claim.encode()).Int()
	if err != nil {
		return false, errGameClaimUnavailable
	}
	return removed == 1, nil
}
