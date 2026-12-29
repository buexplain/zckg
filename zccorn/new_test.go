package zccorn

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zclock"
	"github.com/redis/go-redis/v9"
)

// 本文件钉住构造与后端装配：构造参数缺失一律返回 error 且不返回调度器，
// NewLocal 必须装进程内后端，并允许 @every 按间隔反复触发

// TestNewRejectsBadInput 构造参数缺失必须返回 error，不 panic 也不静默兜底：
// 没有 keyPrefix，不同应用会抢同一把锁；没有 Redis，取锁与周期标记都无从谈起
func TestNewRejectsBadInput(t *testing.T) {
	if s, err := New(nil, testKeyPrefix); err == nil || s != nil {
		t.Errorf("Redis 客户端为空：应返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}
	// typed nil 同样必须拒绝：interface == nil 拦不住它，会漏到取锁时才 panic
	var nilClient *redis.Client
	if s, err := New(nilClient, testKeyPrefix); err == nil || s != nil {
		t.Errorf("typed nil *redis.Client：应返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}
	var nilCluster redis.UniversalClient = (*redis.ClusterClient)(nil)
	if s, err := New(nilCluster, testKeyPrefix); err == nil || s != nil {
		t.Errorf("typed nil UniversalClient：应返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}
	if s, err := New(testClient(), ""); err == nil || s != nil {
		t.Errorf("keyPrefix 为空：应返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}
	if s, err := NewLocal(""); err == nil || s != nil {
		t.Errorf("NewLocal keyPrefix 为空：应返回 error 且不返回调度器，实际 (%v, %v)", s, err)
	}
}

// TestNewLocalWiring NewLocal 必须装配进程内后端，而不是 Redis 实现
func TestNewLocalWiring(t *testing.T) {
	s := newTestLocalScheduler(t)
	if _, ok := s.cfg.marker.(*localMarker); !ok {
		t.Fatalf("NewLocal 应装配进程内周期标记，实际 %T", s.cfg.marker)
	}
	if _, ok := s.cfg.newLock(testKeyPrefix+":cjLock:wiring", time.Second).(*zclock.LocalLock); !ok {
		t.Fatal("NewLocal 应装配 zclock 的进程内任务锁")
	}
}

// TestEveryRejectedByMultiInstanceBackend @every 从各实例注册时刻起算，触发点彼此错开，
// 周期标记的桶号无法跨实例对齐，多实例下同一周期会被各执行一次。New 必须在注册期拒绝它
// （而不是静默违背"同周期只执行一次"），等价的 cron 表达式仍可用；NewLocal 单进程则允许
func TestEveryRejectedByMultiInstanceBackend(t *testing.T) {
	multi := newTestScheduler(t)
	t.Cleanup(func() { multi.Stop() })
	if _, err := multi.Register(Job{Name: "everyMulti", Expression: "@every 5s", Run: noop}); err == nil {
		t.Fatal("New 应拒绝 @every：多实例下同一周期会被各执行一次")
	}
	if multi.HasJobs() {
		t.Fatal("被拒绝的 @every 不该留下任何条目")
	}
	if _, err := multi.Register(Job{Name: "everyMulti", Expression: "*/5 * * * * *", Run: noop}); err != nil {
		t.Fatalf("触发点等价的 cron 表达式应可注册: %v", err)
	}

	local := newTestLocalScheduler(t)
	t.Cleanup(func() { local.Stop() })
	if _, err := local.Register(Job{Name: "everyLocal", Expression: "@every 5s", Run: noop}); err != nil {
		t.Fatalf("NewLocal 只有一个实例，应允许 @every: %v", err)
	}
}

// TestLocalEveryRunsPeriodically NewLocal 允许 @every，且它必须按间隔反复触发、
// 不是只跑一次：每次触发都得落在各自的周期桶里，不被上一拍的周期标记挡掉
func TestLocalEveryRunsPeriodically(t *testing.T) {
	s := newTestLocalScheduler(t)
	var runs atomic.Int32
	if _, err := s.Register(Job{Name: "testLocalEveryPeriodic", Expression: "@every 1s", Run: func(context.Context) error {
		runs.Add(1)
		return nil
	}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for runs.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	s.Stop()

	if got := runs.Load(); got < 3 {
		t.Fatalf("@every 1s 在 10 秒内应至少触发 3 次，实际 %d 次", got)
	}
}
