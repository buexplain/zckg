// Package zclock 提供租约锁：取锁时写入一个本周期唯一的 token，
// 持锁期间由后台看门狗按 TTL/3 续期，调用方通过 Context 派生的 ctx 感知“失去锁”。
// 提供两种实现，共同满足 Locker 接口：
//   - RedisLock：基于 Redis 的跨进程锁，Lua 脚本在 Redis 端先校验 token 再续期或删除；
//   - LocalLock：单机单进程锁，在包内按 key 分片的注册表中先校验 token 再续期或删除。
//
// 锁值是 token 而不是固定值：续期与删除都在持有租约的存储端先校验 token 再动手，
// 所以租约过期后被他人拿走的锁，不会被旧持有者误续或误删。
//
// 持锁期间一旦无法再确认独占，就关闭本周期的 lost 通道，任务 ctx 以 ErrLockLost 取消，
// 任务必须尽快停止写入。两种实现的失锁判定不同：
//   - RedisLock 有五种：续期发现锁已不属于本实例（键不存在、已过期或已被他人持有）；
//     重复取锁刷新现有租约时发现锁已不属于本实例；连续 renewMaxFailures 次续期失败
//     （单次抖动不中止任务）；已到租约安全截止时间，即再续期成功也来不及在过期前停下任务；
//     持锁超过最长时限（忘记 Release 的兜底，之后锁按 TTL 自然过期）。
//   - LocalLock 有三种：持锁超过最长时限；看门狗续期发现注册表中的租约已过期或已被他人持有；
//     重复取锁刷新现有租约时发现租约已过期或已被他人持有。
//
// 正常释放不会取消任务 ctx：Release 只停止续期并按 token 删除。
//
// 所有 Redis 写操作都不依赖客户端是否遵守 ctx：eval 自己掐表，
// 迟到的回包不会被采信，已发出但未确认的取锁写入会按 token 清理。
package zclock

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
	"uuid"

	"github.com/redis/go-redis/v9"
)

// 三个脚本都把“校验 token + 写入”放在 Redis 端一次完成，避免先读后写的竞态。
// lockScript.lua：key 不存在时写入 token 并设置过期时间，返回 OK；带 refresh 标记时只校验
// token 并刷新过期时间，不匹配返回 nil；用同一 token 重试时直接返回 OK，不重置 TTL。
// renewScript.lua：只在值仍等于 token 时刷新 TTL，返回 1；否则返回 0，绝不新建锁。
// delScript.lua：只在值仍等于 token 时删除，返回 1；否则返回 0。

//go:embed lockScript.lua
var lockLuaScript string

//go:embed renewScript.lua
var renewLuaScript string

//go:embed delScript.lua
var delLuaScript string

// RedisLock 的时间预算与阈值（MinTTL 同时供 LocalLock 构造校验使用）。
// RedisLock 取锁、续期、释放的每一段等待都有上限：客户端不按 ctx 截止返回时
// 由库自己掐表（见 eval），所以预算必须显式给出，不能寄希望于客户端配置。
const (
	// renewTimeout 是单次 Redis 命令的默认预算。
	renewTimeout = 5 * time.Second
	// acquireAttemptTimeout 是单次取锁尝试的上限，与续期共用同一条链路。
	acquireAttemptTimeout = renewTimeout
	// watchdogStopTimeout 是 Release 等待看门狗退出的上限：看门狗的等待都挂在 ctx 上，
	// 正常会立刻退出，这个上限只防它被卡住。
	watchdogStopTimeout = renewTimeout + time.Second
	// renewMaxFailures 是判定失锁前允许的连续续期失败次数，单次抖动不中止任务。
	renewMaxFailures = 2
	// maxHoldTimeout 是忘记 Release 的兜底：到点后停止续期，让锁按 TTL 自然过期。
	maxHoldTimeout = 24 * time.Hour

	// ReleaseTimeout 覆盖等待看门狗退出和发送删除命令的两段预算。
	ReleaseTimeout = watchdogStopTimeout + renewTimeout
	// MinTTL 保证每 TTL/3 续期的间隔至少为 100ms；生产用途应取秒级。
	MinTTL = 300 * time.Millisecond
)

// ErrLockLost 表示不再能确认独占；任务收到该取消原因后必须尽快停止写入。
// 五种失锁判定依据见包注释；Context 派生的任务 ctx 以它作为取消原因。
var ErrLockLost = errors.New("zclock: 已失去锁")

// errRefreshLost 只在包内用于终止重复取锁的重试：现有租约已断开，本次调用必须返回失败，
// 不能转成新周期；AcquireWithError 对外统一返回 (false, nil)。
var errRefreshLost = errors.New("zclock: 重复取锁时现有租约已丢失")

// RedisLock 是一份 Redis 租约，不可按值复制；等待同一实例的内部互斥锁时不能用 ctx 中断。
//
// 一次成功取锁称为一个“周期”。构造期固定的字段：
//   - redis：并发安全的 Redis 客户端，可被多个实例共享；
//   - key：租约键；
//   - ttl：每次写入的过期时间；
//   - maxHold：最长持锁时间，0 表示不限制；
//   - stopTimeout：释放时等看门狗退出的上限。
//
// mu 保护下列周期状态，取锁与释放都整段持有它：
//   - id：当前周期的 token；释放未获确认时保留，换新的 ctx 可重试；
//   - status：当前是否持锁；判定失锁后仍为 true，直到释放或下一次取锁；
//   - stopWatchdog / watchdogDone：取消当前看门狗的 ctx，以及它退出时关闭的通道；
//   - lost / markLost：本周期失去独占时关闭的通道，以及只关闭一次的关闭函数
//     （返回是否真的由本次调用关闭）；
//   - releasedByCaller：释放已开始时置位，使此后的“失锁”不再关闭 lost。
//
// 重复取锁沿用当前周期的那组通道，失锁或释放后重新取锁才换新的一组。
type RedisLock struct {
	redis       redis.UniversalClient
	key         string
	ttl         time.Duration
	maxHold     time.Duration
	stopTimeout time.Duration

	mu               sync.Mutex
	id               string // 当前周期或待确认释放的 token；清理失败时保留以便重试。
	status           bool
	stopWatchdog     context.CancelFunc
	watchdogDone     chan struct{}
	lost             chan struct{}
	markLost         func() bool
	releasedByCaller *atomic.Bool
}

// ============================== 公开方法 ==============================

// New 可并发调用；竞争同一 key 的各方应各自 New，可共享并发安全的 Redis 客户端。
// 客户端为 nil、key 为空或 ttl < MinTTL 时 panic：这三项一旦有误，后续所有时序保证
// 都不成立，静默兜底只会把问题推迟成更难查的双跑。
func NewRedisLock(redis redis.UniversalClient, key string, ttl time.Duration) *RedisLock {
	// interface == nil 拦不住 typed nil（如 var c *redis.Client; NewRedisLock(c, ...)），
	// 后者会一路漏到 Eval 才 panic，把参数错误推迟成运行期故障
	if redis == nil || (reflect.ValueOf(redis).Kind() == reflect.Pointer && reflect.ValueOf(redis).IsNil()) {
		panic("zclock.NewRedisLock: redis client must not be nil")
	}
	if key == "" {
		panic("zclock.NewRedisLock: key must not be empty")
	}
	if ttl < MinTTL {
		panic(fmt.Sprintf("zclock.NewRedisLock: ttl %v is less than MinTTL %v", ttl, MinTTL))
	}
	return &RedisLock{
		redis:       redis,
		key:         key,
		ttl:         ttl,
		maxHold:     maxHoldTimeout,
		stopTimeout: watchdogStopTimeout,
	}
}

// Acquire 不应与同实例的取锁或释放并发调用；等待预算与重复取锁语义同 AcquireWithError，
// 需要区分竞争失败与 Redis 故障时请用后者。
// Redis 故障会被记成错误日志后吞掉，调用方只看到 false。
func (rl *RedisLock) Acquire(ctx context.Context, blocking time.Duration) bool {
	ok, err := rl.AcquireWithError(ctx, blocking)
	if err != nil {
		slog.Default().Error("Error on acquiring lock", "zckg", "zclock", "key", rl.key, "error", err)
	}
	return ok
}

// AcquireWithError 不应与同实例的取锁或释放并发调用。blocking 为含首次尝试的预算，0 只试
// 一次；竞争失败或调用方取消返回 (false, nil)，Redis 故障返回 error。
//
// 重复取锁语义按调用开始时的状态划分：
//   - 仍持有未失锁租约：本次调用只续现有租约，不增加持有计数，不新建看门狗；续约成功返回
//     true。续约发现锁已不属于本实例时立即判定失锁并返回 (false, nil)，即使 blocking 预算
//     未用完也不重试、不转成新周期；续约遇到其它错误时在预算内按下面的间隔重试，预算耗尽
//     返回 error。重试期间当前周期失锁或被释放，本次调用同样直接返回 (false, nil)。
//   - 未持锁或当前周期已判定失锁：本次调用按新的取锁处理（新 token、新周期），blocking
//     内对竞争失败或 Redis 故障照常重试。已断开的租约本身不会被恢复，要重新取锁必须发起
//     新的调用。
//
// 竞争失败后按 130~169ms 的随机间隔重试直到预算耗尽：随机化是为了打散同时等待的各方，
// 避免它们在同一时刻醒来又一起落空。已取消的 ctx 不会向 Redis 发出任何命令。
func (rl *RedisLock) AcquireWithError(ctx context.Context, blocking time.Duration) (bool, error) {
	if ctx.Err() != nil {
		return false, nil
	}
	renewOnly := rl.holdingActiveLease()
	var deadline time.Time
	if blocking > 0 {
		deadline = time.Now().Add(blocking)
	}
	var lastErr error
	for {
		if ctx.Err() != nil {
			return false, nil
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			if lastErr != nil {
				return false, fmt.Errorf("zclock: 获取锁 %q 失败: %w", rl.key, lastErr)
			}
			return false, nil
		}
		ok, err := rl.acquire(ctx, deadline, renewOnly)
		if ok {
			return true, nil
		}
		if errors.Is(err, errRefreshLost) {
			return false, nil
		}
		if ctx.Err() != nil {
			return false, nil
		}
		lastErr = err
		if blocking <= 0 {
			if lastErr != nil {
				return false, fmt.Errorf("zclock: 获取锁 %q 失败: %w", rl.key, lastErr)
			}
			return false, nil
		}
		retryAfter := time.Duration(130+rand.IntN(40)) * time.Millisecond
		timer := time.NewTimer(min(retryAfter, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, nil
		case <-timer.C:
		}
	}
}

// Context 可并发调用，包括与取锁或释放交错，但只读取当时的租约；应在取锁成功后、释放前调用。
// 未持锁时返回 parent；失锁以 ErrLockLost 取消，正常释放不触发取消，调用方仍需调用 cancel。
//
// 监听 goroutine 在 lost、done、ctx 三者之一就绪时退出。看门狗总是先关闭 lost 再退出，
// 所以看到 done 时还要复查一次 lost，避免“失锁与看门狗退出几乎同时发生”时漏掉取消。
func (rl *RedisLock) Context(parent context.Context) (context.Context, context.CancelFunc) {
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

// PTTL 直接查询 Redis 中锁 key 的剩余有效期（毫秒精度），不校验 token 归属与本地持锁状态：
// 锁失锁后若 key 已被他人持有，返回的是他人租约的剩余时间。key 不存在（已过期、已释放或从未
// 取锁成功）时返回 (0, nil)；key 存在但没有过期时间违反 zclock 租约约定，返回 error。
// 已取消的 ctx 不会向 Redis 发出命令。
func (rl *RedisLock) PTTL(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	pttl, err := rl.redis.PTTL(ctx, rl.key).Result()
	if err != nil {
		return 0, fmt.Errorf("zclock: 查询锁 %q 的剩余有效期: %w", rl.key, err)
	}
	// go-redis 把 Redis 的 -1（无过期时间）与 -2（key 不存在）原样映射成负的 time.Duration。
	switch pttl {
	case -2:
		return 0, nil
	case -1:
		return 0, fmt.Errorf("zclock: 锁 %q 没有设置过期时间", rl.key)
	default:
		return pttl, nil
	}
}

// Release 可与同实例的 Release 并发，内部串行，但不得与取锁并发；停止续期并按 token 删除，
// 未获确认时返回 false，可用新的 ctx 重试。
//
// 先置 releasedByCaller 再停看门狗：此后看门狗即使判定失锁也不会关闭 lost，正常释放不应
// 中止任务。等待看门狗退出有上限，超时只记日志并继续删除——删除按 token 校验，
// 即使看门狗还没退出也不会误删别人的锁。
//
// 删除未获确认时保留 id，调用方换一个新的 ctx 重试即可；已取消的 ctx 不会发出删除命令。
func (rl *RedisLock) Release(ctx context.Context) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.id == "" {
		return true
	}
	if rl.status {
		rl.status = false
		rl.releasedByCaller.Store(true)
		rl.stopWatchdog()
		timer := time.NewTimer(rl.stopTimeout)
		defer timer.Stop()
		select {
		case <-rl.watchdogDone:
		case <-ctx.Done():
		case <-timer.C:
			slog.Default().Error("Watchdog: 释放锁时等待看门狗退出超时", "zckg", "zclock", "key", rl.key, "timeout", rl.stopTimeout)
		}
	}
	deleteCtx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()
	if err := rl.delete(deleteCtx, rl.id); err != nil {
		slog.Default().Error("Error on releasing lock", "zckg", "zclock", "key", rl.key, "error", err)
		return false
	}
	rl.id = ""
	return true
}

// ============================== 内部实现 ==============================

// holdingActiveLease 在 AcquireWithError 入口判定本次调用是不是重复取锁：只有仍持有未失锁
// 租约时才是。判定在调用开始时锁定，重试期间即使周期失锁也不会转成新周期。
func (rl *RedisLock) holdingActiveLease() bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.status && !isClosed(rl.lost)
}

// acquire 执行一次取锁尝试，整段持有实例互斥锁，因此同实例的取锁与释放天然串行。
//
// 两条路径：
//   - refresh：实例仍持锁且本周期未失锁，只让 Redis 校验 token 并刷新过期时间。它不新建
//     看门狗，也就不存在“重复取锁之前派生的 ctx 挂在已退出的旧看门狗上、之后真的失锁
//     也永远不会取消”的窗口；
//   - 新周期：生成新的 token，成功后启动新的看门狗与 lost 通道。
//
// renewOnly 为 true 表示本次 AcquireWithError 调用开始时正持有未失锁租约（重复取锁）：只允许
// 走 refresh 路径；若等待实例互斥锁期间周期已被释放或判定失锁，直接返回 errRefreshLost 终止
// 重试，不转入新周期。新取锁调用传 false。
//
// refresh 发现锁已不属于本实例时关闭本周期的 lost 通道（确实由本次调用关闭时记错误日志）、
// 停止看门狗并返回 errRefreshLost；该错误只在包内用于终止重试，AcquireWithError 对外返回
// (false, nil)。
//
// 单次尝试的预算取 min(取锁上限, 租约安全余量, 最长持锁时间（仅新周期）, 调用方预算)。
// 预算到点后 eval 仍会返回，但迟到的 OK 不会被采信，已写入的 token 交给 cleanup 按 token 清理。
func (rl *RedisLock) acquire(ctx context.Context, deadline time.Time, renewOnly bool) (bool, error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if ctx.Err() != nil {
		return false, nil
	}
	refresh := rl.status && !isClosed(rl.lost)
	if renewOnly && !refresh {
		return false, errRefreshLost
	}
	id := rl.id
	var cleanup func()
	if !refresh {
		id = uuid.NewV7().String()
		cleanup = func() { rl.cleanupAcquire(id) }
	}
	started := time.Now()
	budget := min(acquireAttemptTimeout, rl.leaseBudget())
	// 最长持锁时间只约束新周期：重复取锁不重新计时。
	if !refresh && rl.maxHold > 0 {
		budget = min(budget, rl.maxHold)
	}
	attemptDeadline := started.Add(budget)
	if !deadline.IsZero() && deadline.Before(attemptDeadline) {
		attemptDeadline = deadline
	}
	attemptCtx, cancel := context.WithDeadline(ctx, attemptDeadline)
	defer cancel()
	cmd, err := rl.eval(attemptCtx, lockLuaScript, cleanup, id, rl.ttl.Milliseconds(), refresh)
	// refresh 路径收到 nil，说明租约已过期或已被他人持有：本周期立即失锁。
	if errors.Is(err, redis.Nil) {
		if refresh {
			if rl.markLost() {
				slog.Default().Error("zclock: 重复取锁发现锁已不属于本实例，正在中止任务", "zckg", "zclock", "key", rl.key)
			}
			rl.stopWatchdog()
			return false, errRefreshLost
		}
		return false, nil
	}
	// 回包必须是 OK：其它内容按失败处理，避免把不确定的写入当成取锁成功。
	if err == nil {
		if text, textErr := cmd.Text(); textErr != nil || text != "OK" {
			err = fmt.Errorf("zclock: unexpected acquire reply %q: %v", text, textErr)
		}
	}
	if err != nil {
		// 命令已发出但未确认：无法确定锁是否被写入，按 token 清理。
		if cmd != nil && cleanup != nil {
			go cleanup()
		}
		// 调用方已取消时，Redis 故障不作为错误上报。
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}
	// 续期式取锁不新建看门狗；若此刻本周期已被判定失锁，立即按失锁终止重试。
	if refresh {
		if isClosed(rl.lost) {
			return false, errRefreshLost
		}
		return true, nil
	}

	watchCtx, stop := context.WithCancel(context.Background())
	done, lost := make(chan struct{}), make(chan struct{})
	released := new(atomic.Bool)
	// markLost 只关闭一次 lost：看门狗与重复取锁可能同时判定失锁。
	// released 置位后不再关闭，保证正常释放不会中止任务。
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

// eval 发出一条脚本命令，并按 ctx 自己掐表等待结果。
//
// 客户端可能不按 ctx 截止返回（默认 ContextTimeoutEnabled=false 时按 ReadTimeout 走并重发），
// 而“停止等待”并不能撤回已经发出的写入，所以时序由这里掌握：
//   - 发出前查两次 ctx：外层一次、发命令的 goroutine 里一次，两次之间已取消就不碰 Redis；
//   - 回包到达后再查一次 ctx 与截止时间：迟到的回包一律不采信，但仍把 cmd 返回给调用方，
//     调用方据此判断“命令已发出”并清理未确认的取锁写入；
//   - 等待被 ctx 打断时，发命令的 goroutine 在客户端 Eval 返回后自行退出：它要么把结果交给外层，
//     要么发现 ctx 已取消后自行退出；此时若回包不是“未取到锁”（redis.Nil，什么都没写入），
//     就回调 onAbandonedAcquire 清理。若客户端 Eval 永不返回，该 goroutine 会随该调用滞留，
//     库无法强制作废不遵守 ctx 的底层调用。
func (rl *RedisLock) eval(ctx context.Context, script string, onAbandonedAcquire func(), args ...any) (*redis.Cmd, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make(chan *redis.Cmd)
	go func() {
		if ctx.Err() != nil {
			return
		}
		cmd := rl.redis.Eval(ctx, script, []string{rl.key}, args...)
		select {
		case result <- cmd:
		case <-ctx.Done():
			// 外层已放弃等待：结果没人接收，按“命令已发出”处理。
			if onAbandonedAcquire != nil && !errors.Is(cmd.Err(), redis.Nil) {
				onAbandonedAcquire()
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case cmd := <-result:
		if err := ctx.Err(); err != nil {
			return cmd, err
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return cmd, context.DeadlineExceeded
		}
		return cmd, cmd.Err()
	}
}

// cleanupAcquire 按 token 删除一次“已发出但未确认”的取锁写入。
// 脚本只删值等于该 token 的键，所以即使租约已过期并被他人拿走也不会误删。
// 删除失败只记日志：锁会按 TTL 自然过期，不值得为此阻塞调用方。
func (rl *RedisLock) cleanupAcquire(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), renewTimeout)
	defer cancel()
	if err := rl.delete(ctx, id); err != nil {
		slog.Default().Warn("zclock: 无法确认已清理未确认的锁，等待 TTL 过期", "zckg", "zclock", "key", rl.key, "error", err)
	}
}

// watchdog 在一个持锁周期内按 TTL/3 续期，直到 ctx 被取消（释放）或判定失锁。
// 它是关闭 lost 的主要来源，退出时关闭 done，释放方据此确认不会再有续期发出。
//
// 每次唤醒先算出 limit（租约安全截止时间与最长持锁时间中较早者）：
//   - 还没到 limit 才发续期；到点说明再续期也来不及，直接进入判定；
//   - 续期返回 0 说明锁已属于他人，立即失锁；
//   - 续期出错先累计次数，连续 renewMaxFailures 次才失锁，单次抖动不中止任务；
//   - 续期成功则把安全截止时间从发出时刻顺延一个预算，并清零失败计数。
//
// 失锁只关闭 lost、不主动删除：任务可能还在写数据，删锁等于主动开放双跑。
func (rl *RedisLock) watchdog(ctx context.Context, id string, started time.Time, done chan struct{}, markLost func() bool) {
	defer close(done)
	interval := rl.ttl / 3
	budget := rl.leaseBudget()
	safeUntil := started.Add(budget)
	nextRenew := started.Add(interval)
	holdUntil := started.Add(rl.maxHold)
	failures := 0
	for {
		limit := safeUntil
		if rl.maxHold > 0 && holdUntil.Before(limit) {
			limit = holdUntil
		}
		wakeAt := nextRenew
		if limit.Before(wakeAt) {
			wakeAt = limit
		}
		timer := time.NewTimer(time.Until(wakeAt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		// 被定时器唤醒后 ctx 可能已取消：直接退出、不再续期。
		// 释放流程正是靠这一点保证“停止续期”之后不会再发出任何续期请求。
		if ctx.Err() != nil {
			return
		}

		sentAt := time.Now()
		var n int64
		var err error
		if sentAt.Before(limit) {
			attemptDeadline := sentAt.Add(renewTimeoutFor(rl.ttl))
			if limit.Before(attemptDeadline) {
				attemptDeadline = limit
			}
			attemptCtx, cancel := context.WithDeadline(ctx, attemptDeadline)
			n, err = rl.renew(attemptCtx, id)
			cancel()
		}
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		switch {
		case rl.maxHold > 0 && !now.Before(holdUntil):
			if markLost() {
				slog.Default().Error("Watchdog: 持锁已超过最长时限，停止续期，锁将在 TTL 后自然过期",
					"zckg", "zclock", "key", rl.key, "held", now.Sub(started).Round(time.Millisecond), "maxHold", rl.maxHold)
			}
			return
		case !now.Before(safeUntil):
			if markLost() {
				slog.Default().Error("Watchdog: 已到租约安全截止时间，停止续期", "zckg", "zclock", "key", rl.key)
			}
			return
		case err != nil:
			failures++
			if failures >= renewMaxFailures {
				if markLost() {
					slog.Default().Error("Watchdog: 连续续期失败，已无法保证持锁，正在中止任务",
						"zckg", "zclock", "key", rl.key, "consecutive", failures, "threshold", renewMaxFailures, "error", err)
				}
				return
			}
			slog.Default().Warn("Watchdog: failed to renew lock", "zckg", "zclock", "key", rl.key, "consecutive", failures, "error", err)
		case n == 0:
			if markLost() {
				slog.Default().Error("Watchdog: 锁已不属于本实例，正在中止任务", "zckg", "zclock", "key", rl.key)
			}
			return
		default:
			failures = 0
			safeUntil = sentAt.Add(budget)
		}
		// 下一次续期从发出时刻起算，避免续期耗时挤占间隔。
		nextRenew = sentAt.Add(interval)
	}
}

// renew 按 token 续期：返回 1 表示续期成功，0 表示锁已不属于本实例（键不存在、已过期
// 或已被他人持有）。脚本只续期、不创建，所以释放之后迟到的续期不会把锁重新建出来。
func (rl *RedisLock) renew(ctx context.Context, id string) (int64, error) {
	cmd, err := rl.eval(ctx, renewLuaScript, nil, id, rl.ttl.Milliseconds())
	if err != nil {
		return 0, err
	}
	return cmd.Int64()
}

// delete 按 token 删除租约：脚本只在值仍等于 token 时才删，是否真的删到不关心。
func (rl *RedisLock) delete(ctx context.Context, id string) error {
	cmd, err := rl.eval(ctx, delLuaScript, nil, id)
	if err != nil {
		return err
	}
	_, err = cmd.Int64()
	return err
}

// ============================== 工具函数 ==============================

// isClosed 判断通道是否已关闭，不阻塞。
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// leaseBudget 是从写入时刻算起、仍能保证“任务来得及在过期前停下”的安全余量：
// 租约时长减去一次续期预算。Redis 会把过期时间截断到毫秒，这里同样截断以免高估。
func (rl *RedisLock) leaseBudget() time.Duration {
	return rl.ttl.Truncate(time.Millisecond) - renewTimeoutFor(rl.ttl)
}

// renewTimeoutFor 是单次续期的预算：不超过固定上限，也不超过 TTL 的六分之一，
// 保证续期挂住时能在租约过期之前判定失锁，而不是等到锁被别人拿走。
func renewTimeoutFor(ttl time.Duration) time.Duration {
	return min(renewTimeout, ttl/6)
}
