package zctask

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
)

// executor 是单任务执行编排与并发槽位（7 节第 2、3 点）。
// 槽位在 handler 返回并置「任务已结束」后即释放，确认 goroutine 不占槽位，
// 由 lifecycle 的确认计数与停机窗口 C 统一收口。
type executor struct {
	q         *Queue
	sem       chan struct{}
	releaseCh chan struct{}
	wg        sync.WaitGroup
	leases    *leaseSet
}

func newExecutor(q *Queue) *executor {
	return &executor{
		q:         q,
		sem:       make(chan struct{}, q.cfg.concurrency),
		releaseCh: make(chan struct{}, 1),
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

// handlersDone 在 scheduler 已退出（不会再 Add）之后调用，避免 WaitGroup 竞态。
func (e *executor) handlersDone() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(ch)
	}()
	return ch
}

// start 已持有槽位；起一个执行 goroutine，返回时释放槽位。
func (e *executor) start(t *reservedTask, token string) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer e.releaseSlot(true)

		// handler ctx 不由 Run/退出 ctx 派生：只有失租约或停机超时才取消。
		taskCtx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		wd := e.q.newWatchdog(t.id, token, cancel)
		e.leases.start(wd)

		err, stage := runTask(taskCtx, e.q, t)
		wd.stop() // 置「任务已结束」+ 停看门狗，屏蔽 renew 返回 0 的竞态

		if !e.q.life.tryBeginConfirm() {
			e.q.logger.Warn("zctask: 停机超时后迟到完成的 handler 跳过确认",
				e.q.taskAttrs(t.id, t.pattern)...)
			return
		}
		go func() {
			defer e.q.life.finishConfirm()
			e.q.finalize(t.id, token, err, stage)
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
