-- replayDead：死信重放。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: id, delayMs, maxAttempts（可选；未传或空串表示不覆盖 max_attempts）
-- 返回值：1 命中 / 0 未命中（绝不动活跃任务）。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local id = ARGV[1]
local delayMs = tonumber(ARGV[2])
local p = id .. ":"

if redis.call("LREM", KEYS[4], 1, id) == 0 then
    return 0
end

redis.call("HSET", KEYS[5], p .. "attempts", "0")
redis.call("HDEL", KEYS[5], p .. "token", p .. "last_error", p .. "failed_at")
if #ARGV >= 3 and ARGV[3] ~= "" then
    redis.call("HSET", KEYS[5], p .. "max_attempts", ARGV[3])
end

local runAt = now + delayMs
redis.call("HSET", KEYS[5], p .. "run_at", runAt)
if delayMs > 0 then
    redis.call("ZADD", KEYS[2], runAt, id)
else
    redis.call("RPUSH", KEYS[1], id)
end
return 1
