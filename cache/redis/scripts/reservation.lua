-- KEYS: available stock, legacy active-order set, per-user counter, order metadata hash
-- ARGV: operation, order number, quantity, purchase limit, counter TTL in ms
local CHANGED, UNCHANGED, EMPTY, LIMITED, CLOSED, MISSING = 1, 2, 3, 4, 5, 6
local order, qty, limit = ARGV[2], tonumber(ARGV[3]), tonumber(ARGV[4])
local active = redis.call('SISMEMBER', KEYS[2], order) == 1
local meta = redis.call('HGET', KEYS[4], order)
local identity = KEYS[3] .. '/' .. ARGV[3]
local reserving = ARGV[1] == 'reserve'
if meta == 'X' then
    if active then return redis.error_reply('conflicting reservation state') end
    if reserving then return CLOSED end
    return UNCHANGED
end
if meta and (meta ~= 'L' .. identity and meta ~= 'U' .. identity) then return -1 end
if meta and not active then return redis.error_reply('missing active reservation') end
if not reserving and not active then return UNCHANGED end

-- Validate before writing: a Lua runtime error would not undo earlier Redis commands.
local max = 9007199254740991
local function counter(value)
    if not value then return nil end
    if value ~= '0' and not string.match(value, '^[1-9]%d*$') then error('invalid stock counter') end
    local n = tonumber(value)
    if n > max then error('stock counter overflow') end
    return n
end
local stock = counter(redis.call('GET', KEYS[1]))
if not stock then
    if reserving and not active then return MISSING end
    return redis.error_reply('missing stock for existing reservation')
end
if reserving then
    if active then return UNCHANGED end
    if qty > stock then return EMPTY end
    local tag = 'U'
    if limit > 0 then
        local used = counter(redis.call('GET', KEYS[3])) or 0
        if qty > limit - used then return LIMITED end
        redis.call('INCRBY', KEYS[3], ARGV[3])
        if tonumber(ARGV[5]) > 0 then
            redis.call('PEXPIRE', KEYS[3], ARGV[5])
        else
            redis.call('PERSIST', KEYS[3])
        end
        tag = 'L'
    end
    redis.call('DECRBY', KEYS[1], ARGV[3])
    redis.call('SADD', KEYS[2], order)
    redis.call('HSET', KEYS[4], order, tag .. identity)
    return CHANGED
end

if qty > max - stock then return redis.error_reply('stock overflow on release') end
-- v0.1.0 only stored set membership. Never create a counter on release.
if not meta or string.sub(meta, 1, 1) == 'L' then
    local used = counter(redis.call('GET', KEYS[3]))
    if used and used >= qty then
        if used == qty then redis.call('DEL', KEYS[3])
        else redis.call('DECRBY', KEYS[3], ARGV[3]) end
    end
end
redis.call('INCRBY', KEYS[1], ARGV[3])
redis.call('SREM', KEYS[2], order)
redis.call('HSET', KEYS[4], order, 'X')
return CHANGED
