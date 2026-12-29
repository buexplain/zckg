-- enqueue：投递。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: id, type, payload, delayMs, maxAttempts
-- 返回值：无 return（nil）；任务 ID 由 Go 侧生成后作 ARGV 传入。
-- 时间值只传时长，now 由脚本开头 redis.call("TIME") 取一次后全脚本复用（见 docs/maintainers.md「Redis 数据模型」）。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local id = ARGV[1]
local typ = ARGV[2]
local payload = ARGV[3]
local delayMs = tonumber(ARGV[4])
local maxAttempts = tonumber(ARGV[5])
local p = id .. ":"
local runAt = now + delayMs

redis.call("HSET", KEYS[5],
    p .. "type", typ,
    p .. "payload", payload,
    p .. "attempts", "0",
    p .. "max_attempts", maxAttempts,
    p .. "created_at", now,
    p .. "run_at", runAt)

-- token / last_error / failed_at 不写入：reserve 是唯一写 token 的路径，
-- 「清空」统一用 HDEL（见 docs/maintainers.md「Redis 数据模型」与「状态机与 Lua 脚本契约」）。
if delayMs > 0 then
    redis.call("ZADD", KEYS[2], runAt, id)
else
    redis.call("RPUSH", KEYS[1], id)
end
