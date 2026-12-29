package zccorn

import (
	"testing"
	"time"
)

// TestDefaultLockTTL 锁 TTL 的口径：clamp(最短触发间隔/6, 30s, 10min)。
// 期望值写字面量而不是引用常量：常量被改动时用例要跟着报警，而不是一起漂移。
// 下限 30s 是看门狗的硬约束，上限决定长周期任务能扛住多久的 Redis 中断。
//
// 步长不整除 60 的几行取的是整点前那个短间隔：只从某一刻往后看几个间隔时，
// 起点离整点远就取不到它，得到的是更大的值
func TestDefaultLockTTL(t *testing.T) {
	s := newTestScheduler(t)
	cases := []struct {
		expression string
		want       time.Duration
	}{
		{"* * * * * *", 30 * time.Second},     // 1s/6，取到下限
		{"0 * * * * *", 30 * time.Second},     // 1min/6=10s，取到下限
		{"0 */10 * * * *", 100 * time.Second}, // 10min/6，落在区间内
		{"0 */30 * * * *", 5 * time.Minute},   // 30min/6，落在区间内
		{"0 0 * * * *", 10 * time.Minute},     // 1h/6，恰好等于上限
		{"0 30 9 * * *", 10 * time.Minute},    // 24h/6=4h，取到上限
		{"0 0 5 31 2 *", 30 * time.Second},    // 算不出周期 → 退化为 1min，取到下限
		{"0 */7 * * * *", 40 * time.Second},   // 最短 4min（:56 → 下一小时 :00）
		{"0 */11 * * * *", 50 * time.Second},  // 最短 5min（:55 → :00）
		{"0 */13 * * * *", 80 * time.Second},  // 最短 8min（:52 → :00）
		{"0 0,5,15,35 * * * *", 50 * time.Second},
	}
	for _, tc := range cases {
		sched, err := cronParser.Parse(tc.expression)
		if err != nil {
			t.Fatalf("解析表达式 %q 失败: %v", tc.expression, err)
		}
		if got := s.cfg.lockTTL(sched); got != tc.want {
			t.Errorf("%q 的锁 TTL 应为 %v，实际 %v", tc.expression, tc.want, got)
		}
	}
}

// TestWithLockTTLOverride 覆盖口径后仍按 clamp(周期/divisor, min, max) 取值：
// 用例钉住覆盖参数没有绕过推导
func TestWithLockTTLOverride(t *testing.T) {
	s := newTestScheduler(t, WithLockTTL(time.Minute, 2*time.Minute, 2))
	cases := []struct {
		expression string
		want       time.Duration
	}{
		{"0 */10 * * * *", 2 * time.Minute}, // 10min/2=5min，取到上限
		{"0 * * * * *", time.Minute},        // 1min/2=30s，取到下限
		{"0 */3 * * * *", 90 * time.Second}, // 3min/2，落在区间内
	}
	for _, tc := range cases {
		sched, err := cronParser.Parse(tc.expression)
		if err != nil {
			t.Fatalf("解析表达式 %q 失败: %v", tc.expression, err)
		}
		if got := s.cfg.lockTTL(sched); got != tc.want {
			t.Errorf("%q 的锁 TTL 应为 %v，实际 %v", tc.expression, tc.want, got)
		}
	}
}

// TestLockPeriodIgnoresStartup 锁 TTL 用的周期不能随"从哪一刻开始算"而变。
// 若只看起点之后的 3 个间隔，`0 */11 * * * *` 在 :22 之前起算得到 11min、之后得到 5min，
// 两个实例的 TTL 分别是 110s 与 50s。"持锁者已死"的判据拿观察者自己的 TTL 去衡量持锁者的
// PTTL：TTL 50s 的健康持锁者持锁约 14.6s 时，就会被 TTL 110s 的观察者判为已死、发出 Error。
//
// 起点覆盖一整小时（每 30s 一个）与一周里的每一天：分钟级表达式按小时循环，
// 按星期限定的按周循环
func TestLockPeriodIgnoresStartup(t *testing.T) {
	s := newTestScheduler(t)
	base := time.Date(2026, 11, 2, 0, 0, 0, 0, time.Local)
	var starts []time.Time
	for i := range 120 {
		starts = append(starts, base.Add(time.Duration(i)*30*time.Second))
	}
	for day := range 7 {
		starts = append(starts, base.Add(time.Duration(day)*24*time.Hour+18*time.Hour+7*time.Minute))
	}
	cases := []struct {
		expression string
		want       time.Duration
	}{
		{"0 */7 * * * *", 4 * time.Minute},
		{"0 */11 * * * *", 5 * time.Minute},
		{"0 */13 * * * *", 8 * time.Minute},
		{"0 0,5,15,35 * * * *", 5 * time.Minute},
		// 对照：等间隔、只在工作日白天触发（起点落在夜里或周末也要看到白天的间隔）、
		// 秒级（最短间隔早已压到下限以下）、永不触发（退化为 1min）
		{"0 */10 * * * *", 10 * time.Minute},
		{"0 */10 9-17 * * 1-5", 10 * time.Minute},
		{"0 0 * * * *", time.Hour},
		{"* * * * * *", time.Second},
		{"0 0 5 31 2 *", time.Minute},
	}
	for _, tc := range cases {
		sched, err := cronParser.Parse(tc.expression)
		if err != nil {
			t.Fatalf("解析表达式 %q 失败: %v", tc.expression, err)
		}
		for _, from := range starts {
			if got := s.cfg.lockPeriod(sched, from); got != tc.want {
				t.Errorf("%q 从 %s 起算的周期应为 %v，实际 %v", tc.expression, from.Format("Mon 15:04:05"), tc.want, got)
				break
			}
		}
	}
}

// TestLockPeriodCoversCluster 验证触发簇（同一天内紧挨着的多次触发）不会因 from 落在簇中间
// 而漏掉簇内更短的间隔：从簇前、簇内与簇后起算，最短间隔与最终 TTL 都必须一致。
// 表达式显式写 TZ=UTC，同时钉住锁 TTL 的固定参考时刻不随主机本地时区漂移。
func TestLockPeriodCoversCluster(t *testing.T) {
	s := newTestScheduler(t)
	const expression = "TZ=UTC 0,1 0 0 1 * *"
	sched, err := cronParser.Parse(expression)
	if err != nil {
		t.Fatalf("解析表达式 %q 失败: %v", expression, err)
	}
	starts := []time.Time{
		time.Date(2000, 12, 31, 16, 0, 0, 0, time.UTC), // 旧版 time.Local 参考时刻在 UTC+8 主机的等价点
		time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC),    // 恰好落在簇内第一个 tick
		time.Date(2001, 1, 1, 0, 0, 0, 500_000_000, time.UTC),
		time.Date(2001, 1, 15, 12, 0, 0, 0, time.UTC),
	}
	for _, from := range starts {
		if got := s.cfg.lockPeriod(sched, from); got != time.Second {
			t.Errorf("%q 从 %s 起算的最短间隔应为 1s（簇内间隔），实际 %v", expression, from.Format(time.RFC3339), got)
		}
	}
	if got := s.cfg.lockTTL(sched); got != 30*time.Second {
		t.Errorf("%q 的锁 TTL 应为 30s（1s/6 取到下限），实际 %v", expression, got)
	}
}
