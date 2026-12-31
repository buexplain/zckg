package zctask

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// renewMaxFailures：Redis 命令出错或超时连续 2 次才判失租约，单次抖动不中止任务。
var renewMaxFailures = 2

// renewTimeoutFor 单次续期命令预算 = min(5s, Lease/6)（与 zclock.renewTimeoutFor 同口径）。
func renewTimeoutFor(lease time.Duration) time.Duration {
	d := lease / 6
	if d > 5*time.Second {
		return 5 * time.Second
	}
	return d
}

// leaseBudget 与 zclock.leaseBudget() 同口径：Redis 会把过期时间截断到毫秒，这里同样截断。
func leaseBudget(lease time.Duration) time.Duration {
	d := lease.Truncate(time.Millisecond) - renewTimeoutFor(lease)
	if d < 0 {
		return 0
	}
	return d
}

// watchdog 是单任务看门狗；ended 即「任务已结束」标志，屏蔽与 ack/fail 并发的 renew 返回 0。
type watchdog struct {
	q       *Queue
	id      TaskID
	pattern string
	attempt int
	token   string
	cancel  context.CancelCauseFunc
	start   time.Time // 首次 safeUntil 起点：本次 reserve 的发令时刻
	ended   atomic.Bool
	stopCh  chan struct{}
	once    sync.Once
	// lastReportFailed 记录最近一次 reportRedis("renew", …) 是否为失败：
	// 看门狗退出时据此静默清除 renew 阶段收敛标记，避免标记滞留导致后续任务的首次续期失败被静默。
	lastReportFailed bool
}

// newWatchdog 以 reservedTask 携带日志字段（task_id/pattern/attempt）；
// issuedAt 为 reserve 发令时刻，用作首次 safeUntil 的起点。
func (q *Queue) newWatchdog(t *reservedTask, token string, cancel context.CancelCauseFunc, issuedAt time.Time) *watchdog {
	return &watchdog{
		q:       q,
		id:      t.id,
		pattern: t.pattern,
		attempt: t.attempt,
		token:   token,
		cancel:  cancel,
		start:   issuedAt,
		stopCh:  make(chan struct{}),
	}
}

func (w *watchdog) stop() {
	w.once.Do(func() {
		w.ended.Store(true)
		close(w.stopCh)
	})
}

func (w *watchdog) run() {
	// 退出路径统一收口：看门狗退出后 renew 阶段可能再无流量（任务终止且队列空闲），
	// 最近一次上报为失败时滞留的 active 标记会让后续任务的首次续期失败不再记 ERROR。
	// 静默清除（不记恢复 INFO）：故障并未恢复，见 lease_test.go 的 TestWatchdogExitClearsRenewStage。
	defer func() {
		if w.lastReportFailed {
			w.q.clearRedisStage("renew")
		}
	}()
	lease := w.q.cfg.lease
	interval := lease / 3
	if interval <= 0 {
		interval = time.Millisecond
	}
	budget := leaseBudget(lease)
	safeUntil := w.start.Add(budget) // 本机单调时钟，不与 Redis 时间相减
	failures := 0

	for {
		select {
		case <-w.stopCh:
			return
		case <-w.q.clock.after(interval):
		}
		if w.ended.Load() {
			return
		}
		// 到 safeUntil 说明再续期成功也来不及在过期前停下任务。
		if !w.q.clock.now().Before(safeUntil) {
			w.lost("zctask: 租约安全截止时间已到")
			return
		}

		renewCtx, cancel := context.WithTimeout(context.Background(), renewTimeoutFor(lease))
		issued := w.q.clock.now() // 上次续期发令时刻：safeUntil 以它为起点
		ok, err := w.q.scripts.renew(renewCtx, w.id, w.token, durationMs(lease))
		cancel()
		if w.ended.Load() {
			return // handler 已结束并确认：静默退出，既不取消 ctx 也不记 ERROR
		}
		w.q.reportRedis("renew", err)
		w.lastReportFailed = err != nil
		if err != nil {
			w.q.record(EventRenew, 1, 0, 0, LabelOutcome, OutcomeError)
			failures++
			if failures >= renewMaxFailures {
				w.lost("zctask: 续期连续失败 " + err.Error())
				return
			}
			w.q.logger.Warn("zctask: 单次续期失败", append(w.attrs(), "error", err)...)
			continue
		}
		if !ok {
			w.q.record(EventRenew, 1, 0, 0, LabelOutcome, OutcomeExpired)
			w.lost("zctask: 续期返回 0（token 不匹配或 processing 成员缺失）")
			return
		}
		w.q.record(EventRenew, 1, 0, 0, LabelOutcome, OutcomeOK)
		failures = 0
		safeUntil = issued.Add(budget)
	}
}

// attrs 返回任务相关日志字段（task_id / pattern / attempt）。
func (w *watchdog) attrs() []any {
	return []any{"task_id", string(w.id), "pattern", w.pattern, "attempt", w.attempt}
}

func (w *watchdog) lost(reason string) {
	w.q.record(EventLeaseLost, 1, 0, 0, LabelPattern, w.pattern)
	w.q.logger.Error("zctask: 判定失租约", append(w.attrs(), "reason", reason)...)
	w.cancel(ErrLeaseLost)
}

// leaseSet 持有在途看门狗，停机超时时统一停止并取消 handler ctx。
type leaseSet struct {
	mu sync.Mutex
	m  map[*watchdog]struct{}
	wg sync.WaitGroup
}

func newLeaseSet() *leaseSet {
	return &leaseSet{m: make(map[*watchdog]struct{})}
}

func (s *leaseSet) start(w *watchdog) {
	s.mu.Lock()
	s.m[w] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		w.run()
	}()
}

func (s *leaseSet) remove(w *watchdog) {
	s.mu.Lock()
	delete(s.m, w)
	s.mu.Unlock()
}

func (s *leaseSet) cancelAll(cause error) {
	s.mu.Lock()
	ws := make([]*watchdog, 0, len(s.m))
	for w := range s.m {
		ws = append(ws, w)
	}
	s.mu.Unlock()
	for _, w := range ws {
		w.stop()
		w.cancel(cause)
	}
}

func (s *leaseSet) wait() {
	s.wg.Wait()
}
