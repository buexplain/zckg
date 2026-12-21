package zclock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 本文件是跨进程业务语义集成测试：
//   - 环境依赖：可用的 Redis（REDIS_LOCK_TEST_ADDR，默认 127.0.0.1:6379），不可达时由
//     redisForTest 统一 Skip；CLIENT PAUSE 子测试要求独占的测试 Redis 实例；
//     启动命令：docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
//   - restart 子测试额外依赖本地 docker 与 redis:7-alpine 镜像，缺失时 Skip。
//   - 其余用例通过测试二进制自身作为 helper 子进程（-test.run）模拟崩溃、忘记释放、滚动发布等场景。

const (
	redisLockHelperModeEnv = "REDIS_LOCK_BUSINESS_HELPER_MODE"
	redisLockHelperKeyEnv  = "REDIS_LOCK_BUSINESS_HELPER_KEY"
	redisLockHelperSideEnv = "REDIS_LOCK_BUSINESS_HELPER_SIDE_KEY"
	redisLockHelperDirEnv  = "REDIS_LOCK_BUSINESS_HELPER_DIR"
	redisLockHelperIDEnv   = "REDIS_LOCK_BUSINESS_HELPER_ID"
	redisLockHelperTTLEnv  = "REDIS_LOCK_BUSINESS_HELPER_TTL"

	// redisLockRestartImageEnv 显式指定 restart 子测试使用的本地镜像；
	// 未设置时按 redis:latest → redis:7-alpine 的顺序探测，均不自动拉取。
	redisLockRestartImageEnv = "REDIS_LOCK_RESTART_IMAGE"

	redisLockRollingActiveScript = `
local active = redis.call("INCR", KEYS[1])
if active > 1 then
    redis.call("INCR", KEYS[2])
end
return active
`
)

type redisLockBusinessHelper struct {
	cmd    *exec.Cmd
	output *bytes.Buffer
}

// TestRedisLockBusinessHelperProcess 是业务测试子进程入口：只有携带
// REDIS_LOCK_BUSINESS_HELPER_MODE 环境变量时才执行 helper 场景并退出，
// 普通 go test 运行时不做事。
func TestRedisLockBusinessHelperProcess(t *testing.T) {
	mode := os.Getenv(redisLockHelperModeEnv)
	if mode == "" {
		return
	}
	os.Exit(runRedisLockBusinessHelper(mode))
}

// TestBusinessSingleFlightAcrossInstances 验证 4 个独立实例并发争抢同一任务时
// 只有 1 个执行业务副作用，败者不执行，胜者释放后 Redis 不残留锁 key。
func TestBusinessSingleFlightAcrossInstances(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)

	const workers = 4
	dir := t.TempDir()
	helpers := make([]*redisLockBusinessHelper, 0, workers)
	for i := range workers {
		id := strconv.Itoa(i)
		helper := startRedisLockBusinessHelper(t, "singleflight", key, sideKey, dir, id, 2*time.Second)
		helpers = append(helpers, helper)
		waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-"+id), 5*time.Second)
	}
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	for i := range workers {
		waitForRedisLockBusinessFile(t, filepath.Join(dir, "attempted-"+strconv.Itoa(i)), 5*time.Second)
	}
	writeRedisLockBusinessFile(t, filepath.Join(dir, "release"), nil)
	for _, helper := range helpers {
		helper.wait(t)
	}

	wins := 0
	for i := range workers {
		data, err := os.ReadFile(filepath.Join(dir, "result-"+strconv.Itoa(i)))
		if err != nil {
			t.Fatalf("read helper result: %v", err)
		}
		if string(data) == "true" {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("跨实例单飞应恰好有 1 个任务执行，实际 %d", wins)
	}
	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestBusinessLongTaskRenewsLock 验证长任务远超 TTL 执行期间看门狗持续续期，
// 竞争者在整个执行窗口内都取不到锁；任务释放后下一次取锁立即可得。
func TestBusinessLongTaskRenewsLock(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)

	dir := t.TempDir()
	helper := startRedisLockBusinessHelper(t, "longrun", key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)

	deadline := time.Now().Add(4 * ttl)
	for time.Now().Before(deadline) {
		contender := NewRedisLock(client, key, ttl)
		ok, err := contender.AcquireWithError(ctx, 0)
		if err != nil {
			t.Fatalf("竞争锁失败: %v", err)
		}
		if ok {
			releaseNow(t, contender)
			t.Fatal("长任务仍在执行，其他实例不应取得锁")
		}
		time.Sleep(40 * time.Millisecond)
	}

	writeRedisLockBusinessFile(t, filepath.Join(dir, "stop"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "stopped-0"), 5*time.Second)
	helper.wait(t)
	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("长任务业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	requireRedisKeyMissing(t, ctx, client, key)

	next := NewRedisLock(client, key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("长任务正常释放后，下一次任务应立即取得锁")
	}
	releaseNow(t, next)
}

// TestBusinessCrashTakeover 验证持锁进程被强制杀死后，锁按 TTL 自然过期，
// 其他实例可接管；旧 token 的删除脚本不能误删新持有者的锁。
func TestBusinessCrashTakeover(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)
	dir := t.TempDir()
	helper := startRedisLockBusinessHelper(t, "crash", key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)

	oldToken, err := client.Get(ctx, key).Result()
	if err != nil {
		t.Fatalf("读取崩溃前锁 token 失败: %v", err)
	}
	if err := helper.cmd.Process.Kill(); err != nil {
		t.Fatalf("杀死持锁进程失败: %v", err)
	}
	if err := helper.cmd.Wait(); err == nil {
		t.Fatal("被强制杀死的 helper 进程不应正常退出")
	}

	contender := NewRedisLock(client, key, ttl)
	ok, err := contender.AcquireWithError(ctx, 3*time.Second)
	if !ok || err != nil {
		t.Fatalf("持锁进程崩溃后其他实例应接管，ok=%v err=%v", ok, err)
	}
	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("崩溃前业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	if n, err := client.Eval(ctx, delLuaScript, []string{key}, oldToken).Int64(); err != nil || n != 0 {
		t.Fatalf("旧 token 不应删除新持有者的锁，n=%d err=%v", n, err)
	}
	requireRedisOwner(t, ctx, client, key, contender.id)
	releaseNow(t, contender)
}

// TestBusinessRedisPauseBeyondTTL 验证 Redis 卡顿超过 TTL 时旧持有者先收到失锁信号，
// 恢复后竞争者接管；旧 token 不能删除新持有者的锁。
// 前置条件：需要独占的测试 Redis 实例——CLIENT PAUSE 会暂停整个 Redis 服务端；
// 默认连接 127.0.0.1:6379（REDIS_LOCK_TEST_ADDR 可覆盖），Redis 不可达时由 redisForTest 跳过。
// 启动命令：docker run -d -p 6379:6379 --name zclock_test_redis redis:7-alpine
func TestBusinessRedisPauseBeyondTTL(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	const pause = 1200 * time.Millisecond

	holder := NewRedisLock(client, key, ttl)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 取锁失败")
	}
	task, cancel := holder.Context(ctx)
	defer cancel()
	oldToken := holder.id

	if err := client.Do(ctx, "CLIENT", "PAUSE", pause.Milliseconds()).Err(); err != nil {
		t.Fatalf("暂停 Redis 失败: %v", err)
	}
	type acquireResult struct {
		ok  bool
		err error
		at  time.Time
	}
	contender := NewRedisLock(client, key, ttl)
	acquired := make(chan acquireResult, 1)
	go func() {
		ok, err := contender.AcquireWithError(ctx, 3*time.Second)
		acquired <- acquireResult{ok: ok, err: err, at: time.Now()}
	}()

	var lostAt time.Time
	select {
	case <-task.Done():
		lostAt = time.Now()
		if cause := context.Cause(task); !errors.Is(cause, ErrLockLost) {
			t.Fatalf("任务取消原因应为 ErrLockLost，实际 %v", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Redis 卡顿超过安全截止时间后任务仍未收到失锁信号")
	}

	var result acquireResult
	select {
	case result = <-acquired:
	case <-time.After(4 * time.Second):
		t.Fatal("Redis 恢复后竞争者仍未返回取锁结果")
	}
	if !result.ok || result.err != nil {
		t.Fatalf("Redis 卡顿超过 TTL 后新实例应接管，ok=%v err=%v", result.ok, result.err)
	}
	if !lostAt.Before(result.at) {
		t.Fatalf("旧持有者应先收到失锁信号，再允许新实例接管，lostAt=%v acquiredAt=%v", lostAt, result.at)
	}
	if !holder.Release(ctx) {
		t.Fatal("旧持有者释放失锁租约应成功")
	}
	if n, err := client.Eval(ctx, delLuaScript, []string{key}, oldToken).Int64(); err != nil || n != 0 {
		t.Fatalf("旧 token 不应删除新持有者的锁，n=%d err=%v", n, err)
	}
	requireRedisOwner(t, ctx, client, key, contender.id)
	releaseNow(t, contender)
}

// TestBusinessGracefulShutdownReleasesLock 验证优雅停机路径：取消任务 ctx 后任务及时停止，
// Release 删除锁，新实例可立即取得锁。
func TestBusinessGracefulShutdownReleasesLock(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 3 * time.Second
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)
	dir := t.TempDir()
	helper := startRedisLockBusinessHelper(t, "graceful", key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)

	writeRedisLockBusinessFile(t, filepath.Join(dir, "stop"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "task-stopped-0"), 5*time.Second)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "released-0"), 5*time.Second)
	helper.wait(t)
	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("优雅停机前业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	requireRedisKeyMissing(t, ctx, client, key)

	next := NewRedisLock(client, key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("优雅停机释放后，新实例应立即取得锁")
	}
	releaseNow(t, next)
}

// TestBusinessPanicReleasesLock 验证任务 panic 时 defer 中的 Release 仍会释放锁，
// 新实例可立即取得锁。
func TestBusinessPanicReleasesLock(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 2 * time.Second
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)

	dir := t.TempDir()
	helper := startRedisLockBusinessHelper(t, "panic", key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "released-0"), 5*time.Second)
	helper.wait(t)

	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("panic 前业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	requireRedisKeyMissing(t, ctx, client, key)
	next := NewRedisLock(client, key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("任务 panic 并释放后，新实例应立即取得锁")
	}
	releaseNow(t, next)
}

// TestBusinessForgottenReleaseExpires 验证忘记 Release 时看门狗持续续期保持独占，
// 进程退出后锁按 TTL 过期并被其他实例接管。
func TestBusinessForgottenReleaseExpires(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)

	dir := t.TempDir()
	helper := startRedisLockBusinessHelper(t, "forget-release", key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)

	time.Sleep(2 * ttl)
	if exists, err := client.Exists(ctx, key).Result(); err != nil || exists != 1 {
		t.Fatalf("忘记 Release 时锁应被看门狗持续续期，exists=%d err=%v", exists, err)
	}
	contender := NewRedisLock(client, key, ttl)
	if ok, err := contender.AcquireWithError(ctx, 0); ok || err != nil {
		t.Fatalf("忘记 Release 时其他实例不应取得锁，ok=%v err=%v", ok, err)
	}

	if err := helper.cmd.Process.Kill(); err != nil {
		t.Fatalf("结束忘记 Release 的测试进程失败: %v", err)
	}
	if err := helper.cmd.Wait(); err == nil {
		t.Fatal("被强制杀死的 helper 进程不应正常退出")
	}
	contender = NewRedisLock(client, key, ttl)
	if ok, err := contender.AcquireWithError(ctx, 3*time.Second); !ok || err != nil {
		t.Fatalf("忘记 Release 的进程退出后，锁应按 TTL 过期并被接管，ok=%v err=%v", ok, err)
	}
	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("忘记 Release 前业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	releaseNow(t, contender)
}

// TestBusinessParentCancelReleasesLock 验证父 ctx 取消时任务停止；用已取消的父 ctx
// 释放不会确认成功，换独立 ctx 才能删除锁并让新实例立即取得锁。
func TestBusinessParentCancelReleasesLock(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 2 * time.Second
	sideKey := key + ":side-effect"
	cleanupRedisKeys(t, client, sideKey)

	dir := t.TempDir()
	helper := startRedisLockBusinessHelper(t, "parent-cancel", key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)

	writeRedisLockBusinessFile(t, filepath.Join(dir, "stop"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "task-stopped-0"), 5*time.Second)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "released-0"), 5*time.Second)
	helper.wait(t)
	if n, err := client.Get(ctx, sideKey).Int64(); err != nil || n != 1 {
		t.Fatalf("父 Context 取消前业务副作用应恰好发生 1 次，实际 %d，err=%v", n, err)
	}
	requireRedisKeyMissing(t, ctx, client, key)
	next := NewRedisLock(client, key, ttl)
	if !next.Acquire(ctx, 0) {
		t.Fatal("父 Context 取消并释放后，新实例应立即取得锁")
	}
	releaseNow(t, next)
}

// TestBusinessLockIsNotReentrant 验证同一实例重复 Acquire 只会刷新当前租约而非重入计数，
// 一次 Release 后其他实例即可取得锁，且新周期使用不同 token。
func TestBusinessLockIsNotReentrant(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 2 * time.Second
	lock := NewRedisLock(client, key, ttl)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("首次取锁失败")
	}
	firstID := lock.id
	if !lock.Acquire(ctx, 0) {
		t.Fatal("重复 Acquire 应刷新当前租约")
	}
	if lock.id != firstID {
		t.Fatalf("重复 Acquire 不应创建新周期，first=%q second=%q", firstID, lock.id)
	}
	if !lock.Release(ctx) {
		t.Fatal("一次 Release 应释放当前租约")
	}
	requireRedisKeyMissing(t, ctx, client, key)

	contender := NewRedisLock(client, key, ttl)
	if !contender.Acquire(ctx, 0) {
		t.Fatal("一次 Release 后其他实例应立即取得锁，锁不应按重入计数保留")
	}
	if contender.id == firstID {
		t.Fatal("新周期必须使用新的 token")
	}
	releaseNow(t, contender)
}

// TestBusinessReleaseFailureRetry 从业务视角验证释放失败后保留 token、Redis 仍归本实例，
// 重试释放成功并删除 key（与 TestReleaseRetriesUnconfirmedDelete 等价，保留业务场景回归）。
func TestBusinessReleaseFailureRetry(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	deletes := 0
	wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
		if script == delLuaScript {
			deletes++
			if deletes == 1 {
				return redis.NewCmdResult(nil, fmt.Errorf("injected delete failure"))
			}
		}
		return client.Eval(ctx, script, keys, args...)
	}}
	lock := NewRedisLock(wrapper, key, 2*time.Second)
	if !lock.Acquire(ctx, 0) {
		t.Fatal("取锁失败")
	}
	token := lock.id
	if lock.Release(ctx) {
		t.Fatal("首次 DEL 失败时不应确认释放")
	}
	if lock.id != token {
		t.Fatalf("首次释放失败后应保留 token，first=%q current=%q", token, lock.id)
	}
	requireRedisOwner(t, ctx, client, key, token)
	if !lock.Release(ctx) {
		t.Fatal("换新 Context 重试后应释放成功")
	}
	if deletes != 2 {
		t.Fatalf("应发送两次 DEL，实际 %d 次", deletes)
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestBusinessAbandonedLeaseTakeover 验证持锁方未确认删除（已取消 ctx 的释放）后看门狗停止续期，
// 锁按 TTL 自然过期，阻塞等待的新实例接管；旧持有者重试释放不会误删新持有者的锁。
func TestBusinessAbandonedLeaseTakeover(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	holder := NewRedisLock(client, key, ttl)
	if !holder.Acquire(ctx, 0) {
		t.Fatal("holder 取锁失败")
	}
	releaseOnCleanup(t, holder)
	oldToken := holder.id

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if holder.Release(canceled) {
		t.Fatal("已取消 ctx 的释放应返回 false")
	}
	if holder.id != oldToken {
		t.Fatalf("释放未确认时应保留 token，first=%q current=%q", oldToken, holder.id)
	}
	requireRedisOwner(t, ctx, client, key, oldToken)

	contender := NewRedisLock(client, key, ttl)
	if ok, err := contender.AcquireWithError(ctx, 3*time.Second); !ok || err != nil {
		t.Fatalf("锁 TTL 过期后新实例应接管，ok=%v err=%v", ok, err)
	}
	releaseOnCleanup(t, contender)
	newToken := contender.id
	if newToken == oldToken {
		t.Fatalf("新周期必须使用新的 token，first=%q current=%q", oldToken, newToken)
	}
	if !holder.Release(ctx) {
		t.Fatal("旧持有者换新 ctx 重试释放应成功清理本地 token")
	}
	requireRedisOwner(t, ctx, client, key, newToken)
	releaseNow(t, contender)
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestBusinessRollingDeploymentCompatibility 模拟新旧版本（不同 TTL）在滚动发布期间并存：
// 两者交替执行任务不重叠，活跃计数归零，最终各完成一次业务且释放锁。
func TestBusinessRollingDeploymentCompatibility(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	sideKey := key + ":rolling"
	activeKey := sideKey + ":active"
	overlapKey := sideKey + ":overlap"
	cleanupRedisKeys(t, client, sideKey, activeKey, overlapKey)

	dir := t.TempDir()
	// 用不同 TTL 模拟滚动发布期间新旧版本并存。
	oldHelper := startRedisLockBusinessHelper(t, "rolling", key, sideKey, dir, "old", 800*time.Millisecond)
	newHelper := startRedisLockBusinessHelper(t, "rolling", key, sideKey, dir, "new", 1500*time.Millisecond)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-old"), 5*time.Second)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-new"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "executed-old"), 5*time.Second)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "executed-new"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "stop"), nil)
	oldHelper.wait(t)
	newHelper.wait(t)

	if overlap := readRedisLockBusinessCounter(t, client, overlapKey); overlap != 0 {
		t.Fatalf("滚动发布期间新旧实例不应重叠执行业务，实际重叠 %d 次", overlap)
	}
	if active := readRedisLockBusinessCounter(t, client, activeKey); active != 0 {
		t.Fatalf("滚动发布实例退出后活跃计数应归零，实际 %d", active)
	}
	if executions := readRedisLockBusinessCounter(t, client, sideKey); executions != 2 {
		t.Fatalf("新旧版本应各完成 1 次业务任务，实际共执行 %d 次", executions)
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestBusinessHighContentionNoStarvation 验证 24 个 worker 各执行多轮任务时
// 无临界区重叠、无饥饿也不重复执行，业务副作用总数精确匹配。
func TestBusinessHighContentionNoStarvation(t *testing.T) {
	ctx := t.Context()
	client, key := redisForTest(t)
	const workers = 24
	const cycles = 4
	sideKey := key + ":executions"
	cleanupRedisKeys(t, client, sideKey)

	acquired := make([]atomic.Int32, workers)
	var inCritical atomic.Int32
	var overlap atomic.Bool
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			lock := NewRedisLock(client, key, 2*time.Second)
			<-start
			for range cycles {
				ok, err := lock.AcquireWithError(ctx, 15*time.Second)
				if !ok || err != nil {
					t.Errorf("worker %d 取锁失败: ok=%v err=%v", i, ok, err)
					return
				}
				acquired[i].Add(1)
				if n := inCritical.Add(1); n != 1 {
					overlap.Store(true)
				}
				if err := client.Incr(ctx, sideKey).Err(); err != nil {
					t.Errorf("worker %d 执行业务副作用失败: %v", i, err)
				}
				time.Sleep(time.Millisecond)
				inCritical.Add(-1)
				if !lock.Release(ctx) {
					t.Errorf("worker %d 释放锁失败", i)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()

	if overlap.Load() {
		t.Fatal("高竞争下临界区出现重叠执行")
	}
	for i := range workers {
		if got := acquired[i].Load(); got != cycles {
			t.Fatalf("worker %d 出现饥饿或重复执行，期望 %d 次，实际 %d 次", i, cycles, got)
		}
	}
	if got := readRedisLockBusinessCounter(t, client, sideKey); got != workers*cycles {
		t.Fatalf("业务副作用总数不正确，期望 %d，实际 %d", workers*cycles, got)
	}
	requireRedisKeyMissing(t, ctx, client, key)
}

// TestBusinessRedisEvictionAndRestart 覆盖 Redis 侧故障后的接管：
//   - eviction：锁 key 被淘汰/删除后旧持有者失锁，新实例接管，旧 token 不能误删新锁；
//   - restart：Redis 容器重启清空数据后旧持有者失锁，新实例接管；
//     需要本地 docker 与 redis:7-alpine 镜像，缺失时 Skip。
func TestBusinessRedisEvictionAndRestart(t *testing.T) {
	t.Run("eviction", func(t *testing.T) {
		ctx := t.Context()
		client, key := redisForTest(t)
		const ttl = 600 * time.Millisecond
		holder := NewRedisLock(client, key, ttl)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		task, cancel := holder.Context(ctx)
		defer cancel()
		oldToken := holder.id
		if err := client.Del(ctx, key).Err(); err != nil {
			t.Fatalf("模拟 Redis Key 淘汰失败: %v", err)
		}
		requireLockLost(t, task)

		contender := NewRedisLock(client, key, ttl)
		if ok, err := contender.AcquireWithError(ctx, 3*time.Second); !ok || err != nil {
			t.Fatalf("Key 淘汰后新实例应接管，ok=%v err=%v", ok, err)
		}
		if !holder.Release(ctx) {
			t.Fatal("旧持有者释放失效租约应成功")
		}
		if n, err := client.Eval(ctx, delLuaScript, []string{key}, oldToken).Int64(); err != nil || n != 0 {
			t.Fatalf("旧 token 不应删除新持有者的锁，n=%d err=%v", n, err)
		}
		requireRedisOwner(t, ctx, client, key, contender.id)
		releaseNow(t, contender)
	})

	t.Run("restart", func(t *testing.T) {
		docker, addr, container := startRedisLockRestartContainer(t)
		client := waitForRedisLockBusinessRedis(t, addr)
		ctx := t.Context()
		key := "redislock:test:restart:" + strconv.FormatInt(time.Now().UnixNano(), 10)
		const ttl = 600 * time.Millisecond
		holder := NewRedisLock(client, key, ttl)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		task, cancel := holder.Context(ctx)
		defer cancel()
		oldToken := holder.id

		if out, err := exec.Command(docker, "restart", container).CombinedOutput(); err != nil {
			t.Fatalf("重启临时 Redis 容器失败: %v\n%s", err, out)
		}
		requireLockLost(t, task)
		waitWatchdogExit(t, holder)
		newAddr := redisLockRestartContainerAddr(t, docker, container)
		newClient := waitForRedisLockBusinessRedis(t, newAddr)
		contender := NewRedisLock(newClient, key, ttl)
		if ok, err := contender.AcquireWithError(ctx, 5*time.Second); !ok || err != nil {
			t.Fatalf("Redis 重启后新实例应接管，ok=%v err=%v", ok, err)
		}
		if n, err := newClient.Eval(ctx, delLuaScript, []string{key}, oldToken).Int64(); err != nil || n != 0 {
			t.Fatalf("旧 token 不应删除新持有者的锁，n=%d err=%v", n, err)
		}
		requireRedisOwner(t, ctx, newClient, key, contender.id)
		releaseNow(t, contender)
	})
}

// redisLockRestartImage 按优先级从本机已有镜像中为 restart 子测试选出镜像：
// 显式配置 REDIS_LOCK_RESTART_IMAGE 时只用它；未配置时优先 redis:latest，再回退 redis:7-alpine。
// 找不到可用镜像时 Skip，任何情况下都不自动拉取镜像（避免测试依赖外网）。
func redisLockRestartImage(t *testing.T, docker string) string {
	t.Helper()
	if image := os.Getenv(redisLockRestartImageEnv); image != "" {
		if out, err := exec.Command(docker, "image", "inspect", image).CombinedOutput(); err != nil {
			t.Skipf("Redis restart 集成测试指定的镜像 %s 在本机不存在（%s），未自动拉取: %v\n%s",
				image, redisLockRestartImageEnv, err, out)
		}
		return image
	}
	for _, image := range []string{"redis:latest", "redis:7-alpine"} {
		if err := exec.Command(docker, "image", "inspect", image).Run(); err == nil {
			return image
		}
	}
	t.Skipf("Redis restart 集成测试需要本机存在 redis:latest 或 redis:7-alpine 镜像（可用 %s 指定其它镜像，未自动拉取）",
		redisLockRestartImageEnv)
	return ""
}

// startRedisLockRestartContainer 启动一个映射随机本地端口的临时 Redis 容器用于重启测试；
// 镜像按 REDIS_LOCK_RESTART_IMAGE > redis:latest > redis:7-alpine 从本机已有镜像中选取，
// 不自动拉取；docker 不可用或无可用镜像时 Skip（环境缺失），启动后错误保持 Fatal。
func startRedisLockRestartContainer(t *testing.T) (string, string, string) {
	t.Helper()
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skipf("Redis restart 集成测试需要 docker: %v", err)
	}
	image := redisLockRestartImage(t, docker)
	container := fmt.Sprintf("redislock-restart-%d", time.Now().UnixNano())
	out, err := exec.Command(docker, "run", "-d", "--rm", "--name", container,
		"-p", "127.0.0.1::6379", image,
		"redis-server", "--save", "", "--appendonly", "no").CombinedOutput()
	if err != nil {
		t.Fatalf("启动临时 Redis 容器失败: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		out, err := exec.Command(docker, "rm", "-f", container).CombinedOutput()
		if err != nil && !strings.Contains(string(out), "No such container") {
			t.Errorf("清理临时 Redis 容器失败: %v\n%s", err, out)
		}
	})
	return docker, redisLockRestartContainerAddr(t, docker, container), container
}

func redisLockRestartContainerAddr(t *testing.T, docker, container string) string {
	t.Helper()
	portOut, err := exec.Command(docker, "port", container, "6379/tcp").Output()
	if err != nil {
		t.Fatalf("读取临时 Redis 端口失败: %v", err)
	}
	mapping := strings.TrimSpace(string(portOut))
	if idx := strings.LastIndex(mapping, ":"); idx >= 0 {
		mapping = mapping[idx+1:]
	}
	if mapping == "" {
		t.Fatalf("临时 Redis 端口为空: %q", portOut)
	}
	return "127.0.0.1:" + mapping
}

func waitForRedisLockBusinessRedis(t *testing.T, addr string) *redis.Client {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close temporary redis client: %v", err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := client.Ping(ctx).Err()
		cancel()
		if err == nil {
			return client
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("临时 Redis %s 未就绪", addr)
	return nil
}

// cleanupRedisKeys 注册用例收尾的 Redis key 清理：删除失败必须可见，不能静默吞掉。
func cleanupRedisKeys(t *testing.T, client *redis.Client, keys ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, key := range keys {
			if err := client.Del(context.Background(), key).Err(); err != nil {
				t.Errorf("clean up key %q: %v", key, err)
			}
		}
	})
}

func readRedisLockBusinessCounter(t *testing.T, client *redis.Client, key string) int64 {
	t.Helper()
	n, err := client.Get(t.Context(), key).Int64()
	if errors.Is(err, redis.Nil) {
		return 0
	}
	if err != nil {
		t.Fatalf("读取计数器 %q 失败: %v", key, err)
	}
	return n
}

// TestBusinessMultiTenantIsolation 验证不同租户使用不同 key 时互不阻塞，
// 各自业务副作用独立生效且释放后不留 key。
func TestBusinessMultiTenantIsolation(t *testing.T) {
	ctx := t.Context()
	client, prefix := redisForTest(t)
	keyA := prefix + ":tenant-a:job"
	keyB := prefix + ":tenant-b:job"
	effectA := keyA + ":effect"
	effectB := keyB + ":effect"
	cleanupRedisKeys(t, client, keyA, keyB, effectA, effectB)

	holderA := NewRedisLock(client, keyA, 2*time.Second)
	contenderA := NewRedisLock(client, keyA, 2*time.Second)
	holderB := NewRedisLock(client, keyB, 2*time.Second)
	if !holderA.Acquire(ctx, 0) {
		t.Fatal("租户 A 取锁失败")
	}
	releaseOnCleanup(t, holderA)
	if ok, err := contenderA.AcquireWithError(ctx, 0); ok || err != nil {
		if ok {
			contenderA.Release(ctx)
		}
		t.Fatalf("同租户另一实例不应取得锁，ok=%v err=%v", ok, err)
	}
	if !holderB.Acquire(ctx, 0) {
		t.Fatal("租户 B 不应被租户 A 的锁阻塞")
	}
	releaseOnCleanup(t, holderB)
	requireRedisOwner(t, ctx, client, keyA, holderA.id)
	requireRedisOwner(t, ctx, client, keyB, holderB.id)
	if err := client.Incr(ctx, effectA).Err(); err != nil {
		t.Fatalf("租户 A 执行业务副作用失败: %v", err)
	}
	if err := client.Incr(ctx, effectB).Err(); err != nil {
		t.Fatalf("租户 B 执行业务副作用失败: %v", err)
	}
	if !holderA.Release(ctx) || !holderB.Release(ctx) {
		t.Fatal("释放租户锁失败")
	}
	if got := readRedisLockBusinessCounter(t, client, effectA); got != 1 {
		t.Fatalf("租户 A 业务副作用应执行 1 次，实际 %d", got)
	}
	if got := readRedisLockBusinessCounter(t, client, effectB); got != 1 {
		t.Fatalf("租户 B 业务副作用应执行 1 次，实际 %d", got)
	}
	requireRedisKeyMissing(t, ctx, client, keyA)
	requireRedisKeyMissing(t, ctx, client, keyB)
}

// TestBusinessExactlyOnceBoundary 验证锁本身不是 exactly-once：
// 持锁进程在副作用后崩溃时，接管者会再次执行副作用；配合幂等键才能避免重复生效。
func TestBusinessExactlyOnceBoundary(t *testing.T) {
	t.Run("lock-alone-allows-duplicate", func(t *testing.T) {
		runRedisLockExactlyOnceTakeover(t, false)
	})
	t.Run("idempotent-effect", func(t *testing.T) {
		runRedisLockExactlyOnceTakeover(t, true)
	})
}

// TestBusinessNestedLockDeadlockIsBounded 验证嵌套交叉加锁（A 持锁等 B、B 持锁等 A）时，
// 等待受 ctx 预算约束有界返回，不会永久挂死，且各自释放后无残留 key。
func TestBusinessNestedLockDeadlockIsBounded(t *testing.T) {
	ctx := t.Context()
	client, prefix := redisForTest(t)
	keyA := prefix + ":a"
	keyB := prefix + ":b"
	cleanupRedisKeys(t, client, keyA, keyB)

	holdingA := make(chan struct{})
	holdingB := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		lockA := NewRedisLock(client, keyA, 2*time.Second)
		if !lockA.Acquire(ctx, 0) {
			close(holdingA)
			t.Error("任务 A 获取锁 A 失败")
			return
		}
		defer func() {
			if !lockA.Release(context.Background()) {
				t.Errorf("任务 A 收尾释放锁 A 失败")
			}
		}()
		close(holdingA)
		<-holdingB

		attemptCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		lockB := NewRedisLock(client, keyB, 2*time.Second)
		ok, err := lockB.AcquireWithError(attemptCtx, time.Second)
		if ok {
			lockB.Release(context.Background())
		}
		if ok || err != nil {
			t.Errorf("任务 A 反向等待锁 B 应超时失败，ok=%v err=%v", ok, err)
		}
		if !errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			t.Errorf("任务 A 应因等待预算耗尽退出，ctxErr=%v", attemptCtx.Err())
		}
	})
	wg.Go(func() {
		lockB := NewRedisLock(client, keyB, 2*time.Second)
		if !lockB.Acquire(ctx, 0) {
			close(holdingB)
			t.Error("任务 B 获取锁 B 失败")
			return
		}
		defer func() {
			if !lockB.Release(context.Background()) {
				t.Errorf("任务 B 收尾释放锁 B 失败")
			}
		}()
		close(holdingB)
		<-holdingA

		attemptCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		lockA := NewRedisLock(client, keyA, 2*time.Second)
		ok, err := lockA.AcquireWithError(attemptCtx, time.Second)
		if ok {
			lockA.Release(context.Background())
		}
		if ok || err != nil {
			t.Errorf("任务 B 反向等待锁 A 应超时失败，ok=%v err=%v", ok, err)
		}
		if !errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			t.Errorf("任务 B 应因等待预算耗尽退出，ctxErr=%v", attemptCtx.Err())
		}
	})
	wg.Wait()
	requireRedisKeyMissing(t, ctx, client, keyA)
	requireRedisKeyMissing(t, ctx, client, keyB)
}

// TestBusinessLockObservability 验证业务可观测性：
// 正常竞争不记错误日志；失锁日志带原因与 key；释放失败日志带错误详情。
func TestBusinessLockObservability(t *testing.T) {
	t.Run("normal-contention", func(t *testing.T) {
		logs := captureRedisLockBusinessLogs(t)
		ctx := t.Context()
		client, key := redisForTest(t)
		holder := NewRedisLock(client, key, 30*time.Second)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		releaseOnCleanup(t, holder)
		contender := NewRedisLock(client, key, 30*time.Second)
		if contender.Acquire(ctx, 0) {
			releaseNow(t, contender)
			t.Fatal("正常竞争时 contender 不应取得锁")
		}
		if strings.Contains(logs.String(), "Error on acquiring lock") {
			t.Fatalf("正常竞争不应记录取锁错误日志: %s", logs.String())
		}
	})

	t.Run("lock-loss", func(t *testing.T) {
		logs := captureRedisLockBusinessLogs(t)
		ctx := t.Context()
		client, key := redisForTest(t)
		holder := NewRedisLock(client, key, 600*time.Millisecond)
		if !holder.Acquire(ctx, 0) {
			t.Fatal("holder 取锁失败")
		}
		releaseOnCleanup(t, holder)
		task, cancel := holder.Context(ctx)
		defer cancel()
		if err := client.Del(ctx, key).Err(); err != nil {
			t.Fatalf("删除锁 Key 失败: %v", err)
		}
		requireLockLost(t, task)
		select {
		case <-holder.watchdogDone:
		case <-time.After(time.Second):
			t.Fatal("失锁后看门狗未退出")
		}
		requireWatchdogLossLogOnly(t, logs, key, watchdogLossLogNotOwner)
	})

	t.Run("release-failure", func(t *testing.T) {
		logs := captureRedisLockBusinessLogs(t)
		ctx := t.Context()
		client, key := redisForTest(t)
		wrapper := &evalRedis{eval: func(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd {
			if script == delLuaScript {
				return redis.NewCmdResult(nil, fmt.Errorf("injected observability failure"))
			}
			return client.Eval(ctx, script, keys, args...)
		}}
		lock := NewRedisLock(wrapper, key, 30*time.Second)
		if !lock.Acquire(ctx, 0) {
			t.Fatal("取锁失败")
		}
		if lock.Release(ctx) {
			t.Fatal("注入 DEL 故障时不应确认释放")
		}
		output := logs.String()
		for _, want := range []string{"Error on releasing lock", "zckg=zclock", key, "injected observability failure"} {
			if !strings.Contains(output, want) {
				t.Fatalf("释放失败日志缺少 %q，实际日志: %s", want, output)
			}
		}
	})
}

func runRedisLockExactlyOnceTakeover(t *testing.T, idempotent bool) {
	t.Helper()
	ctx := t.Context()
	client, key := redisForTest(t)
	const ttl = 600 * time.Millisecond
	sideKey := key + ":effect"
	idemKey := sideKey + ":idempotency"
	cleanupRedisKeys(t, client, sideKey, idemKey)

	dir := t.TempDir()
	mode := "exactly-once"
	if idempotent {
		mode = "exactly-once-idempotent"
	}
	helper := startRedisLockBusinessHelper(t, mode, key, sideKey, dir, "0", ttl)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "armed-0"), 5*time.Second)
	writeRedisLockBusinessFile(t, filepath.Join(dir, "start"), nil)
	waitForRedisLockBusinessFile(t, filepath.Join(dir, "ready-0"), 5*time.Second)
	if err := helper.cmd.Process.Kill(); err != nil {
		t.Fatalf("杀死副作用后未释放的进程失败: %v", err)
	}
	if err := helper.cmd.Wait(); err == nil {
		t.Fatal("被强制杀死的 helper 进程不应正常退出")
	}

	contender := NewRedisLock(client, key, ttl)
	if ok, err := contender.AcquireWithError(ctx, 3*time.Second); !ok || err != nil {
		t.Fatalf("Exactly-once 用例接管失败，ok=%v err=%v", ok, err)
	}
	applied, err := applyRedisLockBusinessEffect(ctx, client, sideKey, idemKey, idempotent)
	if err != nil {
		t.Fatalf("接管后执行业务副作用失败: %v", err)
	}
	if idempotent {
		if applied {
			t.Fatal("幂等业务副作用不应重复生效")
		}
		if got := readRedisLockBusinessCounter(t, client, sideKey); got != 1 {
			t.Fatalf("幂等业务副作用应只生效 1 次，实际 %d", got)
		}
	} else {
		if !applied {
			t.Fatal("仅靠锁时接管任务应再次执行业务副作用")
		}
		if got := readRedisLockBusinessCounter(t, client, sideKey); got != 2 {
			t.Fatalf("仅靠锁应观察到重复副作用，实际 %d", got)
		}
	}
	releaseNow(t, contender)
}

func applyRedisLockBusinessEffect(ctx context.Context, client redis.UniversalClient, sideKey, idemKey string, idempotent bool) (bool, error) {
	if idempotent {
		ok, err := client.SetNX(ctx, idemKey, "done", 0).Result()
		if err != nil || !ok {
			return false, err
		}
	}
	if err := client.Incr(ctx, sideKey).Err(); err != nil {
		return false, err
	}
	return true, nil
}

func startRedisLockBusinessHelper(t *testing.T, mode, key, sideKey, dir, id string, ttl time.Duration) *redisLockBusinessHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRedisLockBusinessHelperProcess$")
	cmd.Env = append(os.Environ(),
		redisLockHelperModeEnv+"="+mode,
		redisLockHelperKeyEnv+"="+key,
		redisLockHelperSideEnv+"="+sideKey,
		redisLockHelperDirEnv+"="+dir,
		redisLockHelperIDEnv+"="+id,
		redisLockHelperTTLEnv+"="+ttl.String(),
	)
	output := &bytes.Buffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动锁测试子进程失败: %v", err)
	}
	helper := &redisLockBusinessHelper{cmd: cmd, output: output}
	t.Cleanup(func() {
		if helper.cmd.ProcessState != nil {
			return
		}
		// 用例失败或提前返回时回收仍在运行的子进程：
		// 进程可能已退出导致 Kill 报错，忽略后仍必须 Wait 回收资源。
		_ = helper.cmd.Process.Kill()
		_ = helper.cmd.Wait()
	})
	return helper
}

func (h *redisLockBusinessHelper) wait(t *testing.T) {
	t.Helper()
	if err := h.cmd.Wait(); err != nil {
		t.Fatalf("锁测试子进程失败: %v\n%s", err, h.output.String())
	}
}

func runRedisLockBusinessHelper(mode string) int {
	addr := redisTestAddr()
	key := os.Getenv(redisLockHelperKeyEnv)
	sideKey := os.Getenv(redisLockHelperSideEnv)
	dir := os.Getenv(redisLockHelperDirEnv)
	id := os.Getenv(redisLockHelperIDEnv)
	if key == "" || dir == "" || id == "" {
		return redisLockHelperError("锁测试子进程参数不完整")
	}
	ttl, err := time.ParseDuration(os.Getenv(redisLockHelperTTLEnv))
	if err != nil {
		return redisLockHelperError("解析 TTL 失败: %v", err)
	}

	client := redis.NewClient(&redis.Options{Addr: addr, ContextTimeoutEnabled: true})
	defer func() {
		if err := client.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close redis client: %v\n", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		return redisLockHelperError("连接 Redis 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "armed-"+id), nil, 0o644); err != nil {
		return redisLockHelperError("写入 armed 文件失败: %v", err)
	}
	if err := waitForRedisLockBusinessPath(ctx, filepath.Join(dir, "start")); err != nil {
		return redisLockHelperError("等待启动信号失败: %v", err)
	}

	switch mode {
	case "singleflight":
		lock := NewRedisLock(client, key, ttl)
		ok, err := lock.AcquireWithError(ctx, 0)
		if err := os.WriteFile(filepath.Join(dir, "attempted-"+id), []byte(strconv.FormatBool(ok)), 0o644); err != nil {
			return redisLockHelperError("写入竞争尝试标记失败: %v", err)
		}
		if err != nil {
			return redisLockHelperError("非阻塞取锁失败: %v", err)
		}
		if ok {
			if err := client.Incr(ctx, sideKey).Err(); err != nil {
				lock.Release(context.Background())
				return redisLockHelperError("执行业务副作用失败: %v", err)
			}
			if err := waitForRedisLockBusinessPath(ctx, filepath.Join(dir, "release")); err != nil {
				lock.Release(context.Background())
				return redisLockHelperError("等待竞争者完成取锁失败: %v", err)
			}
			time.Sleep(250 * time.Millisecond)
			if !lock.Release(ctx) {
				return redisLockHelperError("释放锁失败")
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "result-"+id), []byte(strconv.FormatBool(ok)), 0o644); err != nil {
			return redisLockHelperError("写入竞争结果失败: %v", err)
		}
		return 0

	case "longrun":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("长任务取锁失败: ok=%v err=%v", ok, err)
		}
		if err := client.Incr(ctx, sideKey).Err(); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("执行长任务副作用失败: %v", err)
		}
		task, cancelTask := lock.Context(ctx)
		defer cancelTask()
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		if err := waitForRedisLockBusinessPath(ctx, filepath.Join(dir, "stop")); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("等待停机信号失败: %v", err)
		}
		if err := task.Err(); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("长任务异常失锁: %v", context.Cause(task))
		}
		if !lock.Release(ctx) {
			return redisLockHelperError("长任务释放锁失败")
		}
		if err := os.WriteFile(filepath.Join(dir, "stopped-"+id), nil, 0o644); err != nil {
			return redisLockHelperError("写入 stopped 文件失败: %v", err)
		}
		return 0

	case "crash":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("崩溃用例取锁失败: ok=%v err=%v", ok, err)
		}
		if err := client.Incr(ctx, sideKey).Err(); err != nil {
			return redisLockHelperError("崩溃用例业务副作用失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		time.Sleep(time.Hour)
		return 0

	case "graceful":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("优雅停机用例取锁失败: ok=%v err=%v", ok, err)
		}
		if err := client.Incr(ctx, sideKey).Err(); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("优雅停机用例业务副作用失败: %v", err)
		}
		task, cancelTask := lock.Context(ctx)
		defer cancelTask()
		jobDone := make(chan struct{})
		go func() {
			<-task.Done()
			close(jobDone)
		}()
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		if err := waitForRedisLockBusinessPath(ctx, filepath.Join(dir, "stop")); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("等待停机信号失败: %v", err)
		}
		cancelTask()
		select {
		case <-jobDone:
		case <-time.After(time.Second):
			lock.Release(context.Background())
			return redisLockHelperError("任务未在停机后及时停止")
		}
		if err := os.WriteFile(filepath.Join(dir, "task-stopped-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 task-stopped 文件失败: %v", err)
		}
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), ReleaseTimeout)
		defer releaseCancel()
		if !lock.Release(releaseCtx) {
			return redisLockHelperError("优雅停机释放锁失败")
		}
		if err := os.WriteFile(filepath.Join(dir, "released-"+id), nil, 0o644); err != nil {
			return redisLockHelperError("写入 released 文件失败: %v", err)
		}
		return 0

	case "panic":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("panic 用例取锁失败: ok=%v err=%v", ok, err)
		}
		if err := client.Incr(ctx, sideKey).Err(); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("panic 用例业务副作用失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		released := false
		func() {
			// 吃掉预期的业务 panic，由 defer 中的 Release 负责释放锁。
			defer func() { _ = recover() }()
			defer func() { released = lock.Release(context.Background()) }()
			panic("business panic")
		}()
		if !released {
			return redisLockHelperError("任务 panic 后 defer Release 失败")
		}
		if err := os.WriteFile(filepath.Join(dir, "released-"+id), nil, 0o644); err != nil {
			return redisLockHelperError("写入 released 文件失败: %v", err)
		}
		return 0

	case "forget-release":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("忘记 Release 用例取锁失败: ok=%v err=%v", ok, err)
		}
		if err := client.Incr(ctx, sideKey).Err(); err != nil {
			return redisLockHelperError("忘记 Release 用例业务副作用失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		time.Sleep(time.Hour)
		return 0

	case "parent-cancel":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("父 Context 取消用例取锁失败: ok=%v err=%v", ok, err)
		}
		if err := client.Incr(ctx, sideKey).Err(); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("父 Context 取消用例业务副作用失败: %v", err)
		}
		parent, cancelParent := context.WithCancel(ctx)
		defer cancelParent()
		task, cancelTask := lock.Context(parent)
		defer cancelTask()
		jobDone := make(chan struct{})
		go func() {
			<-task.Done()
			close(jobDone)
		}()
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		if err := waitForRedisLockBusinessPath(ctx, filepath.Join(dir, "stop")); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("等待停机信号失败: %v", err)
		}
		cancelParent()
		select {
		case <-jobDone:
		case <-time.After(time.Second):
			lock.Release(context.Background())
			return redisLockHelperError("父 Context 取消后任务未及时停止")
		}
		if err := os.WriteFile(filepath.Join(dir, "task-stopped-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 task-stopped 文件失败: %v", err)
		}
		if lock.Release(parent) {
			return redisLockHelperError("已取消的父 Context 不应确认释放")
		}
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), ReleaseTimeout)
		defer releaseCancel()
		if !lock.Release(releaseCtx) {
			return redisLockHelperError("父 Context 取消后使用独立 Context 释放失败")
		}
		if err := os.WriteFile(filepath.Join(dir, "released-"+id), nil, 0o644); err != nil {
			return redisLockHelperError("写入 released 文件失败: %v", err)
		}
		return 0

	case "exactly-once", "exactly-once-idempotent":
		lock := NewRedisLock(client, key, ttl)
		if ok, err := lock.AcquireWithError(ctx, 0); !ok || err != nil {
			return redisLockHelperError("Exactly-once helper 取锁失败: ok=%v err=%v", ok, err)
		}
		applied, err := applyRedisLockBusinessEffect(ctx, client, sideKey, sideKey+":idempotency", mode == "exactly-once-idempotent")
		if err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("Exactly-once helper 执行业务副作用失败: %v", err)
		}
		if !applied {
			lock.Release(context.Background())
			return redisLockHelperError("Exactly-once helper 首次副作用未生效")
		}
		if err := os.WriteFile(filepath.Join(dir, "ready-"+id), nil, 0o644); err != nil {
			lock.Release(context.Background())
			return redisLockHelperError("写入 ready 文件失败: %v", err)
		}
		<-ctx.Done()
		lock.Release(context.Background())
		return redisLockHelperError("Exactly-once helper 超时")

	case "rolling":
		lock := NewRedisLock(client, key, ttl)
		activeKey := sideKey + ":active"
		overlapKey := sideKey + ":overlap"
		for {
			if err := ctx.Err(); err != nil {
				return redisLockHelperError("滚动发布 helper 超时: %v", err)
			}
			ok, err := lock.AcquireWithError(ctx, 100*time.Millisecond)
			if err != nil {
				return redisLockHelperError("滚动发布 helper 取锁失败: %v", err)
			}
			if !ok {
				continue
			}
			if _, err := client.Eval(ctx, redisLockRollingActiveScript, []string{activeKey, overlapKey}).Result(); err != nil {
				lock.Release(context.Background())
				return redisLockHelperError("记录滚动发布活跃状态失败: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			if err := client.Decr(ctx, activeKey).Err(); err != nil {
				lock.Release(context.Background())
				return redisLockHelperError("减少滚动发布活跃计数失败: %v", err)
			}
			if err := client.Incr(ctx, sideKey).Err(); err != nil {
				lock.Release(context.Background())
				return redisLockHelperError("执行业务副作用失败: %v", err)
			}
			if !lock.Release(ctx) {
				return redisLockHelperError("滚动发布 helper 释放锁失败")
			}
			if err := os.WriteFile(filepath.Join(dir, "executed-"+id), nil, 0o644); err != nil {
				return redisLockHelperError("写入版本执行标记失败: %v", err)
			}
			if err := waitForRedisLockBusinessPath(ctx, filepath.Join(dir, "stop")); err != nil {
				return redisLockHelperError("等待滚动发布结束失败: %v", err)
			}
			return 0
		}

	default:
		return redisLockHelperError("未知 helper 模式 %q", mode)
	}
}

func redisLockHelperError(format string, args ...any) int {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	return 1
}

func waitForRedisLockBusinessPath(ctx context.Context, path string) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func waitForRedisLockBusinessFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("检查文件 %s 失败: %v", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待文件超时: %s", path)
}

func writeRedisLockBusinessFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入文件 %s 失败: %v", path, err)
	}
}
