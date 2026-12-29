package redis

import "github.com/redis/go-redis/v9"

// Publish in the same Redis operation as the write. Keep publication
// best-effort: an ACL failure must not turn an applied write into a retry.
// The channel is an argument, not a second key in a different cluster slot.
const publishEvent = `
    local result = redis.pcall('PUBLISH', ARGV[1], ARGV[2])
    if type(result) == 'table' and result.err then
        return result.err
    end
    return ''
`

var (
	bindGateScript = redis.NewScript(`
        redis.call('SET', KEYS[1], ARGV[3], 'KEEPTTL')
    ` + publishEvent)
	bindNodeScript = redis.NewScript(`
        redis.call('HSET', KEYS[1], ARGV[3], ARGV[4])
    ` + publishEvent)
	unbindGateScript = redis.NewScript(`
        if redis.call('GET', KEYS[1]) ~= ARGV[3] then
            return ''
        end
        redis.call('DEL', KEYS[1])
    ` + publishEvent)
	unbindNodeScript = redis.NewScript(`
        if redis.call('HGET', KEYS[1], ARGV[3]) ~= ARGV[4] then
            return ''
        end
        redis.call('HDEL', KEYS[1], ARGV[3])
    ` + publishEvent)
)
