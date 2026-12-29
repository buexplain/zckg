package zctask

import (
	"strings"
	"testing"
	"time"
)

func TestQueueConfigDefaults(t *testing.T) {
	c := defaultQueueConfig()
	if c.concurrency != 10 || c.pollInterval != time.Second || c.lease != 30*time.Second ||
		c.shutdownTimeout != 10*time.Second || c.maxAttempts != 3 ||
		c.backoffBase != 5*time.Second || c.backoffCap != 5*time.Minute || c.deadMaxLen != 1000 {
		t.Fatalf("默认值偏离 11 节决策 1: %+v", c)
	}
	if err := c.validate(); err != nil {
		t.Fatalf("默认配置应合法: %v", err)
	}
	if MinLease != 300*time.Millisecond {
		t.Fatalf("MinLease 应为 300ms，实际 %v", MinLease)
	}
}

func TestQueueConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		opt  Option
		want string
	}{
		{"并发", WithConcurrency(0), "并发数非法"},
		{"轮询", WithPollInterval(0), "轮询间隔非法"},
		{"租约", WithLease(MinLease - time.Millisecond), "小于 MinLease"},
		{"停机", WithShutdownTimeout(-time.Second), "停机等待预算非法"},
		{"默认次数", WithDefaultMaxAttempts(0), "最大尝试次数非法"},
		{"退避基数", WithRetryBackoff(0, time.Second), "退避区间非法"},
		{"退避上限", WithRetryBackoff(time.Second, time.Millisecond), "退避区间非法"},
		{"死信上限", WithDeadLetterMaxLen(-1), "死信上限非法"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := defaultQueueConfig()
			tc.opt(&c)
			err := c.validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望错误含 %q，实际 %v", tc.want, err)
			}
		})
	}
}

func TestQueueOptionsApply(t *testing.T) {
	c := defaultQueueConfig()
	for _, opt := range []Option{
		WithConcurrency(4), WithPollInterval(20 * time.Millisecond), WithLease(MinLease),
		WithShutdownTimeout(2 * time.Second), WithDefaultMaxAttempts(7),
		WithRetryBackoff(time.Second, 9*time.Second), WithDeadLetterMaxLen(5),
	} {
		opt(&c)
	}
	if c.concurrency != 4 || c.pollInterval != 20*time.Millisecond || c.lease != MinLease ||
		c.shutdownTimeout != 2*time.Second || c.maxAttempts != 7 ||
		c.backoffBase != time.Second || c.backoffCap != 9*time.Second || c.deadMaxLen != 5 {
		t.Fatalf("Option 未生效: %+v", c)
	}
	if err := c.validate(); err != nil {
		t.Fatalf("组合应合法: %v", err)
	}
}

func TestParseEnqueueOptions(t *testing.T) {
	c, err := parseEnqueueOptions(WithDelay(500*time.Millisecond), WithMaxAttempts(5))
	if err != nil {
		t.Fatalf("合法选项: %v", err)
	}
	if c.delay != 500*time.Millisecond || c.maxAttempts != 5 || !c.maxAttemptsSet {
		t.Fatalf("选项解析错误: %+v", c)
	}
	c, err = parseEnqueueOptions()
	if err != nil || c.maxAttemptsSet {
		t.Fatalf("未传 WithMaxAttempts 应可区分: %+v %v", c, err)
	}
	for _, tc := range []struct {
		name string
		opt  EnqueueOption
		want string
	}{
		{"负延迟", WithDelay(-time.Second), "延迟时长非法"},
		{"零次数", WithMaxAttempts(0), "最大尝试次数非法"},
		{"负次数", WithMaxAttempts(-1), "最大尝试次数非法"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseEnqueueOptions(tc.opt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望错误含 %q，实际 %v", tc.want, err)
			}
		})
	}
}

func TestDurationMs(t *testing.T) {
	if got := durationMs(1500 * time.Millisecond); got != 1500 {
		t.Fatalf("durationMs 应换算毫秒，实际 %d", got)
	}
	// 5.2：配置时长换算为 Lua ARGV 的毫秒数值，不传绝对时间戳。
	if got := durationMs(5 * time.Minute); got != 300000 {
		t.Fatalf("durationMs(5m)=%d", got)
	}
	// lease/backoff 按毫秒截断（与 6.3 leaseBudget 的截断口径一致）。
	if got := durationMs(1500 * time.Microsecond); got != 1 {
		t.Fatalf("durationMs 应截断，实际 %d", got)
	}
}

// TestDelayMsRoundsUp 锁死 6.5「不早于 runAt」：正延迟向上取整，0 仍等价立即执行。
func TestDelayMsRoundsUp(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int64
	}{
		{0, 0},
		{1500 * time.Millisecond, 1500},
		{500 * time.Microsecond, 1}, // 亚毫秒延迟不得被截断成立即执行
		{1 * time.Nanosecond, 1},
	}
	for _, tc := range cases {
		if got := delayMs(tc.in); got != tc.want {
			t.Fatalf("delayMs(%v)=%d，期望 %d", tc.in, got, tc.want)
		}
	}
}
