-- fail：失败确认。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: id, token, permanent, lastError, baseMs, capMs, deadMaxLen
-- 返回值：1 确认生效 / 0 token 或 processing 成员校验未通过（不做任何修改）。
-- lastError 由 Go 侧按 UTF-8 rune 边界截断后传入，Lua 只做 HSET。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local batch = 100

local id = ARGV[1]
local p = id .. ":"
local permanent = ARGV[3]
local lastError = ARGV[4]
local baseMs = tonumber(ARGV[5])
local capMs = tonumber(ARGV[6])
local deadMaxLen = tonumber(ARGV[7])

local FIELDS = {"type", "payload", "attempts", "max_attempts", "created_at",
                "run_at", "token", "last_error", "failed_at"}
local function delFields(target)
    local fs = {}
    for i, f in ipairs(FIELDS) do
        fs[i] = target .. ":" .. f
    end
    return redis.call("HDEL", KEYS[5], unpack(fs))
end

-- min(base * 2^(attempts-1), cap) 饱和运算：达到 cap 即截断，避免大 attempts 下整数溢出。
local function backoff(attempts)
    local d = baseMs
    local k = attempts - 1
    while k > 0 and d < capMs do
        d = d * 2
        if d > capMs then d = capMs end
        k = k - 1
    end
    return d
end

local function evictOldest()
    local evicted = 0
    while deadMaxLen > 0 and redis.call("LLEN", KEYS[4]) > deadMaxLen and evicted < batch do
        local oldest = redis.call("RPOP", KEYS[4])
        if not oldest then break end
        delFields(oldest)
        evicted = evicted + 1
    end
end

if redis.call("HGET", KEYS[5], p .. "token") ~= ARGV[2] or not redis.call("ZSCORE", KEYS[3], id) then
    return 0
end

-- 两分支共同先离开 processing：ZREM + 清空 token。
redis.call("ZREM", KEYS[3], id)
redis.call("HDEL", KEYS[5], p .. "token")

local attempts = tonumber(redis.call("HGET", KEYS[5], p .. "attempts")) or 0
local maxAttempts = tonumber(redis.call("HGET", KEYS[5], p .. "max_attempts")) or 0
redis.call("HSET", KEYS[5], p .. "last_error", lastError)

if permanent == "1" or attempts >= maxAttempts then
    redis.call("HSET", KEYS[5], p .. "failed_at", now)
    redis.call("LPUSH", KEYS[4], id)
    evictOldest()
else
    local retryAt = now + backoff(attempts)
    redis.call("HSET", KEYS[5], p .. "run_at", retryAt)
    redis.call("ZADD", KEYS[2], retryAt, id)
end
return 1
