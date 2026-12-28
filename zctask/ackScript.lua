-- ack：成功确认。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: id, token
-- 返回值：1 确认生效 / 0 token 或 processing 成员校验未通过（旧持有者不能删除新持有者的任务）。
local id = ARGV[1]
local p = id .. ":"

local FIELDS = {"type", "payload", "attempts", "max_attempts", "created_at",
                "run_at", "token", "last_error", "failed_at"}
local function delFields(target)
    local fs = {}
    for i, f in ipairs(FIELDS) do
        fs[i] = target .. ":" .. f
    end
    return redis.call("HDEL", KEYS[5], unpack(fs))
end

if redis.call("HGET", KEYS[5], p .. "token") == ARGV[2] and redis.call("ZSCORE", KEYS[3], id) then
    redis.call("ZREM", KEYS[3], id)
    -- HDEL 全部 9 个固定字段即同时清空 token，与 6.1 三条离开 processing 路径的不变量一致。
    delFields(id)
    return 1
end
return 0
