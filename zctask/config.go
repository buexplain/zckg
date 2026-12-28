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

func WithConcurrency(n int) Option {
	return func(c *queueConfig) { c.concurrency = n }
}

func WithPollInterval(d time.Duration) Option {
	return func(c *queueConfig) { c.pollInterval = d }
}

func WithLease(d time.Duration) Option {
	return func(c *queueConfig) { c.lease = d }
}

func WithShutdownTimeout(d time.Duration) Option {
	return func(c *queueConfig) { c.shutdownTimeout = d }
}

func WithDefaultMaxAttempts(n int) Option {
	return func(c *queueConfig) { c.maxAttempts = n }
}

func WithRetryBackoff(base, cap time.Duration) Option {
	return func(c *queueConfig) {
		c.backoffBase = base
		c.backoffCap = cap
	}
}

func WithDeadLetterMaxLen(n int) Option {
	return func(c *queueConfig) { c.deadMaxLen = n }
}

// durationMs 按 5.2 时间口径把配置时长换算为 Lua ARGV 的毫秒数值。
func durationMs(d time.Duration) int64 {
	return int64(d / time.Millisecond)
}
