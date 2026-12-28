package zctask

import (
	"errors"
	"sync"
	"sync/atomic"
)

// 生命周期状态位，由 lifecycle 单一持有：new → running → stopped。
const (
	stateNew int32 = iota
	stateRunning
	stateStopped
)

// lifecycle 是 3.5、7 节第 4 点生命周期状态机的唯一 owner，不依赖 Redis。
// queue.go 调 beginRun 置 running、finish 置 stopped；shutdown.go 调 markStoppedForConfirm；
// handler.go / executor.go / finalize.go 只查询准入，不自行写状态。
type lifecycle struct {
	state   atomic.Int32
	regMu   sync.Mutex // 注册期互斥：与 Run 的 new→running 切换竞争
	confirm struct {
		mu      sync.Mutex
		stopped bool // 「已停机」：禁止发起新确认
		wg      sync.WaitGroup
	}
}

func newLifecycle() *lifecycle {
	l := &lifecycle{}
	l.state.Store(stateNew)
	return l
}

// beginRun 与并发 Handle 在同一把 regMu 下竞争；只有 new 能成功切换。
func (l *lifecycle) beginRun() error {
	l.regMu.Lock()
	defer l.regMu.Unlock()
	if !l.state.CompareAndSwap(stateNew, stateRunning) {
		return errors.New("zctask: Run 只能成功调用一次，队列不可重启")
	}
	return nil
}

// withRegistration 在注册期锁内执行注册动作；返回 false 表示已不允许注册。
func (l *lifecycle) withRegistration(register func() error) error {
	l.regMu.Lock()
	defer l.regMu.Unlock()
	if l.state.Load() != stateNew {
		return errors.New("zctask: Run 已启动，不能继续注册任务处理器")
	}
	return register()
}

func (l *lifecycle) allowRegister() bool {
	return l.state.Load() == stateNew
}

func (l *lifecycle) finish() {
	l.state.Store(stateStopped)
}

// tryBeginConfirm 把「准入判定」与确认 goroutine 计数放在同一把锁内，
// 避免 shutdown 置「已停机」后仍有 Add 与 Wait 并发。
func (l *lifecycle) tryBeginConfirm() bool {
	l.confirm.mu.Lock()
	defer l.confirm.mu.Unlock()
	if l.confirm.stopped {
		return false
	}
	l.confirm.wg.Add(1)
	return true
}

func (l *lifecycle) finishConfirm() {
	l.confirm.wg.Done()
}

// allowConfirm 供日志/测试查询，不作为发起确认的准入依据（用 tryBeginConfirm）。
func (l *lifecycle) allowConfirm() bool {
	l.confirm.mu.Lock()
	defer l.confirm.mu.Unlock()
	return !l.confirm.stopped
}

func (l *lifecycle) markStoppedForConfirm() {
	l.confirm.mu.Lock()
	l.confirm.stopped = true
	l.confirm.mu.Unlock()
}

func (l *lifecycle) waitConfirm() {
	l.confirm.wg.Wait()
}
