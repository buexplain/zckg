package zccorn

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/buexplain/zckg/zclock"
)

// 本文件钉住任务锁的运行时约定：PTTL 采样口径与释放预算。
// 锁 TTL 怎么推导见 ttl_test.go

// TestSampleLockPTTL 采样 PTTL 的口径：只有读到正值才算"有证据"。
// 错误与非正值都归为"没采到"，让调用方不去更新滞留状态
func TestSampleLockPTTL(t *testing.T) {
	ctx := context.Background()

	t.Run("注入点报错视为没采到", func(t *testing.T) {
		j := newTestJob(t, testJobSpec{
			jobName:    "testSamplePTTLErr",
			expression: "0 30 9 * * *",
			pttl:       func(context.Context) (time.Duration, error) { return time.Second, errors.New("redis timeout") },
		})
		if pttl, sampled := j.sampleLockPTTL(ctx); sampled {
			t.Fatalf("查询失败时不该把返回值当证据: pttl=%v", pttl)
		}
	})

	t.Run("非正值视为没采到", func(t *testing.T) {
		j := newTestJob(t, testJobSpec{
			jobName:    "testSamplePTTLZero",
			expression: "0 30 9 * * *",
			pttl:       func(context.Context) (time.Duration, error) { return -1, nil },
		})
		if _, sampled := j.sampleLockPTTL(ctx); sampled {
			t.Fatal("PTTL=-1 表示锁不存在，不该当成\"已停止续期\"的证据")
		}
	})

	t.Run("返回值原样透出", func(t *testing.T) {
		j := newTestJob(t, testJobSpec{
			jobName:    "testSamplePTTLOk",
			expression: "0 30 9 * * *",
			pttl:       func(context.Context) (time.Duration, error) { return 7 * time.Second, nil },
		})
		pttl, sampled := j.sampleLockPTTL(ctx)
		if !sampled || pttl != 7*time.Second {
			t.Fatalf("want (7s, true), got (%v, %v)", pttl, sampled)
		}
	})

	// 未注入时读的是任务锁的真实 PTTL：这条接线在生产里每周期都跑，注入用例覆盖不到
	t.Run("未注入时读任务锁", func(t *testing.T) {
		client := testRedis(t)
		j := newTestJob(t, testJobSpec{
			jobName:    "testSamplePTTLRedis",
			expression: "0 30 9 * * *",
		})
		cleanKeys(t, client, j.lockKey)
		if err := client.Set(ctx, j.lockKey, "other", 30*time.Second).Err(); err != nil {
			t.Fatalf("预置任务锁失败: %v", err)
		}
		pttl, sampled := j.sampleLockPTTL(ctx)
		if !sampled || pttl <= 0 || pttl > 30*time.Second {
			t.Fatalf("应从任务锁读到 (0, 30s] 内的 PTTL，实际 (%v, sampled=%v)", pttl, sampled)
		}
	})
}

// TestLockReleaseTimeoutCoversWait 释放任务锁的 ctx 预算必须覆盖
// zclock.Release 内部"等看门狗退出 + DEL"两段开销。
// 预算若短于等看门狗退出的上限，最坏情况下的 DEL 永远发不出去，锁只能等 TTL 自然过期
func TestLockReleaseTimeoutCoversWait(t *testing.T) {
	captureLogs(t)
	locker := &unreleasableLocker{}
	s, err := newScheduler(testKeyPrefix, locker.newLock, localMarks, true)
	if err != nil {
		t.Fatalf("构造调度器失败: %v", err)
	}
	t.Cleanup(func() {
		localMarks.mu.Lock()
		localMarks.marks = make(map[string]time.Time)
		localMarks.mu.Unlock()
	})

	j := newTestJob(t, testJobSpec{jobName: "testReleaseBudget", expression: "0 30 9 * * *"})
	j.s = s
	j.run(context.Background(), dailyTick)

	if got := locker.releases.Load(); got != 1 {
		t.Fatalf("跑完应尝试释放锁 1 次，实际 %d 次", got)
	}
	budget := time.Duration(locker.releaseBudget.Load())
	if budget <= 0 {
		t.Fatal("释放任务锁的 ctx 必须带截止时间")
	}
	if budget > lockReleaseTimeout {
		t.Fatalf("释放任务锁的 ctx 预算 %v 超过配置值 %v", budget, lockReleaseTimeout)
	}
	if budget < zclock.ReleaseTimeout-100*time.Millisecond {
		t.Fatalf("释放任务锁的 ctx 预算 %v 小于 zclock 给出的下限 %v，最坏情况的 DEL 会超时",
			budget, zclock.ReleaseTimeout)
	}
}
