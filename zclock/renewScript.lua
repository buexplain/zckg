-- 续期脚本：只续期，绝不创建
-- 锁key
local key = KEYS[1]
-- 锁value,随机字符串
local id = ARGV[1]
-- 过期时间
local ttl = ARGV[2]
-- 只有锁仍属于本实例才刷新 TTL，返回 1
if redis.call("GET", key) == id then
    redis.call("SET", key, id, "PX", ttl)
    return 1
end
-- 锁已不存在（过期 / 已被释放）或已被他人持有，返回 0 交给 Go 层判定“失去锁”。
-- 这里绝不能像抢锁脚本那样走 SET NX：Release 删锁之后迟到的续期请求会因此
-- 把锁重新创建出来，而那时没有任何人会再释放它
return 0
