package zctask

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/redis/go-redis/v9"
)

// Queue 是一个由 keyPrefix 隔离的任务队列命名空间。
type Queue struct {
	client    redis.UniversalClient
	keyPrefix string
	cfg       queueConfig
	keys      queueKeys

	life     *lifecycle
	handlers *handlerRegistry
	scripts  scriptRunner // 包内可注入 seam
	clock    clockFace    // 包内可注入
	logger   *slog.Logger // 包内可注入，默认 slog.Default()
	metrics  Metrics      // 可选观测扩展点，nil 时热路径零成本

	failures struct {
		mu     sync.Mutex
		active map[string]bool
	}
}

// New 构造队列；keyPrefix 由调用方显式传入，用于隔离同一 Redis DB 下的多个队列。
func New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Queue, error) {
	if client == nil {
		return nil, errors.New("zctask: Redis 客户端为空")
	}
	if keyPrefix == "" {
		return nil, errors.New("zctask: keyPrefix 为空")
	}
	cfg := defaultQueueConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	keys := newQueueKeys(keyPrefix)
	q := &Queue{
		client:    client,
		keyPrefix: keyPrefix,
		cfg:       cfg,
		keys:      keys,
		life:      newLifecycle(),
		handlers:  newHandlerRegistry(),
		scripts:   newRedisScripts(client, keys),
		clock:     realClock{},
		logger:    slog.Default().With("zckg", "zctask"),
		metrics:   cfg.metrics,
	}
	q.failures.active = make(map[string]bool)
	return q, nil
}

// Run 阻塞运行消费者：ctx 取消后未开始的动作停止，在途任务等待跑完。
// 只做装配与状态切换，调度/执行/停机分别由 scheduler.go、executor.go、shutdown.go 承担。
func (q *Queue) Run(ctx context.Context) error {
	if ctx == nil {
		return errors.New("zctask: Run 的 ctx 为空")
	}
	// 空消费者属配置错误：先于 beginRun 判定，避免失败调用消耗「只能成功调用一次」的生命周期（见 docs/usage.md「API 参考」）。
	if q.handlers.empty() {
		return errors.New("zctask: 未注册任何任务处理器")
	}
	if err := q.life.beginRun(); err != nil {
		return err
	}
	defer q.life.finish()
	return q.runQueue(ctx)
}

func (q *Queue) runQueue(ctx context.Context) error {
	exec := newExecutor(q)
	schedDone := make(chan struct{})
	go func() {
		defer close(schedDone)
		q.schedule(ctx, exec)
	}()
	<-ctx.Done()
	return q.shutdown(exec, schedDone)
}

// reportRedis 收敛 Redis 故障日志：同一阶段首次 Error、持续故障不刷屏、恢复后一条 Info。
// metrics 计数必须在收敛判断之前逐次发出：持续故障下日志只记一次，但监控需要真实失败次数。
func (q *Queue) reportRedis(stage string, err error) {
	if err != nil {
		// 锁外发事件：Metrics.Record 属于用户回调，不得在 q.failures.mu 内调用。
		q.record(EventStorageFailure, 1, 0, 0, LabelStage, stage)
	}
	q.failures.mu.Lock()
	defer q.failures.mu.Unlock()
	if err != nil {
		if !q.failures.active[stage] {
			q.failures.active[stage] = true
			q.logger.Error("zctask: Redis 命令失败", "stage", stage, "error", err)
		}
		return
	}
	if q.failures.active[stage] {
		delete(q.failures.active, stage)
		q.logger.Info("zctask: Redis 轮询故障恢复", "stage", stage)
	}
}

// clearRedisStage 静默清除阶段的收敛标记，不记恢复 INFO：
// 供「上报失败后该阶段流量随任务终止」的路径（看门狗退出，见 lease.go）使用。
// 故障并未恢复而是不再有调用，清除后下一次故障重新按首次 ERROR 收敛。
func (q *Queue) clearRedisStage(stage string) {
	q.failures.mu.Lock()
	defer q.failures.mu.Unlock()
	delete(q.failures.active, stage)
}

func (q *Queue) taskAttrs(id TaskID, pattern string) []any {
	return []any{"task_id", string(id), "pattern", pattern}
}
