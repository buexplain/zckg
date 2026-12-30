package zctask

import "time"

// 停机两段内部收尾窗口（固定内部常量，用包内 var 便于测试驱动，不新增公开 Option）。
var (
	windowW = time.Second
	windowC = 5 * time.Second
)

// shutdown 实现两阶段优雅停机：阶段 ① 排空（至 ShutdownTimeout）、阶段 ② 强制取消与 W/C 两段收尾。
// 两条路径共用确认收口窗口 C，返回前库自有后台 goroutine 已全部退出。
func (q *Queue) shutdown(e *executor, schedDone <-chan struct{}) error {
	<-schedDone // 轮询 goroutine 已退出：不再 reserve / promote / reclaim / 启动新 handler
	handlersDone := e.handlersDone()

	var result error
	select {
	case <-handlersDone:
		// 正常排空：先置「已停机」，再在 C 内等已发起的确认退出才返回 nil。
	case <-q.clock.after(q.cfg.shutdownTimeout):
		result = ErrShutdownTimeout
		q.record(EventShutdownTimeout, 1, 0, 0)
		q.logger.Error("zctask: 停机等待超时", "timeout", q.cfg.shutdownTimeout)
		e.leases.cancelAll(ErrShutdownTimeout)
		select {
		case <-handlersDone: // 窗口 W 内响应 ctx 的 handler 照常发起确认
		case <-q.clock.after(windowW):
		}
	}

	q.life.markStoppedForConfirm()
	confirmDone := make(chan struct{})
	go func() {
		q.life.waitConfirm()
		close(confirmDone)
	}()
	select {
	case <-confirmDone:
	case <-q.clock.after(windowC):
		// C 到点仍有在飞确认：取消其预算 ctx 并等其退出，
		// 保证 Run 返回后不再有库自有的后台 Redis 调用（被取消的确认由租约到期回收兜底）。
		q.life.cancelPendingConfirms()
		<-confirmDone
	}

	e.leases.wait() // 看门狗 goroutine 全部退出后才返回
	return result
}
