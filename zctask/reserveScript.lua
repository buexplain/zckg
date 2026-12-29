-- reserve：取任务建租约。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: token, leaseMs
-- 返回值：命中时 {id, type, payload, attempts, max_attempts, created_at, run_at}（全为字符串，
-- 顺序固定，第一项为任务 ID）；空数组表示本次未取到有效任务。token 不由脚本生成、也不返回。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local batch = 100
local leaseMs = tonumber(ARGV[2])

-- 5.1 固定的 9 个字段后缀；HDEL 一次传入，禁止 HKEYS/HSCAN 全表过滤。
local FIELDS = {"type", "payload", "attempts", "max_attempts", "created_at",
                "run_at", "token", "last_error", "failed_at"}
local function delFields(id)
    local fs = {}
    for i, f in ipairs(FIELDS) do
        fs[i] = id .. ":" .. f
    end
    return redis.call("HDEL", KEYS[5], unpack(fs))
end

for _ = 1, batch do
    local id = redis.call("LPOP", KEYS[1])
    if not id then
        return {}
    end
    local p = id .. ":"
    if redis.call("HEXISTS", KEYS[5], p .. "type") == 0 then
        -- 异常孤儿 ID：清索引与该 ID 可能残留的全部字段，继续取下一条。
        redis.call("ZREM", KEYS[2], id)
        redis.call("ZREM", KEYS[3], id)
        delFields(id)
    elseif redis.call("ZSCORE", KEYS[3], id) or redis.call("ZSCORE", KEYS[2], id) then
        -- 索引重复副本（手工干预/旧版本数据）：本次 ready 副本已 LPOP 掉，
        -- 只跳过、不建租约，避免覆盖 token 让两个 handler 并发跑同一任务。
    else
        local attempts = redis.call("HINCRBY", KEYS[5], p .. "attempts", 1)
        redis.call("HSET", KEYS[5], p .. "token", ARGV[1])
        redis.call("ZADD", KEYS[3], now + leaseMs, id)
        return {
            id,
            redis.call("HGET", KEYS[5], p .. "type"),
            redis.call("HGET", KEYS[5], p .. "payload"),
            tostring(attempts),
            redis.call("HGET", KEYS[5], p .. "max_attempts"),
            redis.call("HGET", KEYS[5], p .. "created_at"),
            redis.call("HGET", KEYS[5], p .. "run_at"),
        }
    end
end
-- 达到孤儿扫描上限：返回空、不建租约，剩余孤儿留给下一次调用。
return {}
