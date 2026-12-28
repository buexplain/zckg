-- promote：延迟晋级。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: 无（now 由 TIME 取，batch 为脚本常量）
-- 返回值：本次晋级条数（整数 0 ~ batch），< batch 或本节拍累计 maxBatchesPerTick 次即停止连续调用。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local batch = 100

local ids = redis.call("ZRANGEBYSCORE", KEYS[2], "-inf", now, "LIMIT", 0, batch)
for _, id in ipairs(ids) do
    redis.call("ZREM", KEYS[2], id)
    redis.call("RPUSH", KEYS[1], id)
end
return #ids
