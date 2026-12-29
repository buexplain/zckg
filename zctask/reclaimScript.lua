-- reclaim：过期租约回收（processing → delayed/dead 的完整迁移）。
-- KEYS = ready/delayed/processing/dead/tasks
-- ARGV: baseMs, capMs, deadMaxLen, reclaimReason
-- 返回值：本次扫描（含孤儿清理）条数（整数 0 ~ batch）。
-- 脚本开头 now = redis.call("TIME") 换算为 Unix 毫秒，全脚本复用；Go 侧不传绝对时间戳。
-- reclaimReason 由 Go 侧按 UTF-8 rune 边界截断到 <= 1024 字节后传入，脚本只做 HSET。
-- batch 固定 100，作为脚本常量，不由调用方覆盖。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local batch = 100
local baseMs = tonumber(ARGV[1])
local capMs = tonumber(ARGV[2])
local deadMaxLen = tonumber(ARGV[3])
local reclaimReason = ARGV[4]

local FIELDS = {"type", "payload", "attempts", "max_attempts", "created_at",
                "run_at", "token", "last_error", "failed_at"}
local function delFields(id)
    local fs = {}
    for i, f in ipairs(FIELDS) do
        fs[i] = id .. ":" .. f
    end
    return redis.call("HDEL", KEYS[5], unpack(fs))
end

-- min(base * 2^(attempts-1), cap) 饱和运算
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

local ids = redis.call("ZRANGEBYSCORE", KEYS[3], "-inf", now, "LIMIT", 0, batch)
for _, id in ipairs(ids) do
    local p = id .. ":"
    -- 先断租约：无论后续走哪个分支，索引与 token 必须先清干净。
    redis.call("ZREM", KEYS[3], id)
    redis.call("HDEL", KEYS[5], p .. "token")
    if redis.call("HEXISTS", KEYS[5], p .. "type") == 0 then
        -- 异常孤儿 ID：只清索引与该 ID 残留字段，不写 dead/delayed/last_error。
        redis.call("ZREM", KEYS[2], id)
        delFields(id)
    else
        local attempts = tonumber(redis.call("HGET", KEYS[5], p .. "attempts")) or 0
        local maxAttempts = tonumber(redis.call("HGET", KEYS[5], p .. "max_attempts")) or 0
        redis.call("HSET", KEYS[5], p .. "last_error", reclaimReason)
        if attempts >= maxAttempts then
            redis.call("HSET", KEYS[5], p .. "failed_at", now)
            redis.call("LPUSH", KEYS[4], id)
            evictOldest() -- 有界收敛：单次 EVAL 最多淘汰 batch 条
        else
            local retryAt = now + backoff(attempts)
            redis.call("HSET", KEYS[5], p .. "run_at", retryAt)
            redis.call("ZADD", KEYS[2], retryAt, id)
        end
    end
end
-- 本次扫描（含孤儿清理）的条数；Go 侧以 < batch 或本节拍累计 maxBatchesPerTick 次作为停止条件。
return #ids
