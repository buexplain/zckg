package zctask

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"time"
)

// executor 是单任务执行编排与并发槽位。
// 槽位在 handler 返回并置「任务已结束」后即释放，确认 goroutine 不占槽位，
// 由 lifecycle 的确认计数与停机窗口 C 统一收口。
type executor struct {
	q         *Queue
	sem       chan struct{}
	releaseCh chan struct{}

	// 在途 handler 计数 + 单次关闭的完成通道：不用 WaitGroup + 等待者 goroutine，
	// 否则顽固 handler 永不返回时等待者 goroutine 会随 Run 返回一起泄漏。
	mu     sync.Mutex
	active int
	sealed bool
	closed bool
	done   chan struct{}

	leases *leaseSet
}

func newExecutor(q *Queue) *executor {
	return &executor{
		q:         q,
		sem:       make(chan struct{}, q.cfg.concurrency),
		releaseCh: make(chan struct{}, 1),
		done:      make(chan struct{}),
		leases:    newLeaseSet(),
	}
}

func (e *executor) tryAcquireSlot() bool {
	select {
	case e.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// releaseSlot 归还槽位；只有 handler 真正执行完（notify=true）才唤醒轮询循环，
// 「未取到任务而退还槽位」不通知，避免 ready 为空时自旋。
func (e *executor) releaseSlot(notify bool) {
	<-e.sem
	if !notify {
		return
	}
	select {
	case e.releaseCh <- struct{}{}:
	default:
	}
}

// handlersDone 封口后返回「全部在途 handler 已退出」的通道：调用方（shutdown）在调度 goroutine
// 退出之后调用，此后不会再有新的 handler 启动；可重复调用，始终返回同一通道。
func (e *executor) handlersDone() <-chan struct{} {
	e.mu.Lock()
	e.sealed = true
	e.closeIfIdleLocked()
	ch := e.done
	e.mu.Unlock()
	return ch
}

// handlerFinished 在执行 goroutine 退出时调用。
func (e *executor) handlerFinished() {
	e.mu.Lock()
	e.active--
	if e.sealed {
		e.closeIfIdleLocked()
	}
	e.mu.Unlock()
}

func (e *executor) closeIfIdleLocked() {
	if !e.closed && e.active == 0 {
		e.closed = true
		close(e.done)
	}
}

// start 已持有槽位；起一个执行 goroutine，返回时释放槽位。
// issuedAt 是本次 reserve 的发令时刻，作为看门狗首次 safeUntil 的起点（见 docs/maintainers.md「消费者运行模型与停机时序」）。
func (e *executor) start(t *reservedTask, token string, issuedAt time.Time) {
	e.mu.Lock()
	e.active++
	e.mu.Unlock()
	// handler ctx 不由 Run/退出 ctx 派生：只有失租约或停机超时才取消。
	// 看门狗与 ctx 必须在启动 handler goroutine 之前同步登记到 leaseSet：
	// e.start 在调度 goroutine 内完成，因此 shutdown 在 <-schedDone 之后执行
	// cancelAll/wait 时不会漏掉已启动但尚未获得调度的 handler，也不会与 wg.Add 并发。
	taskCtx, cancel := context.WithCancelCause(context.Background())
	wd := e.q.newWatchdog(t, token, cancel, issuedAt)
	e.leases.start(wd)
	go func() {
		defer e.handlerFinished()
		defer e.releaseSlot(true)
		defer cancel(nil)
		defer e.leases.remove(wd)
		defer wd.stop()

		runStart := e.q.clock.now()
		err, stage := runTask(taskCtx, e.q, t)
		elapsed := e.q.clock.now().Sub(runStart)
		wd.stop() // 置「任务已结束」+ 停看门狗，屏蔽 renew 返回 0 的竞态
		e.leases.remove(wd)

		ticket := e.q.life.tryBeginConfirm()
		if ticket == nil {
			e.q.record(EventConfirmSkipped, 1, 0, 0, LabelPattern, t.pattern)
			e.q.logger.Warn("zctask: 停机超时后迟到完成的 handler 跳过确认",
				append(e.q.taskAttrs(t.id, t.pattern), "attempt", t.attempt)...)
			return
		}
		go func() {
			defer e.q.life.finishConfirm()
			defer e.q.life.untrackConfirm(ticket)
			defer ticket.cancel()
			e.q.finalize(ticket.ctx, t, token, err, stage, elapsed)
		}()
	}()
}

// runTask 在「原型 Decode 分发 + 新实例 Handle」整段做 recover；
// 注册期 Pattern() 与入队期 Encode() 的 panic 属同步 API，不在此捕获。
func runTask(ctx context.Context, q *Queue, t *reservedTask) (err error, stage failureStage) {
	defer func() {
		if r := recover(); r != nil {
			stage = stagePanic
			err = fmt.Errorf("zctask: 任务执行 panic id=%s pattern=%s: %v\n%s",
				t.id, t.pattern, r, debug.Stack())
		}
	}()

	proto, ok := q.handlers.lookup(t.pattern)
	if !ok {
		return fmt.Errorf("%s", t.pattern), stageUnregistered
	}
	inst, derr := proto.Decode(t.payload)
	if derr != nil {
		return derr, stageDecode
	}
	if inst == nil {
		return nil, stageDecode // (nil, nil)：classify 造「Decode 返回空实例」文本
	}
	info := TaskInfo{
		ID:          t.id,
		Pattern:     t.pattern,
		Attempt:     t.attempt,
		MaxAttempts: t.maxAttempts,
		EnqueuedAt:  msTime(t.createdAt),
		RunAt:       msTime(t.runAt),
	}
	if herr := inst.Handle(ctx, info); herr != nil {
		return herr, stageHandle
	}
	return nil, stageNone
}
