package integration

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccorn"
)

// 本文件证明调度器承诺的并发契约：Register / Unregister 可与触发、与彼此、
// 与 StartScheduling / StopScheduling / Stop 并发调用；触发路径不碰调度器的互斥锁，
// 因此增删不会被在跑任务卡住，Stop 等在跑任务时也不会挡住它们。

// TestRegistryAndLifecycleAreConcurrencySafe 一边持续注册、一边持续移除、
// 一边走完"开始触发 → 停调度 → 停"的完整生命周期：不得 panic、不得有数据竞争（-race）、
// 不得有任何 Error，停止之后不再触发且调度不可恢复
func TestRegistryAndLifecycleAreConcurrencySafe(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	s, err := zccorn.NewLocal(newPrefix(t), zccorn.WithStopTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	var runs atomic.Int32
	body := func(context.Context) error { runs.Add(1); return nil }

	// 增删线程交出来的句柄生命周期只有几毫秒，可能一条都撑不到整秒 tick：
	// 另挂一条不参与增删的任务，保证"调度确实在跑"这个前提成立
	if _, err := s.Register(zccorn.Job{Name: "itConcKeeper", Expression: "* * * * * *", Run: body}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	idCh := make(chan zccorn.JobID, 256)
	var registered, unregistered atomic.Int32
	var wg sync.WaitGroup

	// 注册线程：持续挂任务；停止之后 Register 一律返回 error
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(idCh)
		for i := range 80 {
			id, err := s.Register(zccorn.Job{
				Name:       fmt.Sprintf("itConc%d", i),
				Expression: "* * * * * *",
				Run:        body,
			})
			if err == nil {
				registered.Add(1)
				idCh <- id
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// 移除线程：摘掉注册线程交出来的每一个句柄
	wg.Add(1)
	go func() {
		defer wg.Done()
		for id := range idCh {
			if s.Unregister(id) {
				unregistered.Add(1)
			}
		}
	}()

	// 生命周期线程：开始触发 → 停调度 → 停
	var startErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(150 * time.Millisecond)
		startErr = s.StartScheduling()
		time.Sleep(1200 * time.Millisecond)
		s.StopScheduling()
		time.Sleep(200 * time.Millisecond)
		s.Stop()
	}()

	wg.Wait()

	if startErr != nil {
		t.Fatalf("StartScheduling: %v", startErr)
	}
	if registered.Load() == 0 {
		t.Fatal("注册线程一次都没成功：用例前提不成立")
	}
	if got, want := unregistered.Load(), registered.Load(); got != want {
		t.Errorf("成功注册 %d 条、摘掉 %d 条：每个句柄都应能被 Unregister 摘掉", want, got)
	}
	if runs.Load() == 0 {
		t.Fatal("并发增删期间一次都没触发：调度没有真正运行")
	}

	stopped := runs.Load()
	time.Sleep(2500 * time.Millisecond)
	if got := runs.Load(); got != stopped {
		t.Fatalf("Stop 之后不得再触发：停止时 %d 次，现 %d 次", stopped, got)
	}
	if err := s.StartScheduling(); err == nil {
		t.Error("Stop 之后 StartScheduling 必须返回 error：调度不可恢复")
	}
	if _, err := s.Register(zccorn.Job{Name: "itConcAfterStop", Expression: "* * * * * *", Run: body}); err == nil {
		t.Error("Stop 之后 Register 必须返回 error：不得把任务挂进已停的调度器")
	}
	if s.Unregister(zccorn.JobID("no-such-handle")) {
		t.Error("不存在的句柄 Unregister 必须返回 false")
	}
	if errs := errorLogs(logs.snapshot()); len(errs) != 0 {
		t.Errorf("并发增删与停止不该有任何 Error：%+v", errs)
	}
}

// TestUnregisterIsNotBlockedByInFlightTask Unregister 只阻止后续触发：
// 它不得等在跑任务（触发路径不碰调度器的互斥锁），也不得取消在跑任务的 ctx
func TestUnregisterIsNotBlockedByInFlightTask(t *testing.T) {
	s, err := zccorn.NewLocal(newPrefix(t))
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var ctxErr atomic.Value
	id, err := s.Register(zccorn.Job{
		Name:       "itUnregisterInFlight",
		Expression: "* * * * * *",
		Run: func(ctx context.Context) error {
			once.Do(func() { close(started) })
			<-release
			if err := ctx.Err(); err != nil {
				ctxErr.Store(err.Error())
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("15 秒内任务一次都没开始，调度器未真正运行")
	}

	done := make(chan bool, 1)
	go func() { done <- s.Unregister(id) }()
	select {
	case ok := <-done:
		if !ok {
			t.Error("Unregister 应返回 true")
		}
	case <-time.After(time.Second):
		t.Fatal("Unregister 被在跑任务卡住了：它只该阻止后续触发")
	}

	close(release)
	s.Stop()
	if got := ctxErr.Load(); got != nil {
		t.Errorf("Unregister 不得取消在跑任务的 ctx，实际被取消：%v", got)
	}
}
