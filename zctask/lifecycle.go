package zctask

import (
	"context"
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

// confirmTicket 是在飞确认的登记凭据：停机窗口 C 到点时由 cancelPendingConfirms 统一取消其预算 ctx，
// 保证 Run 返回后不再有库自有的后台 Redis 调用（7 节第 4 点核心不变量）。
type confirmTicket struct {
	ctx    context.Context
	cancel context.CancelFunc
}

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
		tickets map[*confirmTicket]struct{} // 在飞确认的预算 ctx
	}
}

func newLifecycle() *lifecycle {
	l := &lifecycle{}
	l.state.Store(stateNew)
	l.confirm.tickets = make(map[*confirmTicket]struct{})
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

// tryBeginConfirm 把「准入判定」、确认 goroutine 计数与预算 ctx 登记放在同一把锁内。
// 这样 shutdown 置「已停机」后既不会新增确认，C 到点时也不会漏掉已准入但尚未开始执行的确认。
// 返回 nil 表示已停机；调用方必须在确认 goroutine 结束时调用 finishConfirm 与 ticket.cancel。
func (l *lifecycle) tryBeginConfirm() *confirmTicket {
	l.confirm.mu.Lock()
	defer l.confirm.mu.Unlock()
	if l.confirm.stopped {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), confirmBudget)
	t := &confirmTicket{ctx: ctx, cancel: cancel}
	l.confirm.wg.Add(1)
	l.confirm.tickets[t] = struct{}{}
	return t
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

func (l *lifecycle) untrackConfirm(t *confirmTicket) {
	if t == nil {
		return
	}
	l.confirm.mu.Lock()
	delete(l.confirm.tickets, t)
	l.confirm.mu.Unlock()
}

// cancelPendingConfirms 取消全部在飞确认的预算 ctx（窗口 C 到点时调用）：
// go-redis 尊重 ctx 取消，确认 goroutine 随即退出，被取消的确认由租约到期回收兜底。
func (l *lifecycle) cancelPendingConfirms() {
	l.confirm.mu.Lock()
	ts := make([]*confirmTicket, 0, len(l.confirm.tickets))
	for t := range l.confirm.tickets {
		ts = append(ts, t)
	}
	l.confirm.mu.Unlock()
	for _, t := range ts {
		t.cancel()
	}
}

func (l *lifecycle) waitConfirm() {
	l.confirm.wg.Wait()
}
