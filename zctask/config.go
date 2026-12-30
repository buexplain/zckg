package zctask

import (
	"fmt"
	"time"
)

type enqueueConfig struct {
	delay          time.Duration
	maxAttempts    int
	maxAttemptsSet bool // 区分「未传 WithMaxAttempts（沿用默认/原值）」与「显式传入（需校验 >=1）」
}

// EnqueueOption 覆盖单个任务的入队参数。
type EnqueueOption func(*enqueueConfig)

// WithDelay 延迟 d 后到期；d == 0 等价立即执行，负数在 Enqueue 时返回 error。
func WithDelay(d time.Duration) EnqueueOption {
	return func(c *enqueueConfig) { c.delay = d }
}

// WithMaxAttempts 覆盖该任务的最大尝试次数（含首次执行）；n < 1 时在 Enqueue / ReplayDead 返回 error。
func WithMaxAttempts(n int) EnqueueOption {
	return func(c *enqueueConfig) {
		c.maxAttempts = n
		c.maxAttemptsSet = true
	}
}

// parseEnqueueOptions 在写 Redis 前集中校验任务级选项。
func parseEnqueueOptions(opts ...EnqueueOption) (enqueueConfig, error) {
	var c enqueueConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&c)
		}
	}
	if c.delay < 0 {
		return enqueueConfig{}, fmt.Errorf("zctask: 延迟时长非法 delay=%v", c.delay)
	}
	if c.maxAttemptsSet && c.maxAttempts < 1 {
		return enqueueConfig{}, fmt.Errorf("zctask: 最大尝试次数非法 maxAttempts=%d", c.maxAttempts)
	}
	return c, nil
}

type queueConfig struct {
	concurrency     int
	pollInterval    time.Duration
	lease           time.Duration
	shutdownTimeout time.Duration
	maxAttempts     int
	backoffBase     time.Duration
	backoffCap      time.Duration
	deadMaxLen      int
	metrics         Metrics // 可选外部观测扩展点，nil 表示不采集
}

func defaultQueueConfig() queueConfig {
	return queueConfig{
		concurrency:     10,
		pollInterval:    time.Second,
		lease:           30 * time.Second,
		shutdownTimeout: 10 * time.Second,
		maxAttempts:     3,
		backoffBase:     5 * time.Second,
		backoffCap:      5 * time.Minute,
		deadMaxLen:      1000,
	}
}

func (c queueConfig) validate() error {
	switch {
	case c.concurrency <= 0:
		return fmt.Errorf("zctask: 并发数非法 concurrency=%d", c.concurrency)
	case c.pollInterval <= 0:
		return fmt.Errorf("zctask: 轮询间隔非法 pollInterval=%v", c.pollInterval)
	case c.lease < MinLease:
		return fmt.Errorf("zctask: 租约时长 %v 小于 MinLease %v", c.lease, MinLease)
	case c.shutdownTimeout <= 0:
		return fmt.Errorf("zctask: 停机等待预算非法 shutdownTimeout=%v", c.shutdownTimeout)
	case c.maxAttempts < 1:
		return fmt.Errorf("zctask: 最大尝试次数非法 maxAttempts=%d", c.maxAttempts)
	case c.backoffBase <= 0 || c.backoffCap < c.backoffBase:
		return fmt.Errorf("zctask: 退避区间非法 base=%v cap=%v", c.backoffBase, c.backoffCap)
	case c.deadMaxLen < 0:
		return fmt.Errorf("zctask: 死信上限非法 deadMaxLen=%d", c.deadMaxLen)
	}
	return nil
}

// Option 覆盖队列级默认参数。
type Option func(*queueConfig)

// WithConcurrency 设置单实例同时执行中的 handler 上限（默认 10）；n <= 0 在 New 时返回 error。
func WithConcurrency(n int) Option {
	return func(c *queueConfig) { c.concurrency = n }
}

// WithPollInterval 设置轮询节拍（默认 1s）：延迟晋级、过期回收与空闲拉取的周期；d <= 0 在 New 时返回 error。
func WithPollInterval(d time.Duration) Option {
	return func(c *queueConfig) { c.pollInterval = d }
}

// WithLease 设置任务租约时长（默认 30s，不得小于 MinLease）；消费者失联后约一个租约周期任务可被回收。
func WithLease(d time.Duration) Option {
	return func(c *queueConfig) { c.lease = d }
}

// WithShutdownTimeout 设置 Run 的 ctx 取消后等待在途 handler 返回的预算（默认 10s）；
// 超时后强制取消 handler ctx 并进入两段有界收尾（W = 1s、C = 5s）；d <= 0 在 New 时返回 error。
func WithShutdownTimeout(d time.Duration) Option {
	return func(c *queueConfig) { c.shutdownTimeout = d }
}

// WithDefaultMaxAttempts 设置任务的默认最大尝试次数（默认 3，含首次执行）；
// 单个任务可由 EnqueueOption 的 WithMaxAttempts 覆盖；n < 1 在 New 时返回 error。
func WithDefaultMaxAttempts(n int) Option {
	return func(c *queueConfig) { c.maxAttempts = n }
}

// WithRetryBackoff 设置失败重试的指数退避区间（默认 base = 5s、cap = 5m，倍增按 min(base × 2^(k-1), cap) 饱和）；
// base <= 0 或 cap < base 在 New 时返回 error。
func WithRetryBackoff(base, cap time.Duration) Option {
	return func(c *queueConfig) {
		c.backoffBase = base
		c.backoffCap = cap
	}
}

// WithDeadLetterMaxLen 设置死信队列最大条数（默认 1000）；超出时淘汰最旧死信并同步删除其任务记录；
// n < 0 在 New 时返回 error，n == 0 表示不限。
func WithDeadLetterMaxLen(n int) Option {
	return func(c *queueConfig) { c.deadMaxLen = n }
}

// durationMs 按 Redis 服务端时间口径把配置时长换算为 Lua ARGV 的毫秒数值（截断，与看门狗 leaseBudget 的毫秒截断口径一致）。
func durationMs(d time.Duration) int64 {
	return int64(d / time.Millisecond)
}

// delayMs 把入队/重放延迟换算为毫秒：正延迟向上取整，保证不早于 runAt；
// 0 仍等价立即执行，负值已在选项校验阶段被拒绝。
func delayMs(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	ms := int64(d / time.Millisecond)
	if d%time.Millisecond != 0 {
		ms++
	}
	return ms
}
