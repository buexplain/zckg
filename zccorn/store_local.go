package zccorn

import (
	"context"
	"sync"
	"time"
)

// localMarker 周期幂等标记的单机实现：进程内 map，key 记过期时刻。
// 没有后台过期机制，每次认领顺手清掉已过期的标记，否则 key 会无限增长
type localMarker struct {
	mu    sync.Mutex
	marks map[string]time.Time
}

// localMarks 进程级共享的周期标记表。zclock 的进程内租约表是包级全局的，标记必须与它
// 同范围：同进程内两个同 keyPrefix 的 NewLocal 调度器若各持一份标记，锁互斥成立而周期
// 幂等不成立，同一周期会被两个调度器各执行一次
var localMarks = &localMarker{marks: make(map[string]time.Time)}

func (m *localMarker) claim(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		// 与 Redis 实现同口径：ctx 已取消时写入必然失败，调用方不会把它算成故障
		return false, err
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		// 等锁期间 ctx 也可能被取消：拿到锁后复查，不能把已取消的认领写成成功
		return false, err
	}
	for k, expires := range m.marks {
		if !expires.After(now) {
			delete(m.marks, k)
		}
	}
	if _, ok := m.marks[key]; ok {
		return false, nil
	}
	// owner 不保留：它只在 redis-cli 里用于排查"这个周期被谁认领了"，进程内无处可查
	m.marks[key] = now.Add(ttl)
	return true, nil
}
