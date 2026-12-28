package zctask

import (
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
	if !l.tryBeginConfirm() {
		t.Fatal("未置「已停机」时应允许发起确认")
	}
	if !l.tryBeginConfirm() {
		t.Fatal("窗口 W 内仍应允许发起确认")
	}
	l.finishConfirm()
	l.finishConfirm()
	l.waitConfirm() // 已发起的确认全部退出

	l.markStoppedForConfirm()
	if l.allowConfirm() || l.tryBeginConfirm() {
		t.Fatal("「已停机」后必须禁止发起新确认")
	}
	l.waitConfirm()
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
