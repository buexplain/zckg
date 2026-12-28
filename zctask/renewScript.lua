-- renew：看门狗续期，只续期、绝不创建。KEYS = ready/delayed/processing/dead/tasks
-- ARGV: id, token, leaseMs
-- 返回值：1 续期成功 / 0 token 不匹配或 processing 成员缺失（Go 侧判失租约；
-- 任务已结束时静默退出，见 6.3 竞态说明）。
local t = redis.call("TIME")
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)

local id = ARGV[1]
local p = id .. ":"
if redis.call("HGET", KEYS[5], p .. "token") == ARGV[2] and redis.call("ZSCORE", KEYS[3], id) then
    redis.call("ZADD", KEYS[3], now + tonumber(ARGV[3]), id)
    return 1
end
return 0
