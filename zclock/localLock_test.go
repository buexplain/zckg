package zclock

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// deleteLocalLeaseForTest 从注册表中移除指定 key 的租约条目并停止其清理定时器。
func deleteLocalLeaseForTest(key string) {
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if entry, ok := shard.entries[key]; ok {
		localLeaseStore.removeEntryLocked(shard, key, entry)
	}
}

// setLocalLeaseForTest 模拟外部写入/篡改 key 的租约条目，供过期与失锁类用例使用。
func setLocalLeaseForTest(key, token string, expiresAt time.Time) {
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if old, ok := shard.entries[key]; ok {
		localLeaseStore.removeEntryLocked(shard, key, old)
	}
	entry := &localLeaseEntry{token: token, expiresAt: expiresAt, notify: make(chan struct{})}
	entry.cleanup = time.AfterFunc(time.Hour, func() {})
	if shard.entries == nil {
		shard.entries = make(map[string]*localLeaseEntry)
	}
	shard.entries[key] = entry
}

// localEntryForTest 返回注册表中指定 key 的条目指针。
func localEntryForTest(t *testing.T, key string) *localLeaseEntry {
	t.Helper()
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.entries[key]
	if !ok {
		t.Fatalf("注册表中应存在 key %q 的租约", key)
	}
	return entry
}

// localLeaseExistsForTest 判断注册表中是否存在指定 key 的未清理条目。
func localLeaseExistsForTest(key string) bool {
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	_, ok := shard.entries[key]
	return ok
}

// releaseLocalOnCleanup 注册 LocalLock 用例收尾的释放：释放失败必须可见，不能静默吞掉。
func releaseLocalOnCleanup(t *testing.T, lock *LocalLock) {
	t.Helper()
	t.Cleanup(func() {
		if !lock.Release(context.Background()) {
			t.Errorf("用例收尾释放 LocalLock %q 失败", lock.key)
		}
	})
}

// localTestKey 返回进程内测试使用的唯一 key，并在用例结束后清理注册表残留。
func localTestKey(t *testing.T) string {
	t.Helper()
	key := "zclock:localtest:" + t.Name()
	t.Cleanup(func() { deleteLocalLeaseForTest(key) })
	return key
}

// requireLocalLeaseToken 读取进程内注册表中 key 的当前 token。
func requireLocalLeaseToken(t *testing.T, key string) string {
	t.Helper()
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.entries[key]
	if !ok {
		t.Fatalf("注册表中应存在 key %q 的租约", key)
	}
	return entry.token
}

// TestLocalLockAcquireRelease 验证 LocalLock 满足 Locker，并经接口值完成取锁、PTTL、竞争失败与释放。
func TestLocalLockAcquireRelease(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, 30*time.Second)
	var locker Locker = lock
	if !locker.Acquire(ctx, 0) {
		t.Fatal("首次取锁应成功")
	}
	releaseLocalOnCleanup(t, lock)

	ttl, err := locker.PTTL(ctx)
	if err != nil || ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("持锁时 PTTL 应为 (0, 30s] 内的剩余有效期，got ttl=%v err=%v", ttl, err)
	}
	requireLocalLeaseToken(t, key)

	contender := NewLocalLock(key, 30*time.Second)
	if ok, err := contender.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("同一 key 已被持有，竞争者非阻塞取锁应返回 (false, nil)，got ok=%v err=%v", ok, err)
	}
	if !locker.Release(ctx) {
		t.Fatal("释放锁失败")
	}
	if ttl, err := locker.PTTL(ctx); err != nil || ttl != 0 {
		t.Fatalf("释放后 PTTL 应返回 (0, nil)，got ttl=%v err=%v", ttl, err)
	}
	if !contender.Acquire(ctx, 0) {
		t.Fatal("释放后竞争者应能取锁")
	}
	if !contender.Release(ctx) {
		t.Fatal("竞争者释放锁失败")
	}
}

// TestLocalLockAcquireBlocking 验证 blocking 预算内重试、超时失败与等待期间 ctx 取消。
func TestLocalLockAcquireBlocking(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	holder := NewLocalLock(key, 30*time.Second)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 取锁失败")
	}
	releaseLocalOnCleanup(t, holder)

	// 竞争者先在首次尝试时失败，holder 释放后在预算内重试成功。
	contender := NewLocalLock(key, 30*time.Second)
	result := make(chan bool, 1)
	go func() {
		ok, err := contender.AcquireWithError(ctx, 2*time.Second)
		if err != nil {
			result <- false
			return
		}
		result <- ok
	}()
	time.Sleep(50 * time.Millisecond)
	if !holder.Release(ctx) {
		t.Fatal("holder 释放失败")
	}
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("holder 释放后竞争者应在预算内取锁成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("竞争者阻塞取锁超时")
	}
	if !contender.Release(ctx) {
		t.Fatal("竞争者释放失败")
	}

	// 预算耗尽返回 false。
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 重新取锁失败")
	}
	if contender.Acquire(ctx, 50*time.Millisecond) {
		t.Fatal("租约未释放时预算耗尽应取锁失败")
	}
	if !holder.Release(ctx) {
		t.Fatal("holder 再次释放失败")
	}

	// 等待期间调用方 ctx 取消应立即返回 false。
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 第三次取锁失败")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	done := make(chan bool, 1)
	go func() { done <- contender.Acquire(cancelCtx, 5*time.Second) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("ctx 已取消时不应取锁成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后取锁应立即返回")
	}
	if !holder.Release(ctx) {
		t.Fatal("holder 收尾释放失败")
	}
}

// TestLocalLockAcquireCanceledBeforeStart 验证已取消的 ctx 不访问注册表，且 acquire 入口复查 ctx。
func TestLocalLockAcquireCanceledBeforeStart(t *testing.T) {
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ok, err := lock.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("已取消的 ctx 应返回 (false, nil)，got ok=%v err=%v", ok, err)
	}
	if ok, wait := lock.acquire(ctx, false); ok || wait != nil {
		t.Fatalf("acquire 入口应拒绝已取消的 ctx，got ok=%v wait=%v", ok, wait)
	}
	requireLocalStoreMissing(t, key)
}

func requireLocalStoreMissing(t *testing.T, key string) {
	t.Helper()
	if localLeaseExistsForTest(key) {
		t.Fatalf("注册表中不应存在 key %q 的租约", key)
	}
}

// TestLocalLockReacquire 验证重复取锁只刷新当前租约、不叠加周期，一次 Release 即释放。
func TestLocalLockReacquire(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, 30*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	firstToken := requireLocalLeaseToken(t, key)

	if !lock.Acquire(ctx, 0) {
		t.Fatal("重复取锁应刷新现有租约并返回 true")
	}
	if token := requireLocalLeaseToken(t, key); token != firstToken {
		t.Fatalf("重复取锁不应更换 token，原 %q 现 %q", firstToken, token)
	}
	ttl, err := lock.PTTL(ctx)
	if err != nil || ttl <= 0 || ttl > 30*time.Second {
		t.Fatalf("重复取锁后 PTTL 应为有效剩余时间，got ttl=%v err=%v", ttl, err)
	}
	if !lock.Release(ctx) {
		t.Fatal("一次释放即应释放整个租约")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockReacquireRefreshLost 验证重复取锁刷新时发现租约已被删除必须判定失锁并返回 false，
// 不转入新周期。
func TestLocalLockReacquireRefreshLost(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	taskCtx, cancel := lock.Context(ctx)
	defer cancel()
	deleteLocalLeaseForTest(key)

	if ok, err := lock.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("刷新发现租约丢失应返回 (false, nil)，got ok=%v err=%v", ok, err)
	}
	requireLogContains(t, logs, "level=ERROR", "zckg=zclock", "zclock: 重复取锁发现锁已不属于本实例，正在中止任务", key)
	select {
	case <-taskCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("刷新失锁后任务 ctx 应被取消")
	}
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("任务 ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	if !lock.Release(ctx) {
		t.Fatal("失锁后释放应成功清理本地 token")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockRefreshRaceAfterLost 验证刷新续期成功的同时 lost 已被关闭时不采信成功结果：
// 取锁返回 false、任务 ctx 保持 ErrLockLost 取消、markLost 已关闭的 lost 不会被再次关闭，
// 且该路径不记录“重复取锁发现锁已不属于本实例”的失锁日志。
func TestLocalLockRefreshRaceAfterLost(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	taskCtx, taskCancel := lock.Context(ctx)
	defer taskCancel()

	// 锁住注册表让 refresh 卡在 renewLocal 内，再关闭 lost；释放后 refresh 应发现已失锁。
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	result := make(chan bool, 1)
	go func() {
		ok, _ := lock.acquire(ctx, false)
		result <- ok
	}()
	waitForInstanceMutexHeld(t, &lock.mu)
	if !lock.markLost() {
		t.Fatal("首次 markLost 应返回 true")
	}
	if lock.markLost() {
		t.Fatal("lost 已关闭后再次 markLost 应返回 false")
	}
	shard.mu.Unlock()
	select {
	case ok := <-result:
		if ok {
			t.Fatal("renew 成功但 lost 已关闭时不应报告刷新成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("刷新取锁未返回")
	}
	select {
	case <-taskCtx.Done():
		if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
			t.Fatalf("任务 ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
		}
	case <-time.After(time.Second):
		t.Fatal("lost 已关闭后任务 ctx 应被取消")
	}
	if output := logs.String(); strings.Contains(output, "重复取锁") {
		t.Fatalf("lost 已关闭时不应再记录重复取锁失锁日志，实际：%s", output)
	}
}

// waitForInstanceMutexHeld 等待后台 goroutine 持有指定互斥锁：TryLock 失败说明锁已被占用。
func waitForInstanceMutexHeld(t *testing.T, mu *sync.Mutex) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !mu.TryLock() {
			return
		}
		mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	t.Fatal("等待后台 goroutine 持有实例互斥锁超时")
}

// TestLocalLockRefreshRejectsWhenRenewOnlyButNotHolding 验证 renewOnly 调用在周期已失锁时
// 终止重试而不是转入新周期。
func TestLocalLockRefreshRejectsWhenRenewOnlyButNotHolding(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	lock.markLost()
	if ok, wait := lock.acquire(ctx, true); ok || wait != nil {
		t.Fatalf("失锁后的 renewOnly 取锁应返回 (false, nil 等待通道)，got ok=%v wait=%v", ok, wait)
	}
}

// TestLocalLockAcquireDeadlineAlreadyExhausted 验证 deadline 在首次尝试前就已耗尽时直接返回 false。
func TestLocalLockAcquireDeadlineAlreadyExhausted(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	if ok := lock.acquireUntil(ctx, time.Now().Add(-time.Second)); ok {
		t.Fatal("deadline 已耗尽时取锁应返回 false")
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockRelease 验证幂等释放、已取消 ctx 保留 token 可重试、外部删除与 token 不匹配分支。
func TestLocalLockRelease(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)

	if !lock.Release(ctx) {
		t.Fatal("未持锁时释放应幂等返回 true")
	}
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if lock.Release(canceled) {
		t.Fatal("已取消的 ctx 释放应返回 false")
	}
	requireLogContains(t, logs, "level=ERROR", "zckg=zclock", "Error on releasing lock", key, "context canceled")
	if ttl, err := lock.PTTL(ctx); err != nil || ttl <= 0 {
		t.Fatalf("释放未确认时应保留租约，got ttl=%v err=%v", ttl, err)
	}
	if !lock.Release(ctx) {
		t.Fatal("换新的 ctx 重试释放应成功")
	}
	requireLocalStoreMissing(t, key)

	// 外部删除 key 后释放应成功且不报错。
	if !lock.Acquire(ctx, 0) {
		t.Fatal("重新取锁失败")
	}
	deleteLocalLeaseForTest(key)
	if !lock.Release(ctx) {
		t.Fatal("租约已被外部删除时释放应返回 true")
	}

	// deleteLocal 只能删除同 token 的租约。
	setLocalLeaseForTest(key, "other", time.Now().Add(time.Minute))
	lock.deleteLocal("our-token")
	if token := requireLocalLeaseToken(t, key); token != "other" {
		t.Fatalf("deleteLocal 不应误删他人租约，实际 token=%q", token)
	}
	deleteLocalLeaseForTest(key)
}

// TestLocalLockReleaseNotBlockedByWatchdogLog 验证看门狗阻塞在失锁日志写入时，Release 仍能立即
// 停止看门狗并释放租约：看门狗先关闭 watchdogDone 再写日志，Release 等待退出只覆盖停止续期的
// 进程内路径，不会因 slog handler 阻塞而无界等待。
func TestLocalLockReleaseNotBlockedByWatchdogLog(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	logs := &lockedWriter{}
	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	previous := slog.Default()
	slog.SetDefault(slog.New(&blockingErrorLogHandler{
		Handler: slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
		entered: entered,
		release: release,
	}))
	// 用例收尾先放行阻塞的日志并等它写完，避免残留日志串入后续用例或写到恢复后的 logger。
	logBlocking := false
	t.Cleanup(func() {
		releaseOnce()
		if logBlocking {
			waitForLogContains(t, logs, 2*time.Second, watchdogLossLogNotOwner, key)
		}
		slog.SetDefault(previous)
	})

	lock := NewLocalLock(key, MinTTL)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	logBlocking = true
	deleteLocalLeaseForTest(key)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("看门狗未在租约丢失后写入失锁日志")
	}
	result := make(chan bool, 1)
	go func() { result <- lock.Release(ctx) }()
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("看门狗阻塞在失锁日志时 Release 应成功")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("看门狗阻塞在失锁日志时 Release 不应被阻塞")
	}
	requireLocalStoreMissing(t, key)
	releaseOnce()
	waitForLogContains(t, logs, 2*time.Second, watchdogLossLogNotOwner, key)
}

// TestLocalLockContext 验证任务 ctx 随失锁取消、正常释放不取消、未持锁原样返回与失锁后派生立即取消。
func TestLocalLockContext(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)

	unheld := NewLocalLock(key, time.Second)
	got, cancel := unheld.Context(ctx)
	if got != ctx {
		t.Fatal("未持锁时 Context 应原样返回 parent")
	}
	requireLogContains(t, logs, "level=WARN", "zckg=zclock", "未持锁就调用 Context", key)
	cancel()

	lock := NewLocalLock(key, time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	taskCtx, taskCancel := lock.Context(ctx)
	defer taskCancel()
	if taskCtx.Err() != nil {
		t.Fatalf("持锁时任务 ctx 不应取消，实际 %v", taskCtx.Err())
	}
	lock.markLost()
	select {
	case <-taskCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("失锁后任务 ctx 应取消")
	}
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("任务 ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	alreadyLost, alreadyCancel := lock.Context(ctx)
	defer alreadyCancel()
	select {
	case <-alreadyLost.Done():
	default:
		t.Fatal("失锁后派生的任务 ctx 应立即取消")
	}
	if cause := context.Cause(alreadyLost); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("失锁后派生 ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	if !lock.Release(ctx) {
		t.Fatal("失锁后释放失败")
	}

	// 正常释放不取消任务 ctx。
	lock2 := NewLocalLock(key, time.Second)
	if !lock2.Acquire(ctx, 0) {
		t.Fatal("lock2 取锁失败")
	}
	normalCtx, normalCancel := lock2.Context(ctx)
	defer normalCancel()
	if !lock2.Release(ctx) {
		t.Fatal("lock2 释放失败")
	}
	time.Sleep(20 * time.Millisecond)
	if normalCtx.Err() != nil {
		t.Fatalf("正常释放不应取消任务 ctx，实际 %v", normalCtx.Err())
	}
}

// TestLocalLockContextCancelsWhenWatchdogExitsAfterLoss 验证 lost 与 done 同时关闭时，
// 无论监听 goroutine 先看到哪条通道，任务 ctx 都必须在失锁后取消。
func TestLocalLockContextCancelsWhenWatchdogExitsAfterLoss(t *testing.T) {
	for i := range 200 {
		lock := NewLocalLock(t.Name(), time.Second)
		lost, done := make(chan struct{}), make(chan struct{})
		lock.status, lock.lost, lock.watchdogDone = true, lost, done

		ctx, cancel := lock.Context(context.Background())
		close(lost)
		close(done)
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, ErrLockLost) {
				t.Fatalf("第 %d 轮：取消原因应为 ErrLockLost，实际 %v", i, cause)
			}
		case <-time.After(time.Second):
			t.Fatalf("第 %d 轮：失锁后任务 ctx 未被取消", i)
		}
		cancel()
	}
}

// TestLocalLockWatchdogMaxHold 验证持锁超过 maxHold 后看门狗判定失锁并取消任务 ctx，
// 且失锁不主动删除租约，租约按 TTL 自然过期。
func TestLocalLockWatchdogMaxHold(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, MinTTL)
	lock.maxHold = 250 * time.Millisecond
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	taskCtx, cancel := lock.Context(ctx)
	defer cancel()
	select {
	case <-taskCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("超过 maxHold 后任务 ctx 应取消")
	}
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("最大持锁时间到期的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	waitForLogContains(t, logs, 2*time.Second, "level=ERROR", "zckg=zclock",
		"Watchdog: 持锁已超过最长时限，停止续期，锁将在 TTL 后自然过期", key, "maxHold=250ms")
	// 失锁后不主动删锁：租约仍在，直到最后一次续期的 TTL 过期后被清理定时器移除。
	if !localLeaseExistsForTest(key) {
		t.Fatal("失锁后不应主动删除租约")
	}
	deadline := time.Now().Add(time.Second)
	for localLeaseExistsForTest(key) {
		if time.Now().After(deadline) {
			t.Fatal("失锁后租约应在 TTL 到期后自动清理")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ttl, err := lock.PTTL(ctx); err != nil || ttl != 0 {
		t.Fatalf("租约清理后 PTTL 应返回 (0, nil)，got ttl=%v err=%v", ttl, err)
	}
}

// TestLocalLockWatchdogDetectsExternalLoss 验证看门狗续期时发现租约被外部删除会判定失锁，
// 取消任务 ctx 且不主动重建租约。
func TestLocalLockWatchdogDetectsExternalLoss(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, MinTTL)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	taskCtx, cancel := lock.Context(ctx)
	defer cancel()
	deleteLocalLeaseForTest(key)
	select {
	case <-taskCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("租约被外部删除后看门狗应判定失锁并取消任务 ctx")
	}
	if cause := context.Cause(taskCtx); !errors.Is(cause, ErrLockLost) {
		t.Fatalf("任务 ctx 的 Cause 应为 ErrLockLost，实际 %v", cause)
	}
	waitForLogContains(t, logs, 2*time.Second, "level=ERROR", "zckg=zclock",
		"Watchdog: 锁已不属于本实例，正在中止任务", key)
	requireLocalStoreMissing(t, key)
}

// TestLocalLockWatchdogBranches 直接驱动 watchdog 覆盖四类分支并断言其可观察行为：
// ctx 取消时不续期且不判定失锁、maxHold 到期与续期返回 0 时调用 markLost 一次、
// markLost 返回 false 或 ctx 已取消时不记录失锁日志。
func TestLocalLockWatchdogBranches(t *testing.T) {
	logs := captureRedisLockBusinessLogs(t)
	key := localTestKey(t)
	lock := NewLocalLock(key, MinTTL)
	waitDone := func(stage string, done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("%s：看门狗未在预期时间内退出", stage)
		}
	}

	// markLost 返回 false：maxHold 到期分支仍调用一次 markLost，但不记录失锁日志。
	lock.maxHold = 50 * time.Millisecond
	marked := 0
	done := make(chan struct{})
	lock.watchdog(context.Background(), "token", time.Now().Add(-100*time.Millisecond), done, func() bool {
		marked++
		return false
	})
	waitDone("maxHold 到期", done)
	if marked != 1 {
		t.Fatalf("maxHold 到期应调用一次 markLost，实际 %d 次", marked)
	}

	// ctx 在闹钟唤醒前已取消：应立即退出，不调用 markLost。
	cancelCtx, cancel := context.WithCancel(context.Background())
	marked = 0
	done = make(chan struct{})
	go lock.watchdog(cancelCtx, "token", time.Now(), done, func() bool {
		marked++
		return true
	})
	cancel()
	waitDone("ctx 在唤醒前取消", done)
	if marked != 0 {
		t.Fatalf("ctx 在唤醒前取消不应判定失锁，实际 markLost %d 次", marked)
	}

	// 定时器唤醒后发现 ctx 已取消（Err 已取消但 Done 未就绪）：不得续期、不得标记失锁。
	setLocalLeaseForTest(key, "token", time.Now().Add(10*time.Second))
	entry := localEntryForTest(t, key)
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	expiryBefore := entry.expiresAt
	shard.mu.Unlock()
	marked = 0
	done = make(chan struct{})
	lock.watchdog(canceledWithoutDoneContext{Context: context.Background()}, "token", time.Now().Add(-time.Second), done, func() bool {
		marked++
		return true
	})
	waitDone("唤醒时 ctx 已取消", done)
	if marked != 0 {
		t.Fatalf("唤醒时 ctx 已取消不应判定失锁，实际 markLost %d 次", marked)
	}
	shard.mu.Lock()
	expiryAfter := entry.expiresAt
	shard.mu.Unlock()
	if !expiryAfter.Equal(expiryBefore) {
		t.Fatalf("唤醒时 ctx 已取消不应续期，到期时间 %v → %v", expiryBefore, expiryAfter)
	}

	// 租约不存在导致续期返回 0，且 markLost 返回 false：应调用一次 markLost 且不记日志。
	deleteLocalLeaseForTest(key)
	lock.maxHold = maxHoldTimeout
	marked = 0
	done = make(chan struct{})
	lock.watchdog(context.Background(), "token", time.Now().Add(-2*time.Second), done, func() bool {
		marked++
		return false
	})
	waitDone("租约缺失", done)
	if marked != 1 {
		t.Fatalf("续期返回 0 应调用一次 markLost，实际 %d 次", marked)
	}

	if output := logs.String(); strings.Contains(output, lock.key) {
		t.Fatalf("markLost 返回 false 或 ctx 取消时不应记录该锁的日志，实际：%s", output)
	}
}

// TestLocalLockPTTL 验证未持锁、已取消 ctx 与过期租约清理时的 PTTL 行为。
func TestLocalLockPTTL(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)

	if ttl, err := lock.PTTL(ctx); err != nil || ttl != 0 {
		t.Fatalf("未持锁时 PTTL 应返回 (0, nil)，got ttl=%v err=%v", ttl, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if ttl, err := lock.PTTL(canceled); !errors.Is(err, context.Canceled) || ttl != 0 {
		t.Fatalf("已取消的 ctx 应返回 context.Canceled，got ttl=%v err=%v", ttl, err)
	}
	setLocalLeaseForTest(key, "old", time.Now().Add(-time.Millisecond))
	if ttl, err := lock.PTTL(ctx); err != nil || ttl != 0 {
		t.Fatalf("过期租约 PTTL 应返回 (0, nil)，got ttl=%v err=%v", ttl, err)
	}
	requireLocalStoreMissing(t, key)
}

// TestLocalLockTryCreateReplacesExpiredLease 验证过期租约可被新周期接管，且 renewLocal 对
// 缺失、token 不匹配与过期租约都返回 0。
func TestLocalLockTryCreateReplacesExpiredLease(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	setLocalLeaseForTest(key, "expired", time.Now().Add(-time.Millisecond))
	if !lock.Acquire(ctx, 0) {
		t.Fatal("过期租约应能被新周期接管")
	}
	releaseLocalOnCleanup(t, lock)
	if token := requireLocalLeaseToken(t, key); token == "expired" {
		t.Fatal("接管后应写入新的 token")
	}

	if n := lock.renewLocal("wrong-token"); n != 0 {
		t.Fatalf("token 不匹配时续期应返回 0，实际 %d", n)
	}
	entry := localEntryForTest(t, key)
	shard := localLeaseStore.shard(key)
	shard.mu.Lock()
	token := entry.token
	entry.expiresAt = time.Now().Add(-time.Millisecond)
	shard.mu.Unlock()
	if n := lock.renewLocal(token); n != 0 {
		t.Fatalf("租约已过期时续期应返回 0，实际 %d", n)
	}
	requireLocalStoreMissing(t, key)
	if n := lock.renewLocal("any"); n != 0 {
		t.Fatalf("租约缺失时续期应返回 0，实际 %d", n)
	}
}

// TestLocalLockExpiredEntryCleanup 验证释放未确认（看门狗已停）的租约在 TTL 到期后由清理定时器
// 自动移除注册表条目，不会残留。
func TestLocalLockExpiredEntryCleanup(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, MinTTL)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if lock.Release(canceled) {
		t.Fatal("已取消的 ctx 释放应返回 false")
	}
	if !localLeaseExistsForTest(key) {
		t.Fatal("释放未确认时应保留租约")
	}
	deadline := time.Now().Add(2 * time.Second)
	for localLeaseExistsForTest(key) {
		if time.Now().After(deadline) {
			t.Fatal("租约到期后清理定时器应移除注册表条目")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ttl, err := lock.PTTL(ctx); err != nil || ttl != 0 {
		t.Fatalf("清理后 PTTL 应返回 (0, nil)，got ttl=%v err=%v", ttl, err)
	}
}

// TestLocalLockWaitingWakesOnRelease 验证阻塞等待的竞争者由释放通知立即唤醒：
// 用合成时钟确认释放后等待者无需推进时间或等待轮询间隔即可接管。
func TestLocalLockWaitingWakesOnRelease(t *testing.T) {
	initClockTestLogger()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		key := localTestKey(t)
		holder := NewLocalLock(key, 30*time.Second)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		defer func() {
			if !holder.Release(ctx) {
				t.Errorf("holder 收尾释放失败")
			}
		}()
		contender := NewLocalLock(key, 30*time.Second)
		defer func() {
			if !contender.Release(ctx) {
				t.Errorf("contender 收尾释放失败")
			}
		}()
		result := make(chan bool, 1)
		go func() {
			ok, err := contender.AcquireWithError(ctx, 5*time.Second)
			if err != nil {
				result <- false
				return
			}
			result <- ok
		}()
		synctest.Wait()
		releasedAt := time.Now()
		if !holder.Release(ctx) {
			t.Fatal("holder 释放失败")
		}
		select {
		case ok := <-result:
			if !ok {
				t.Fatal("释放后竞争者应取得锁")
			}
			if elapsed := time.Since(releasedAt); elapsed != 0 {
				t.Fatalf("释放后应通过通知立即唤醒等待者，实际耗时 %v", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("竞争者等待通知超时")
		}
		if !contender.Release(ctx) {
			t.Fatal("contender 释放失败")
		}
	})
}

// TestLocalLockWaitingWakesOnExpiry 验证持有者停止续期后，租约到期由清理定时器移除条目并关闭通知，
// 阻塞等待的竞争者能立即接管。
func TestLocalLockWaitingWakesOnExpiry(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	holder := NewLocalLock(key, MinTTL)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 取锁失败")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if holder.Release(canceled) {
		t.Fatal("已取消的 ctx 释放应返回 false")
	}
	contender := NewLocalLock(key, time.Second)
	result := make(chan bool, 1)
	go func() { result <- contender.Acquire(ctx, 2*time.Second) }()
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("租约过期后竞争者应取得锁")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待租约过期的竞争者超时")
	}
	if !contender.Release(ctx) {
		t.Fatal("contender 释放失败")
	}
}

// TestLocalLockExpireEntryBranches 直接驱动清理回调，覆盖条目已被替换、尚未到期与已到期三个分支。
func TestLocalLockExpireEntryBranches(t *testing.T) {
	ctx := t.Context()
	key := localTestKey(t)
	lock := NewLocalLock(key, time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	releaseLocalOnCleanup(t, lock)
	shard := localLeaseStore.shard(key)
	entry := localEntryForTest(t, key)

	stale := &localLeaseEntry{token: "stale", expiresAt: time.Now().Add(-time.Second), notify: make(chan struct{})}
	stale.cleanup = time.AfterFunc(time.Hour, func() {})
	localLeaseStore.expireEntry(shard, key, stale)
	stale.cleanup.Stop()
	if token := requireLocalLeaseToken(t, key); token != entry.token {
		t.Fatalf("非当前条目的清理回调不应影响当前租约，实际 token=%q", token)
	}

	localLeaseStore.expireEntry(shard, key, entry)
	if !localLeaseExistsForTest(key) {
		t.Fatal("未到期条目不应被清理")
	}

	shard.mu.Lock()
	entry.expiresAt = time.Now().Add(-time.Millisecond)
	shard.mu.Unlock()
	localLeaseStore.expireEntry(shard, key, entry)
	requireLocalStoreMissing(t, key)
	select {
	case <-entry.notify:
	default:
		t.Fatal("清理条目应关闭通知通道")
	}
}

// TestLocalLockShardedStoreIndependent 验证按 key 分片：锁住一个分片不会阻塞其他分片 key 的取锁与释放。
func TestLocalLockShardedStoreIndependent(t *testing.T) {
	ctx := t.Context()
	base := localTestKey(t)
	keyA := base + ":a"
	keyB := ""
	for i := range 10000 {
		candidate := base + ":b:" + strconv.Itoa(i)
		if localLeaseStore.shard(candidate) != localLeaseStore.shard(keyA) {
			keyB = candidate
			break
		}
	}
	if keyB == "" {
		t.Fatal("未能找到落在不同分片的测试 key")
	}
	t.Cleanup(func() {
		deleteLocalLeaseForTest(keyA)
		deleteLocalLeaseForTest(keyB)
	})

	shardA := localLeaseStore.shard(keyA)
	shardA.mu.Lock()
	result := make(chan bool, 1)
	go func() {
		lockB := NewLocalLock(keyB, 30*time.Second)
		if !lockB.Acquire(ctx, 0) {
			result <- false
			return
		}
		result <- lockB.Release(ctx)
	}()
	var ok bool
	select {
	case ok = <-result:
	case <-time.After(500 * time.Millisecond):
		shardA.mu.Unlock()
		t.Fatal("锁定一个分片不应阻塞其他分片 key 的操作")
	}
	shardA.mu.Unlock()
	if !ok {
		t.Fatal("其他分片 key 的取锁/释放应成功")
	}
}

// TestLocalLockNewValidation 验证构造期校验契约与默认值。
func TestLocalLockNewValidation(t *testing.T) {
	tests := []struct {
		name string
		key  string
		ttl  time.Duration
		want string
	}{
		{"empty key", "", time.Second, "zclock.NewLocalLock: key must not be empty"},
		{"zero ttl", "k", 0, "is less than MinTTL"},
		{"negative ttl", "k", -time.Second, "is less than MinTTL"},
		{"ttl MinTTL-1ns", "k", MinTTL - time.Nanosecond, "is less than MinTTL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("NewLocalLock(%s) 应当 panic", tt.name)
				}
				message, ok := r.(string)
				if !ok || !strings.Contains(message, tt.want) {
					t.Fatalf("NewLocalLock(%s) 的 panic 原因应包含 %q，实际 %v", tt.name, tt.want, r)
				}
			}()
			NewLocalLock(tt.key, tt.ttl)
		})
	}
	lock := NewLocalLock("k", MinTTL)
	if lock.ttl != MinTTL || lock.maxHold != maxHoldTimeout {
		t.Fatalf("默认字段不符：ttl=%v maxHold=%v", lock.ttl, lock.maxHold)
	}
}

// TestLocalLockConcurrentAcquire 验证并发非阻塞竞争恰好只有一个实例取锁成功。
func TestLocalLockConcurrentAcquire(t *testing.T) {
	const workers = 10
	ctx := t.Context()
	key := localTestKey(t)
	start := make(chan struct{})
	results := make(chan *LocalLock, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			lock := NewLocalLock(key, 30*time.Second)
			<-start
			if lock.Acquire(ctx, 0) {
				results <- lock
			}
		})
	}
	close(start)
	wg.Wait()
	close(results)
	var winners []*LocalLock
	for lock := range results {
		winners = append(winners, lock)
	}
	if len(winners) != 1 {
		t.Fatalf("并发竞争应恰好一个成功者，实际 %d", len(winners))
	}
	if !winners[0].Release(ctx) {
		t.Fatal("成功者释放失败")
	}
	requireLocalStoreMissing(t, key)
}
