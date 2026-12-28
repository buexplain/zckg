-- deleteDead：删除死信。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: id
-- 返回值：1 命中 / 0 未命中（绝不动活跃任务）。
local id = ARGV[1]

local FIELDS = {"type", "payload", "attempts", "max_attempts", "created_at",
                "run_at", "token", "last_error", "failed_at"}
local function delFields(target)
    local fs = {}
    for i, f in ipairs(FIELDS) do
        fs[i] = target .. ":" .. f
    end
    return redis.call("HDEL", KEYS[5], unpack(fs))
end

if redis.call("LREM", KEYS[4], 1, id) == 0 then
    return 0
end
delFields(id)
return 1
