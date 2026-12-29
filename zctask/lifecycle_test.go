package zctask

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLifecycleTransitions(t *testing.T) {
	l := newLifecycle()
	if !l.allowRegister() {
		t.Fatal("初始状态应允许注册")
	}
	if err := l.withRegistration(func() error { return nil }); err != nil {
		t.Fatalf("new 状态应允许注册动作: %v", err)
	}
	if err := l.beginRun(); err != nil {
		t.Fatalf("首次 beginRun 应成功: %v", err)
	}
	if l.allowRegister() || l.state.Load() != stateRunning {
		t.Fatal("running 状态应禁止注册")
	}
	if err := l.beginRun(); err == nil {
		t.Fatal("第二次 beginRun 应返回 error（不可重启）")
	}
	if err := l.withRegistration(func() error { return nil }); err == nil {
		t.Fatal("running 后注册应返回 error")
	}
	l.finish()
	if l.state.Load() != stateStopped {
		t.Fatal("finish 应置 stopped")
	}
}

func TestLifecycleConfirmGate(t *testing.T) {
	l := newLifecycle()
	first := l.tryBeginConfirm()
	if first == nil {
		t.Fatal("未置「已停机」时应允许发起确认")
	}
	second := l.tryBeginConfirm()
	if second == nil {
		t.Fatal("窗口 W 内仍应允许发起确认")
	}
	first.cancel()
	second.cancel()
	l.finishConfirm()
	l.finishConfirm()
	l.waitConfirm() // 已发起的确认全部退出

	l.markStoppedForConfirm()
	if l.allowConfirm() || l.tryBeginConfirm() != nil {
		t.Fatal("「已停机」后必须禁止发起新确认")
	}
	l.waitConfirm()
}

// TestLifecycleConfirmRegistrationIsAtomic 锁死确认准入与预算 ctx 登记的原子性：
// 已准入但尚未开始执行的确认，也必须出现在 C 窗口的取消集合中，不能因 goroutine 调度延迟漏取消。
func TestLifecycleConfirmRegistrationIsAtomic(t *testing.T) {
	l := newLifecycle()
	ticket := l.tryBeginConfirm()
	if ticket == nil {
		t.Fatal("应允许发起确认")
	}
	defer l.finishConfirm()
	defer ticket.cancel()

	l.markStoppedForConfirm()
	l.cancelPendingConfirms()
	select {
	case <-ticket.ctx.Done():
		if ticket.ctx.Err() != context.Canceled {
			t.Fatalf("C 到点应取消已登记确认的预算 ctx，实际 %v", ticket.ctx.Err())
		}
	default:
		t.Fatal("已准入确认的预算 ctx 未随 C 到点取消，可能在 Run 返回后继续访问 Redis")
	}
	if len(l.confirm.tickets) != 1 {
		t.Fatalf("确认退出前应保持登记，实际 %d 条", len(l.confirm.tickets))
	}
	l.untrackConfirm(ticket)
	if len(l.confirm.tickets) != 0 {
		t.Fatal("确认退出后应注销登记")
	}
}

func TestLifecycleConcurrentRegisterAndRun(t *testing.T) {
	l := newLifecycle()
	const rounds = 32
	var beginOK atomic.Int32
	var registerOK atomic.Int32
	var registerRejected atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < rounds; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := l.beginRun(); err == nil {
				beginOK.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			if err := l.withRegistration(func() error { return nil }); err == nil {
				registerOK.Add(1)
			} else {
				registerRejected.Add(1)
			}
		}()
	}
	wg.Wait()
	if beginOK.Load() != 1 {
		t.Fatalf("并发 beginRun 应恰好成功一次，实际 %d", beginOK.Load())
	}
	// 注册只允许在 new 状态；成功后状态不再回到 new。
	if l.state.Load() != stateRunning {
		t.Fatalf("最终状态应为 running，实际 %d", l.state.Load())
	}
	// 注册与 Run 抢同一把 regMu：每次尝试要么抢在 beginRun 之前成功、要么被拒绝，
	// 二者之和必须覆盖全部 32 轮，且最终状态不回退到 new。
	if n := registerOK.Load() + registerRejected.Load(); n != rounds {
		t.Fatalf("注册尝试结果数应为 %d，实际 %d", rounds, n)
	}
	if l.allowRegister() {
		t.Fatal("running 状态不应允许注册")
	}
}
