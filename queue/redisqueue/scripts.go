package redisqueue

import goredis "github.com/redis/go-redis/v9"

// ownedGuard rejects a settlement call from a worker that no longer owns the
// message: the lease token recorded at reservation time no longer matches, or
// the lease has already been recovered. KEYS[1] is the owners hash and
// KEYS[2] is the leases set; ARGV[1] is the job ID and ARGV[2] the lease
// token the caller reserved with.
const ownedGuard = `
local owner = redis.call('hget', KEYS[1], ARGV[1])
if not owner or owner ~= ARGV[2] then return 0 end
if not redis.call('zscore', KEYS[2], ARGV[1]) then return 0 end
`

// pushScript stores the payload and makes the message available now or at its
// ready time. A job ID already present is kept as is, which makes dispatch
// idempotent. KEYS: payloads, available, delayed, notify. ARGV: id, payload,
// readyAt (milliseconds, 0 for immediate).
var pushScript = goredis.NewScript(`
if redis.call('hexists', KEYS[1], ARGV[1]) == 1 then return 0 end
redis.call('hset', KEYS[1], ARGV[1], ARGV[2])
if tonumber(ARGV[3]) > 0 then
  redis.call('zadd', KEYS[3], ARGV[3], ARGV[1])
else
  redis.call('rpush', KEYS[2], ARGV[1])
  redis.call('rpush', KEYS[4], ARGV[1])
end
return 1
`)

// takeScript reserves the oldest available message in one atomic step: it
// migrates due delayed messages and recovers expired leases, pops the
// available ID, increments its attempt count, writes the lease, records the
// reservation's lease token and registers the reservation. Splitting these
// writes would allow a crash to leave a message popped without a lease, which
// no worker would ever recover.
//
// KEYS: payloads, available, delayed, leases, attempts, reserved, notify,
// owners. ARGV: now (milliseconds), lease (milliseconds), poppedNotify (1
// when BLPop already consumed this queue's wake-up token), token (random
// lease token of this reservation).
var takeScript = goredis.NewScript(`
local due = redis.call('zrangebyscore', KEYS[3], '-inf', ARGV[1], 'LIMIT', 0, 100)
for _, id in ipairs(due) do
  if redis.call('zrem', KEYS[3], id) == 1 then
    redis.call('rpush', KEYS[2], id)
    redis.call('rpush', KEYS[7], id)
  end
end

local expired = redis.call('zrangebyscore', KEYS[4], '-inf', ARGV[1], 'LIMIT', 0, 100)
for _, id in ipairs(expired) do
  if redis.call('zrem', KEYS[4], id) == 1 then
    redis.call('lrem', KEYS[6], 1, id)
    redis.call('rpush', KEYS[2], id)
    redis.call('rpush', KEYS[7], id)
  end
end

local id = redis.call('lpop', KEYS[2])
if not id then return false end

local payload = redis.call('hget', KEYS[1], id)
if not payload then return false end

if ARGV[3] == '0' then
  redis.call('lpop', KEYS[7])
end

local attempts = redis.call('hincrby', KEYS[5], id, 1)
redis.call('zadd', KEYS[4], tonumber(ARGV[1]) + tonumber(ARGV[2]), id)
redis.call('hset', KEYS[8], id, ARGV[4])
redis.call('lpush', KEYS[6], id)
return {id, payload, tostring(attempts)}
`)

// renewScript extends the lease of the current owner. KEYS: owners, leases.
// ARGV: id, token, expiry (milliseconds).
var renewScript = goredis.NewScript(ownedGuard + `
redis.call('zadd', KEYS[2], ARGV[3], ARGV[1])
return 1
`)

// deleteScript acknowledges the message. KEYS: owners, leases, payloads,
// attempts, reserved. ARGV: id, token.
var deleteScript = goredis.NewScript(ownedGuard + `
redis.call('hdel', KEYS[3], ARGV[1])
redis.call('hdel', KEYS[4], ARGV[1])
redis.call('hdel', KEYS[1], ARGV[1])
redis.call('zrem', KEYS[2], ARGV[1])
redis.call('lrem', KEYS[5], 1, ARGV[1])
return 1
`)

// doomScript marks the message as settle-only: it caps the attempt count at
// the given value, so every later reservation reports an exhausted budget and
// the worker runs the failure settlement instead of executing the job again.
// KEYS: owners, leases, attempts. ARGV: id, token, attempts.
var doomScript = goredis.NewScript(ownedGuard + `
redis.call('hset', KEYS[3], ARGV[1], ARGV[3])
return 1
`)

// releaseScript returns the message to the delayed set or, when the ready
// time is not in the future, straight to the available list and wakes one
// waiter. KEYS: owners, leases, payloads, reserved, available, delayed,
// notify. ARGV: id, token, readyAt (milliseconds, 0 for immediate).
var releaseScript = goredis.NewScript(ownedGuard + `
if redis.call('hexists', KEYS[3], ARGV[1]) == 0 then return 0 end
redis.call('zrem', KEYS[2], ARGV[1])
redis.call('lrem', KEYS[4], 1, ARGV[1])
if tonumber(ARGV[3]) > 0 then
  redis.call('zadd', KEYS[6], ARGV[3], ARGV[1])
else
  redis.call('rpush', KEYS[5], ARGV[1])
  redis.call('rpush', KEYS[7], ARGV[1])
end
return 1
`)

// clearScript deletes every key of one queue and returns the number of
// messages removed. KEYS: payloads, available, delayed, reserved, leases,
// attempts, owners, notify.
var clearScript = goredis.NewScript(`
local count = redis.call('hlen', KEYS[1])
redis.call('del', unpack(KEYS))
return count
`)
