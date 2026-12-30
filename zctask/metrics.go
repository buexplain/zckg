package zctask

import "time"

// Event 是一条对外发出的可观测事件。
// 按事件语义三选一填写：计数事件填 Count，耗时事件填 Count=1 与 Duration，
// 仪表事件填 Gauge；Labels 至少包含 LabelQueue，其余键取值见本文件常量。
// 调用方不得就地修改 Labels，也不得把 task_id、last_error 等高基数字段作为 label 值。
type Event struct {
	Name     string
	Count    int64
	Duration time.Duration
	Gauge    float64
	Labels   map[string]string
}

// Metrics 是可选的外部观测扩展点，由调用方适配 Prometheus / OpenTelemetry 等后端。
// Record 在库内热路径同步调用，因此实现必须非阻塞、不加锁等待外部 I/O、
// 不回调 Queue 方法（避免与停机窗口 C 的收尾时序互相拖累）；未注入时走 noopMetrics。
// 这是一个文档化的扩展点接口（而非测试 seam）：事件名与 label 取值构成稳定契约，只增不改。
type Metrics interface {
	Record(Event)
}

// noopMetrics 是默认零成本实现，无包级可变状态。
type noopMetrics struct{}

func (noopMetrics) Record(Event) {}

// 事件名常量：所有事件均以 "zctask." 前缀命名，后续版本只增不改。
const (
	EventEnqueue         = "zctask.enqueue"          // 投递，Count=1
	EventPromote         = "zctask.promote"          // 延迟晋级，Count=本次晋级条数
	EventReclaim         = "zctask.reclaim"          // 过期租约回收，Count=本次扫描条数
	EventReserve         = "zctask.reserve"          // 取任务，Count=1
	EventRenew           = "zctask.renew"            // 看门狗续期，Count=1
	EventTaskFinished    = "zctask.task_finished"    // 任务执行并确认结束，Count=1，Duration=handler 耗时
	EventDeadReplay      = "zctask.dead_replay"      // 死信重放，Count=1
	EventDeadDelete      = "zctask.dead_delete"      // 死信删除，Count=1
	EventDeadList        = "zctask.dead_list"        // 死信列表查询，Count=1
	EventStorageFailure  = "zctask.storage_failure"  // 单次存储命令失败，Count=1（不受日志收敛影响）
	EventLeaseLost       = "zctask.lease_lost"       // 看门狗判定失租约，Count=1
	EventConfirmSkipped  = "zctask.confirm_skipped"  // 停机后迟到 handler 跳过确认，Count=1
	EventShutdownTimeout = "zctask.shutdown_timeout" // 停机等待超时，Count=1

	// 队列深度仪表事件，仅在注入 Metrics 时按轮询节拍采集（见 queue_metrics.go）。
	EventQueueDepthReady        = "zctask.queue_depth.ready"        // Gauge=ready 待执行条数
	EventQueueDepthDelayed      = "zctask.queue_depth.delayed"      // Gauge=delayed 延迟/重试条数
	EventQueueDepthProcessing   = "zctask.queue_depth.processing"   // Gauge=processing 在途租约条数
	EventQueueDepthDead         = "zctask.queue_depth.dead"         // Gauge=dead 死信条数
	EventQueueDelayedLagMs      = "zctask.queue_delayed_lag_ms"     // Gauge=最早到期任务已逾期毫秒（无到期任务为 0）
	EventQueueExpiredProcessing = "zctask.queue_expired_processing" // Gauge=processing 中租约已过期条数
)

// label 键常量：queue 由库自动附加，其余由各埋点按事件语义填写。
const (
	LabelQueue   = "queue"   // keyPrefix，用于隔离同一进程内多个队列命名空间
	LabelPattern = "pattern" // 任务路由名，取值集合由业务控制
	LabelStage   = "stage"   // 阶段名：StorageFailure 取存储阶段名，TaskFinished 取 failureStage.String()
	LabelOutcome = "outcome" // 事件结果，取值见 Outcome* 常量
)

// label 值常量：稳定且低基数，便于告警规则与看板聚合。
const (
	OutcomeOK         = "ok"
	OutcomeError      = "error"
	OutcomeEmpty      = "empty"
	OutcomeHit        = "hit"
	OutcomeMiss       = "miss"
	OutcomeSuccess    = "success"
	OutcomeRetry      = "retry"
	OutcomeDeadLetter = "dead_letter"
	OutcomeLeaseLost  = "lease_lost"
	OutcomeExpired    = "expired"
)

// WithMetrics 注入外部观测实现；m 为 nil 时维持默认 noopMetrics。
func WithMetrics(m Metrics) Option {
	return func(c *queueConfig) { c.metrics = m }
}

// record 统一附加 queue label 并转发事件；kv 必须成对传入键与值。
// 未注入 Metrics 时直接返回，不构造 Labels map，热路径零堆分配。
func (q *Queue) record(name string, count int64, duration time.Duration, gauge float64, kv ...string) {
	if q.metrics == nil {
		return
	}
	labels := make(map[string]string, len(kv)/2+1)
	for i := 0; i+1 < len(kv); i += 2 {
		labels[kv[i]] = kv[i+1]
	}
	labels[LabelQueue] = q.keyPrefix
	q.metrics.Record(Event{
		Name:     name,
		Count:    count,
		Duration: duration,
		Gauge:    gauge,
		Labels:   labels,
	})
}
