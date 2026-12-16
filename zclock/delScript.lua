-- 释放 / 清理脚本：校验 token 与删除在 Redis 端一次完成，避免先读后写的竞态
-- KEYS[1]：锁key
-- ARGV[1]：要删除的本周期 token
-- 只有锁仍属于本实例才删除，返回 1
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
else
    -- 锁已不存在（过期 / 已被释放）或已被他人持有：不删，返回 0。
    -- 不能直接 DEL：停顿或超时后迟到的释放 / 清理只能删自己的 token，不能误删别人的锁。
    return 0
end