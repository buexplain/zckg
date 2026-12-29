package zccorn

import (
	"strings"
	"testing"
	"time"
)

// TestPeriodBucket 周期桶的性质：
//   - 同一周期内的两次触发（哪怕相差几分钟）必须落到同一个 key；
//   - 跨周期必须不同，否则会把下一个周期的执行误判成重复；
//   - 桶宽由表达式决定：秒级任务 1s、每日任务 1 天；同一秒里的几个表达式互不干扰。
//
// 这里刻意不断言 key 的字面格式，只断言"谁和谁相等/不等"：格式改动（如加分隔
// 符）不应该让用例变红
func TestPeriodBucket(t *testing.T) {
	const lockKey = "testapp:cjLock:periodBucket"

	cases := []struct {
		expression string
		start      time.Time // 某个桶起点
		sameBucket []time.Duration
		nextBucket time.Duration
		wantWidth  time.Duration
	}{
		{
			expression: "* * * * * *",
			start:      time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC),
			sameBucket: []time.Duration{0, 300 * time.Millisecond, 999 * time.Millisecond},
			nextBucket: time.Second,
			wantWidth:  time.Second,
		},
		{
			expression: "*/5 * * * * *",
			start:      time.Date(2026, 11, 4, 12, 0, 5, 0, time.UTC),
			sameBucket: []time.Duration{0, 2 * time.Second, 4999 * time.Millisecond},
			nextBucket: 5 * time.Second,
			wantWidth:  5 * time.Second,
		},
		{
			// 日级任务：同一周期内晚 14 小时也必须算同一个桶
			expression: "0 30 9 * * *",
			start:      dailyTick,
			sameBucket: []time.Duration{0, 800 * time.Millisecond, 3 * time.Minute, 14 * time.Hour},
			nextBucket: 24 * time.Hour,
			wantWidth:  24 * time.Hour,
		},
	}

	for _, tc := range cases {
		j := newPeriodJob(t, lockKey, tc.expression)
		if width := cronPeriod(j.sched, tc.start); width != tc.wantWidth {
			t.Errorf("%q 的桶宽应为 %v，实际 %v", tc.expression, tc.wantWidth, width)
		}
		wantKey, wantTTL := j.markerKey(tc.start)
		if !strings.HasPrefix(wantKey, lockKey) {
			t.Errorf("%q 的标记 key 应与任务锁同前缀 %q，实际 %q", tc.expression, lockKey, wantKey)
		}
		// 租约要覆盖"同一周期的实例晚到"，至少不能短于一个周期
		if wantTTL < tc.wantWidth {
			t.Errorf("%q 的标记租约 %v 短于桶宽 %v", tc.expression, wantTTL, tc.wantWidth)
		}
		for _, offset := range tc.sameBucket {
			got, _ := j.markerKey(tc.start.Add(offset))
			if got != wantKey {
				t.Errorf("%q 在桶内 +%v 处应命中同一个标记，want %q got %q", tc.expression, offset, wantKey, got)
			}
		}
		nextKey, _ := j.markerKey(tc.start.Add(tc.nextBucket))
		if nextKey == wantKey {
			t.Errorf("%q 的下一个周期必须换一把标记，否则下一周期的触发会被误跳过", tc.expression)
		}
	}

	// 同一任务的多条表达式是各自独立的调度：桶号相同也不能共用一个标记
	keyA, _ := newPeriodJob(t, lockKey, "0 30 9 * * *").markerKey(dailyTick)
	keyB, _ := newPeriodJob(t, lockKey, "0 0 10 * * *").markerKey(dailyTick)
	if keyA == keyB {
		t.Fatalf("同一任务的两条表达式不能共用周期标记，否则一条执行完会挡掉另一条: %q", keyA)
	}

	// 永不触发的表达式（如 2 月 31 日）算不出周期，必须退化成有限宽度而不是 0 或负数
	neverFires := newPeriodJob(t, lockKey, "0 0 5 31 2 *")
	if width := cronPeriod(neverFires.sched, dailyTick); width != cronPeriodFallback {
		t.Fatalf("无法计算周期的表达式应退化为 %v，实际 %v", cronPeriodFallback, width)
	}
}

// TestMarkerKeyIgnoresSpelling 周期标记按解析结果归一：写法不同但触发点完全相同的表达式
// 必须算出同一个标记 key，否则多实例各用一种写法注册同一调度时，同一周期会被各执行一次；
// 触发点不同的（哪怕只差一个字段，或 dom/dow 一个取交集一个取并集）必须仍然不同。
//
// 只断言"谁和谁相等/不等"，不钉字面格式
func TestMarkerKeyIgnoresSpelling(t *testing.T) {
	const lockKey = "testapp:cjLock:spelling"
	key := func(expression string) string {
		k, _ := newPeriodJob(t, lockKey, expression).markerKey(dailyTick)
		return k
	}

	// 每组内的写法触发点完全相同
	for _, group := range [][]string{
		{
			"0 30 9 * * *",
			"  0 30 9 * * *  ",
			"0  30  9  *  *  *",
			"00 30 09 * * *",
			"30 9 * * *",     // 5 字段：秒默认 0
			"0 30 9 * * ?",   // ? 与 * 等价
			"0 30 9 */1 * *", // 步长 1 不改变取值
			"0 30 9 * * */1",
			"0 30 9 1-31 * *",   // dom 取满：与 dow 的星标合起来仍是 AND
			"0 30 9 1-31 * 0-6", // 两组都取满：AND 与 OR 等价
			// OR 下任一侧取满即恒真：与"两侧都取满"是同一个调度
			"0 30 9 1-31 * 1",
			"0 30 9 15 * 0-6",
			"0 30 9 1 * 0-6",
			"0 30 9 1-31 * 1-5",
		},
		// AND 下取满的一侧恒真：dom 取满（星标）时结果只由 dow 决定
		{"0 30 9 * * 1", "0 30 9 ? * 1", "0 30 9 */1 * 1"},
		// AND 下 dow 取满（星标）时结果只由 dom 决定
		{"0 30 9 15 * *", "0 30 9 15 * ?", "0 30 9 15 * */1"},
		{"0 0 0 * * *", "@daily", "@midnight"},
		{"0 30 9 * * MON", "0 30 9 * * 1"},
		{"0 30 9 * JAN *", "0 30 9 * 1 *"},
		{"@every 90s", "@every 1m30s"},
	} {
		want := key(group[0])
		for _, expression := range group[1:] {
			if got := key(expression); got != want {
				t.Errorf("%q 与 %q 触发点相同，标记必须相同：%q vs %q", group[0], expression, want, got)
			}
		}
	}

	// 触发点不同，标记必须不同
	for _, pair := range [][2]string{
		{"0 30 9 * * *", "0 30 10 * * *"},
		{"0 0 9 1 * *", "0 0 9 1 * 0-6"}, // dom={1}：前者与 dow 取交集（仅 1 号），后者取并集（每天）
		// 取满的一侧不能让交集与并集混淆：AND 只看受限的那一侧，OR 则每天都触发
		{"0 30 9 * * 1", "0 30 9 1-31 * 1"},
		{"0 30 9 15 * *", "0 30 9 15 * 0-6"},
		{"0 30 9 * * 1-5", "0 30 9 1-31 * 1-5"},
		{"0 30 9 * * *", "TZ=UTC 0 30 9 * * *"},
		{"@every 90s", "@every 2m"},
		{"@every 90s", "0-58/2 * * * * *"},
	} {
		if got := key(pair[0]); got == key(pair[1]) {
			t.Errorf("%q 与 %q 触发点不同，标记必须不同：%q", pair[0], pair[1], got)
		}
	}

	// 同一时区的两种前缀写法是同一个调度
	if a, b := key("TZ=UTC 0 30 9 * * *"), key("CRON_TZ=UTC 0 30 9 * * *"); a != b {
		t.Errorf("TZ= 与 CRON_TZ= 是同一个时区，标记必须相同：%q vs %q", a, b)
	}
}

// TestBucketSurvivesExecutionDelay 桶号取"本次 tick 的计划时刻"，而不是执行时刻的
// 墙钟截断。
//
// 截断对齐的是 Unix epoch：UTC+8 下 24h 桶的终点落在本地 08:00，07:59 的任务距桶终点只有
// 1 分钟，准时的实例和晚 61 秒的实例会被截进相邻两个桶、各执行一次。桶号改用 tick 后，
// 只要延迟没超过一个周期，两台一律同桶
func TestBucketSurvivesExecutionDelay(t *testing.T) {
	const lockKey = "testapp:cjLock:bucketDelay"
	j := newPeriodJob(t, lockKey, "0 59 7 * * *")
	tick := j.sched.Next(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC))
	if tick.IsZero() || tick.Hour() != 7 || tick.Minute() != 59 {
		t.Fatalf("用例前提不成立：tick=%v", tick)
	}
	onTime, ttl := j.markerKey(tick.Add(2 * time.Millisecond))
	if ttl != 2*24*time.Hour {
		t.Fatalf("日级任务的标记租约应为 2 天，实际 %v", ttl)
	}

	// 07:59 的任务晚 30 秒与 61 秒都仍属同一周期
	for _, delay := range []time.Duration{30 * time.Second, 61 * time.Second} {
		got, _ := j.markerKey(tick.Add(delay))
		if got != onTime {
			t.Errorf("07:59 的任务晚 %v 仍须命中同一标记，want %q got %q", delay, onTime, got)
		}
	}

	// 与时区无关的破窗：把延迟推到桶终点之外一点。按执行时刻截断必然换桶（这里顺带自证
	// 用例不是空转），按 tick 取桶号则仍是同一周期
	width := cronPeriod(j.sched, tick)
	crossBucket := tick.Truncate(width).Add(width).Sub(tick) + time.Second
	if crossBucket <= 0 || crossBucket >= width {
		t.Fatalf("用例构造失败：跨桶延迟 %v 应落在 (0, %v)", crossBucket, width)
	}
	crossedAt := tick.Add(crossBucket)
	if crossedAt.Truncate(width).Equal(tick.Truncate(width)) {
		t.Fatalf("用例构造失败：%v 按执行时刻截断应已跨桶", crossedAt)
	}
	if got, _ := j.markerKey(crossedAt); got != onTime {
		t.Errorf("延迟跨过桶终点但仍在同一周期内，应命中同一标记，want %q got %q", onTime, got)
	}

	// 反方向：延迟超过一个周期就不再是同一周期，必须换标记，否则会把下一次执行误跳过
	if next, _ := j.markerKey(tick.Add(width + time.Second)); next == onTime {
		t.Errorf("延迟超过一个周期必须换标记，否则下一次执行会被误跳过")
	}

	// 兜底：永不触发的表达式算不出 tick，退回墙钟截断 —— 同一分钟内的两台仍命中同一标记
	// （既有单飞用例依赖这个 1 分钟窗口，改动兜底会把它变成隔秒失败）
	never := newPeriodJob(t, lockKey, "0 0 5 31 2 *")
	manual := time.Date(2026, 11, 4, 12, 0, 10, 0, time.UTC)
	first, fallbackTTL := never.markerKey(manual)
	second, _ := never.markerKey(manual.Add(20 * time.Second))
	if first != second {
		t.Errorf("算不出 tick 时应退回墙钟截断，同一分钟内的两台必须同标记: %q vs %q", first, second)
	}
	if fallbackTTL != 2*cronPeriodFallback {
		t.Errorf("兜底租约应为 %v，实际 %v", 2*cronPeriodFallback, fallbackTTL)
	}
	if crossed, _ := never.markerKey(manual.Add(time.Minute)); crossed == first {
		t.Errorf("跨分钟必须换标记，否则手工触发的去重会永久生效")
	}
}

// TestBucketIrregularTicks 不等间隔的表达式下，每个 tick 必须有自己的周期标记。
//
// 桶宽取"未来 3 个间隔的最小值"，当前 tick 之前的间隔可以比它小，于是 (now-width, now]
// 里不止一个 tick。取窗口内最早的那个，得到的是上一次执行的 tick：本次与上次
// 同桶，被当成"本周期已由其它实例执行"静默跳过。
//
// tick 一律由 sched.Next 枚举，不手写——手写的时刻未必是合法 tick，会造成假阳性。
// 两条断言：
//  1. 枚举范围内所有 tick 的标记互不相同；
//  2. 同一 tick 晚到（取到下一 tick 间隔的一半与 3 分钟的较小者）仍是同一个标记，
//     证明修复没有把"同周期多实例去重"一起改掉。
//
// 前 5 条是不等间隔、必须各自独立的表达式，后 5 条是等间隔对照：表必须既覆盖
// 不规则表达式、又不误伤规则表达式
func TestBucketIrregularTicks(t *testing.T) {
	const lockKey = "testapp:cjLock:irregularTicks"
	start := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		expression string
		horizon    time.Duration // 枚举范围：至少覆盖两个完整循环
	}{
		{"0 0 8,9,12,15,18 * * *", 3 * 24 * time.Hour}, // 09:00 与 08:00 同桶
		{"0 0 0,1,6,12,18 * * *", 3 * 24 * time.Hour},  // 01:00 与 00:00 同桶
		{"0 0 */5 * * *", 3 * 24 * time.Hour},          // 次日 00:00 与前日 20:00 同桶
		{"0 */7 * * * *", 3 * time.Hour},               // 每小时 :00 与 :56 同桶
		{"*/7 * * * * *", 3 * time.Minute},             // 每分钟 :00 与 :56 同桶
		{"0 0 */7 * * *", 3 * 24 * time.Hour},
		{"0 0 0,10 * * *", 3 * 24 * time.Hour},
		{"*/5 * * * * *", 3 * time.Minute},
		{"0 30 9 * * *", 4 * 24 * time.Hour},
		{"0 0 9 * * 1-5", 15 * 24 * time.Hour},
	}

	for _, tc := range cases {
		j := newPeriodJob(t, lockKey, tc.expression)
		seen := make(map[string]time.Time)
		ticks := 0
		for tick := j.sched.Next(start); !tick.IsZero() && tick.Before(start.Add(tc.horizon)); tick = j.sched.Next(tick) {
			ticks++
			key, _ := j.markerKey(tick)
			if prev, dup := seen[key]; dup {
				t.Errorf("%q 的 tick %v 与 %v 算出同一个标记，后一次会被当成\"本周期已执行\"跳过",
					tc.expression, tick.Format(time.DateTime), prev.Format(time.DateTime))
			}
			seen[key] = tick

			next := j.sched.Next(tick)
			if next.IsZero() {
				continue
			}
			delay := min(next.Sub(tick)/2, 3*time.Minute)
			if late, _ := j.markerKey(tick.Add(delay)); late != key {
				t.Errorf("%q 的 tick %v 晚到 %v 仍属同一周期，应命中同一标记：want %q got %q",
					tc.expression, tick.Format(time.DateTime), delay, key, late)
			}
		}
		// 自证不空转：枚举范围内至少要有两个完整循环的 tick
		if ticks < 4 {
			t.Errorf("%q 在 %v 内只枚举到 %d 个 tick，用例构造失败", tc.expression, tc.horizon, ticks)
		}
	}
}
