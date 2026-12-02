package main

import (
	"context"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/redis/go-redis/v9"
)

const gameNodeLeaseTTL = 30 * time.Second

// 当前实例号跨租约到期保留，便于拒绝迟到的接管请求和识别已纳管节点。
var startGameNode = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
local lease = redis.call('GET', KEYS[2])
if current == ARGV[1] then
    if lease == current then return redis.call('PTTL', KEYS[2]) end
    return 0
end
if ARGV[2] ~= '' and current ~= ARGV[2] then return 0 end
if lease and ARGV[2] == '' then return 0 end
redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], ARGV[1], 'PX', ARGV[3])
return tonumber(ARGV[3])
`)

var renewGameNode = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call('GET', KEYS[2]) ~= ARGV[1] then return 0 end
redis.call('PEXPIRE', KEYS[2], ARGV[2])
return tonumber(ARGV[2])
`)

// handleStartGameNode 的 previous 由已确认旧进程退出的启动方填写。
func (service *onlineService) handleStartGameNode(_ gsr.CommandContext, node, instance, previous string) (int64, error) {
	if !validOnlineIdentifier(node) || !validOnlineIdentifier(instance) || (previous != "" && !validOnlineIdentifier(previous)) {
		return 0, errInvalidOnlineInput
	}
	return service.claims.gameNodeLease(node, startGameNode, instance, previous, gameNodeLeaseTTL.Milliseconds())
}

func (service *onlineService) handleRenewGameNode(_ gsr.CommandContext, node, instance string) (int64, error) {
	if !validOnlineIdentifier(node) || !validOnlineIdentifier(instance) {
		return 0, errInvalidOnlineInput
	}
	return service.claims.gameNodeLease(node, renewGameNode, instance, gameNodeLeaseTTL.Milliseconds())
}

func (store gameClaimStore) gameNodeLease(node string, script *redis.Script, args ...any) (int64, error) {
	if store.client == nil {
		return 0, errGameClaimUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), gameStoreTimeout)
	defer cancel()
	keys := []string{store.prefix + ":node:" + node, store.prefix + ":lease:" + node}
	remaining, err := script.Run(ctx, store.client, keys, args...).Int64()
	if err != nil {
		return 0, errGameClaimUnavailable
	}
	return max(remaining, 0), nil
}
