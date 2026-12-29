package zclock

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
	"uuid"
)

const localLockShardCount = 64

// localLockStore 是同一进程内所有 LocalLock 共享的寄存器，按 key 分片降低不同 key 之间的锁竞争。
type localLockStore struct {
	shards [localLockShardCount]localLeaseShard
}

type localLeaseShard struct {
	mu      sync.Mutex
	entries map[string]*localLeaseEntry
}

// localLeaseEntry 是某个 key 的当前租约；notify 在租约被删除或自然过期时关闭，唤醒等待者。
type localLeaseEntry struct {
	token     string
	expiresAt time.Time
	notify    chan struct{}
	cleanup   *time.Timer
}

var localLeaseStore localLockStore

// shard 用 FNV-1a 把 key 映射到分片。
func (s *localLockStore) shard(key string) *localLeaseShard {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return &s.shards[h%localLockShardCount]
}

// tryCreate 在租约不存在或已过期时为 key 写入新周期租约；已有未过期租约时返回其通知通道，
// 调用方可在通道关闭（释放或自然过期）后重试。
func (s *localLockStore) tryCreate(key string, now time.Time, ttl time.Duration) (token string, wait <-chan struct{}, ok bool) {
	shard := s.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if entry, exists := shard.entries[key]; exists {
		if now.Before(entry.expiresAt) {
			return "", entry.notify, false
		}
		s.removeEntryLocked(shard, key, entry)
	}
	token = uuid.NewV7().String()
	entry := &localLeaseEntry{
		token:     token,
		expiresAt: now.Add(ttl),
		notify:    make(chan struct{}),
	}
	entry.cleanup = time.AfterFunc(ttl, func() { s.expireEntry(shard, key, entry) })
	if shard.entries == nil {
		shard.entries = make(map[string]*localLeaseEntry)
	}
	shard.entries[key] = entry
	return token, nil, true
}

// expireEntry 在租约到期时清理注册表条目，防止不再被访问的 key 残留。
func (s *localLockStore) expireEntry(shard *localLeaseShard, key string, entry *localLeaseEntry) {
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if shard.entries[key] != entry {
		return
	}
	if time.Now().Before(entry.expiresAt) {
		return
	}
	s.removeEntryLocked(shard, key, entry)
}

// removeEntryLocked 删除条目、关闭通知通道并停止过期清理定时器；调用方必须持有分片锁。
func (s *localLockStore) removeEntryLocked(shard *localLeaseShard, key string, entry *localLeaseEntry) {
	close(entry.notify)
	entry.cleanup.Stop()
	delete(shard.entries, key)
}

// renew 按 token 续期进程内租约：只有租约仍属于该 token 且未过期时才续期。
func (s *localLockStore) renew(key, token string, ttl time.Duration) int64 {
	now := time.Now()
	shard := s.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.entries[key]
	if !ok || entry.token != token {
		return 0
	}
	if !now.Before(entry.expiresAt) {
		s.removeEntryLocked(shard, key, entry)
		return 0
	}
	entry.expiresAt = now.Add(ttl)
	entry.cleanup.Reset(ttl)
	return 1
}

// delete 按 token 删除进程内租约，不误删已被他人持有的 key。
func (s *localLockStore) delete(key, token string) {
	shard := s.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if entry, ok := shard.entries[key]; ok && entry.token == token {
		s.removeEntryLocked(shard, key, entry)
	}
}

// pttl 返回 key 的剩余租约时间；不存在或已过期时返回 0，并清理过期条目。
func (s *localLockStore) pttl(key string) time.Duration {
	shard := s.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.entries[key]
	if !ok {
		return 0
	}
	remaining := time.Until(entry.expiresAt)
	if remaining <= 0 {
		s.removeEntryLocked(shard, key, entry)
		return 0
	}
	return remaining
}

// LocalLock 是单机单进程内的租约锁，实现 Locker；竞争同一 key 的实例共享进程内注册表，不跨进程。
// 一次成功取锁同样称为一个“周期”，周期状态与 RedisLock 一致：
//   - id：当前周期或待确认释放的 token；释放未获确认时保留，换新的 ctx 可重试；
//   - status：当前是否持锁；判定失锁后仍为 true，直到释放或下一次取锁；
//   - stopWatchdog / watchdogDone：取消当前看门狗的 ctx，以及它退出时关闭的通道；
//   - lost / markLost：本周期失去独占时关闭的通道，以及只关闭一次的关闭函数；
//   - releasedByCaller：释放已开始时置位，使此后的“失锁”不再关闭 lost。
//
// 与 RedisLock 不同，续期、删除与查询都在进程内完成，不需要网络预算；失锁判定有三种：
// 持锁超过最长时限（忘记 Release 的兜底）、看门狗续期发现租约已过期/已被他人持有、
// 重复取锁刷新现有租约时发现租约已过期/已被他人持有。
// 竞争同一 key 的阻塞取锁通过条目通知通道唤醒（释放或自然过期时立即重试），不按随机间隔轮询。
type LocalLock struct {
	key     string
	ttl     time.Duration
	maxHold time.Duration

	mu               sync.Mutex
	id               string // 当前周期或待确认释放的 token；释放未获确认时保留以便重试。
	status           bool
	stopWatchdog     context.CancelFunc
	watchdogDone     chan struct{}
	lost             chan struct{}
	markLost         func() bool
	releasedByCaller *atomic.Bool
}

var _ Locker = (*LocalLock)(nil)

// ============================== 公开方法 ==============================

// NewLocalLock 构造一份进程内租约，可并发调用。key 为空或 ttl < MinTTL 时 panic：
// 与 RedisLock 保持同一构造契约，竞争同一 key 的各方应各自 NewLocalLock。
func NewLocalLock(key string, ttl time.Duration) *LocalLock {
	if key == "" {
		panic("zclock.NewLocalLock: key must not be empty")
	}
	if ttl < MinTTL {
		panic(fmt.Sprintf("zclock.NewLocalLock: ttl %v is less than MinTTL %v", ttl, MinTTL))
	}
	return &LocalLock{
		key:     key,
		ttl:     ttl,
		maxHold: maxHoldTimeout,
	}
}

// Acquire 是 AcquireWithError 的 bool 包装；进程内实现不会产生 Redis 故障，因此不会返回 error。
func (rl *LocalLock) Acquire(ctx context.Context, blocking time.Duration) bool {
	ok, _ := rl.AcquireWithError(ctx, blocking)
	return ok
}

// AcquireWithError 与 RedisLock 的语义一致：blocking 为含首次尝试的预算，0 只试一次；
// 竞争失败或调用方取消返回 (false, nil)。进程内实现不产生其它错误。
func (rl *LocalLock) AcquireWithError(ctx context.Context, blocking time.Duration) (bool, error) {
	return rl.acquireBlocking(ctx, blocking), nil
}

// Context 与 RedisLock 的语义一致：返回随锁失效而取消的任务 ctx，未持锁时返回 parent。
func (rl *LocalLock) Context(parent context.Context) (context.Context, context.CancelFunc) {
	rl.mu.Lock()
	status, lost, done := rl.status, rl.lost, rl.watchdogDone
	rl.mu.Unlock()
	if !status {
		slog.Default().Warn("zclock: 未持锁就调用 Context，返回的 ctx 不会随锁失效取消", "zckg", "zclock", "key", rl.key)
		return parent, func() {}
	}
	ctx, cancel := context.WithCancelCause(parent)
	if isClosed(lost) {
		cancel(ErrLockLost)
	} else {
		go func() {
			select {
			case <-lost:
				cancel(ErrLockLost)
			case <-done:
				if isClosed(lost) {
					cancel(ErrLockLost)
				}
			case <-ctx.Done():
			}
		}()
	}
	return ctx, func() { cancel(nil) }
}

// PTTL 与 RedisLock.PTTL 语义一致：返回进程内注册表中该 key 的剩余租约时间，不校验 token 归属
// 与本地持锁状态。key 不存在或已过期时返回 (0, nil)；已取消的 ctx 直接返回 ctx 错误，不访问注册表。
func (rl *LocalLock) PTTL(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return localLeaseStore.pttl(rl.key), nil
}

// Release 与 RedisLock 的语义一致：未持锁（无 token）时幂等返回 true；停止看门狗并按 token 删除；
// 已取消的 ctx 不会删除租约、返回 false 并保留 token，可用新的 ctx 重试。
// 等待看门狗退出不需要超时上限：看门狗退出路径只含进程内操作，失锁日志在关闭 done 之后写入，
// 即使 slog handler 阻塞也不会拖住释放。
func (rl *LocalLock) Release(ctx context.Context) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.id == "" {
		return true
	}
	if rl.status {
		rl.status = false
		rl.releasedByCaller.Store(true)
		rl.stopWatchdog()
		<-rl.watchdogDone
	}
	if ctx.Err() != nil {
		slog.Default().Error("Error on releasing lock", "zckg", "zclock", "key", rl.key, "error", ctx.Err())
		return false
	}
	rl.deleteLocal(rl.id)
	rl.id = ""
	return true
}

// ============================== 内部实现 ==============================

// holdingActiveLease 判定本次调用是不是重复取锁：只有仍持有未失锁租约时才是。
func (rl *LocalLock) holdingActiveLease() bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.status && !isClosed(rl.lost)
}

// acquireBlocking 在 blocking 预算内尝试取锁；竞争时等待租约被释放或自然过期后立即重试。
func (rl *LocalLock) acquireBlocking(ctx context.Context, blocking time.Duration) bool {
	var deadline time.Time
	if blocking > 0 {
		deadline = time.Now().Add(blocking)
	}
	return rl.acquireUntil(ctx, deadline)
}

// acquireUntil 在 deadline 前反复尝试取锁；deadline 为零表示只试一次（blocking <= 0）。
func (rl *LocalLock) acquireUntil(ctx context.Context, deadline time.Time) bool {
	renewOnly := rl.holdingActiveLease()
	for {
		if ctx.Err() != nil {
			return false
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return false
		}
		ok, wait := rl.acquire(ctx, renewOnly)
		if ok {
			return true
		}
		if wait == nil || deadline.IsZero() {
			return false
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-wait:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
			return false
		}
	}
}

// acquire 执行一次本地取锁尝试，整段持有实例互斥锁。返回的等待通道非 nil 表示竞争失败且可等待
// 该通道关闭后重试；nil 表示成功或不可重试（刷新失锁、ctx 已取消）。
func (rl *LocalLock) acquire(ctx context.Context, renewOnly bool) (bool, <-chan struct{}) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if ctx.Err() != nil {
		return false, nil
	}
	refresh := rl.status && !isClosed(rl.lost)
	if renewOnly && !refresh {
		return false, nil
	}
	if refresh {
		if rl.renewLocal(rl.id) == 0 {
			if rl.markLost() {
				slog.Default().Error("zclock: 重复取锁发现锁已不属于本实例，正在中止任务", "zckg", "zclock", "key", rl.key)
			}
			rl.stopWatchdog()
			return false, nil
		}
		if isClosed(rl.lost) {
			return false, nil
		}
		return true, nil
	}

	started := time.Now()
	id, wait, ok := localLeaseStore.tryCreate(rl.key, started, rl.ttl)
	if !ok {
		return false, wait
	}
	watchCtx, stop := context.WithCancel(context.Background())
	done, lost := make(chan struct{}), make(chan struct{})
	released := new(atomic.Bool)
	// markLost 只关闭一次 lost：看门狗与重复取锁可能同时判定失锁。
	var once sync.Once
	markLost := func() bool {
		marked := false
		once.Do(func() {
			if !released.Load() {
				close(lost)
				marked = true
			}
		})
		return marked
	}
	rl.id, rl.status = id, true
	rl.stopWatchdog, rl.watchdogDone = stop, done
	rl.lost, rl.markLost, rl.releasedByCaller = lost, markLost, released
	go rl.watchdog(watchCtx, id, started, done, markLost)
	return true, nil
}

// renewLocal 按 token 续期进程内租约。
func (rl *LocalLock) renewLocal(id string) int64 {
	return localLeaseStore.renew(rl.key, id, rl.ttl)
}

// deleteLocal 按 token 删除进程内租约。
func (rl *LocalLock) deleteLocal(id string) {
	localLeaseStore.delete(rl.key, id)
}

// watchdog 在一个持锁周期内按 TTL/3 续期，直到 ctx 被取消（释放）或判定失锁。
// 失锁来源：持锁超过 maxHold，或续期发现租约已过期/已被他人持有。
// 退出时先关闭 done 再写失锁日志：slog handler 可能阻塞，而 Release 等待看门狗退出只应覆盖
// 停止续期的进程内路径，不能被日志写入拖成无界等待。
func (rl *LocalLock) watchdog(ctx context.Context, id string, started time.Time, done chan struct{}, markLost func() bool) {
	var logLost func()
	defer func() {
		close(done)
		if logLost != nil {
			logLost()
		}
	}()
	interval := rl.ttl / 3
	nextRenew := started.Add(interval)
	holdUntil := started.Add(rl.maxHold)
	for {
		wakeAt := nextRenew
		if rl.maxHold > 0 && holdUntil.Before(wakeAt) {
			wakeAt = holdUntil
		}
		timer := time.NewTimer(time.Until(wakeAt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		// 被定时器唤醒后 ctx 可能已取消：直接退出、不再续期。
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		if rl.maxHold > 0 && !now.Before(holdUntil) {
			if markLost() {
				held := now.Sub(started).Round(time.Millisecond)
				logLost = func() {
					slog.Default().Error("Watchdog: 持锁已超过最长时限，停止续期，锁将在 TTL 后自然过期",
						"zckg", "zclock", "key", rl.key, "held", held, "maxHold", rl.maxHold)
				}
			}
			return
		}
		if rl.renewLocal(id) == 0 {
			if markLost() {
				logLost = func() {
					slog.Default().Error("Watchdog: 锁已不属于本实例，正在中止任务", "zckg", "zclock", "key", rl.key)
				}
			}
			return
		}
		// 下一次续期从发出时刻起算，避免续期耗时挤占间隔。
		nextRenew = now.Add(interval)
	}
}
