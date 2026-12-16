-- 取锁脚本：新周期抢锁与重复取锁刷新现有租约共用，按 ARGV[3] 区分
-- 锁key
local key = KEYS[1]
-- 锁value，本周期唯一的 token
local id = ARGV[1]
-- 过期时间（毫秒）
local ttl = ARGV[2]
local held = redis.call("GET", key)

-- ARGV[3] == "1"：刷新现有租约（重复取锁）。只有锁仍属于本实例才续 TTL，返回 "OK"；
-- 否则返回 nil（键不存在 / 已过期 / 已被他人持有），交给 Go 层判定失锁。
-- 失败分支绝不能像新取锁那样走 SET：Release 删锁或锁过期之后迟到的刷新
-- 不能把锁重新建出来，否则没有任何人会再释放它。
if ARGV[3] == "1" then
    if held == id then
        redis.call("PEXPIRE", key, ttl)
        return "OK"
    end
    return nil
end

-- 新周期抢锁：若 key 的值已经是同一个 token（首次写入已生效但回包丢失，客户端重发同一脚本），
-- 直接返回 "OK"，不重置 TTL：续期与失锁判定都以首次发出时刻为基准，
-- 顺延过期时间会让租约活得比 Go 层算好的安全余量更久。
if held == id then
    return "OK"
end
-- 只有 key 不存在时才写入（NX），不会覆盖他人持有的锁；写入与毫秒级过期原子完成。
-- 成功返回 "OK"；已被他人持有返回 nil（Go 层收到 redis.Nil，视为本次未取到锁）。
return redis.call("SET", key, id, "NX", "PX", ttl)
