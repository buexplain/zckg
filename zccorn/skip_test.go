package zccorn

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// 跳过状态与日志的用例。每个用例各自 newTestScheduler，状态表随调度器走

// TestSkipStateNotedOnce 同一成因的首次 Info 每进程只记一次。
//
// "证明多机部署生效"只需要每个实例一条记录：本机启动后参与过竞争、被别的实例
// 挡住了。之后的跳过无论多少次都不再输出，所以状态里只需要一个布尔位，
// 不需要计数、起点，也不需要按空闲超时切期
func TestSkipStateNotedOnce(t *testing.T) {
	state := &skipState{}
	notes, risings := 0, 0
	for range 20 {
		if state.markNoted() {
			notes++
		}
		// 稳态竞争：锁一直正常续期，没有"濒死"证据
		if state.markStuck(false, true) {
			risings++
		}
	}
	if notes != 1 {
		t.Errorf("同一进程内应只记 1 条首次 Info，实际 %d 条", notes)
	}
	if risings != 0 {
		t.Errorf("PTTL 正常时不该告警，实际 %d 次", risings)
	}
	if !state.isNoted() {
		t.Error("记过首次之后状态应保持为已记录")
	}
}

// TestSkipStateStuckRisingEdge "持锁者已死"只在从健康到濒死的跨越处告警一次：
//   - 锁一直滞留：只有第一次采样报警，后面的 tick 全部静默；
//   - 锁恢复或被别的实例重新持有：状态归零，下一次滞留可以再报；
//   - 采样失败（查不到 PTTL）不更新状态：读不到不等于恢复了
func TestSkipStateStuckRisingEdge(t *testing.T) {
	state := &skipState{}

	if !state.markStuck(true, true) {
		t.Fatal("首次采到 PTTL 低于阈值必须告警，否则持锁者死了也不会有任何通知")
	}
	if state.markStuck(true, true) {
		t.Error("同一把滞留锁的后续采样不能再报，否则秒级任务会按 tick 刷屏")
	}
	if !state.isStuck() {
		t.Error("仍处于滞留状态")
	}

	// 锁被换手或续期回来：状态归零，但不输出
	if state.markStuck(false, true) {
		t.Error("恢复本身不是告警")
	}
	if state.isStuck() {
		t.Error("采到健康 PTTL 后应清掉滞留标志，否则下一次滞留永远报不出来")
	}
	if !state.markStuck(true, true) {
		t.Fatal("恢复之后再次滞留必须能重新告警")
	}

	// 查不到 PTTL：既不算恢复，也不重复告警
	if state.markStuck(false, false) {
		t.Error("采样失败不该产生告警")
	}
	if !state.isStuck() {
		t.Error("采样失败不该把滞留标志清掉：读不到不等于持锁者恢复了")
	}
}

// TestSkipReasonsIsolated 两种跳过成因各用一份状态。
//
// "未抢到锁"与"本周期已由其它实例执行"在同一任务下会交替出现，若共用一份状态，
// 先到的那份会把另一份的首次 Info 吞掉，日志上只能看到其中一种
func TestSkipReasonsIsolated(t *testing.T) {
	const (
		jobName   = "testSkipReasonsIsolated"
		otherName = "testSkipReasonsIsolatedOther"
	)
	all := []skipReason{skipLockBusy, skipPeriodClaimed}
	table := &skipTable{}

	if skipStateKey(jobName, skipLockBusy) == skipStateKey(jobName, skipPeriodClaimed) {
		t.Fatalf("不同成因必须落到不同的状态 key，否则首次会互相吞掉")
	}

	const rounds = 5
	for i := range rounds {
		// 两条成因交替出现：各自都应该是"第一次"之后才静默
		for _, reason := range all {
			if got := table.state(jobName, reason).markNoted(); got != (i == 0) {
				t.Errorf("第 %d 轮成因 %q 的首次判断应为 %v —— 两种成因可能共用了同一份状态", i+1, reason, i == 0)
			}
		}
	}

	// reset 只作用于指定任务：别的任务正在说的话不能一起被抹掉
	table.state(otherName, skipLockBusy).markNoted()
	table.reset(jobName)
	for _, reason := range all {
		if table.state(jobName, reason).isNoted() {
			t.Errorf("reset 后成因 %q 应回到未记录状态", reason)
		}
	}
	if !table.state(otherName, skipLockBusy).isNoted() {
		t.Error("reset 不该影响其它任务的跳过状态")
	}
}

// TestSkipDescriptors 每种跳过成因都必须配有完整的日志文案。
//
// 每个任务每个成因至多两类输出：首次 Info、拿到"续期已断"证据时一条 Error。
// alarm 是否必填与"该成因会不会告警"绑定：period_claimed 永远不告警
// （见 job.escalatesToAlarm），给它写文案反而说明有人又把它接回告警了
func TestSkipDescriptors(t *testing.T) {
	for _, tc := range []struct {
		reason    skipReason
		wantAlarm bool
	}{
		{skipLockBusy, true},
		{skipPeriodClaimed, false},
	} {
		desc, ok := skipDescriptors[tc.reason]
		if !ok {
			t.Errorf("成因 %q 缺少日志文案", tc.reason)
			continue
		}
		if strings.TrimSpace(desc.info) == "" {
			t.Errorf("成因 %q 的首次 Info 文案为空：首次跳过就彻底不可见了", tc.reason)
		}
		if !tc.wantAlarm {
			if desc.alarm != nil {
				t.Errorf("成因 %q 永不告警，不该有 alarm 文案", tc.reason)
			}
			if desc.hint != nil {
				t.Errorf("成因 %q 没有告警，hint 不会出现在任何地方", tc.reason)
			}
			continue
		}
		// 级别是行为的一部分：文案存在但日志按 Warn 打出去，告警通道永远收不到
		if desc.alarm == nil || strings.TrimSpace(desc.alarm(defaultStuckDivisor)) == "" {
			t.Errorf("成因 %q 需要 alarm 文案（异常证据成立时要能说清原因）", tc.reason)
		}
		// 告警正文带 hint：hint 为空等于让收到告警的人不知道要查什么
		if desc.hint == nil || strings.TrimSpace(desc.hint(defaultStuckDivisor)) == "" {
			t.Errorf("成因 %q 需要 hint 文案（告警要能直接指向排查动作）", tc.reason)
		}
	}

	// PTTL 只对"锁在别人手里"有意义：周期认领分支里的锁是自己刚抢到的
	if !skipDescriptors[skipLockBusy].withLockPTTL {
		t.Error("lock_busy 应带 lockPTTL：它是判断持锁者是否还在续期的唯一线索")
	}
	if skipDescriptors[skipPeriodClaimed].withLockPTTL {
		t.Error("period_claimed 的锁是自己持有的，lockPTTL 只是自锁剩余时间，不该记录")
	}

	// 两种成因的文案必须能区分开，否则日志上分不清是谁跳过的
	busy, claimed := skipDescriptors[skipLockBusy], skipDescriptors[skipPeriodClaimed]
	if busy.info == claimed.info {
		t.Error("两种成因的首次 Info 文案不能相同")
	}
}

// TestEscalatesToAlarm 升到告警级别（Error）的判据：只有"锁在别人手里 +
// 对方已停止续期"才算异常。
//
// 判据用 lockPTTL 而不是跳过时长：正常持锁的 PTTL 恒在 [2/3·TTL, TTL]（看门狗每
// TTL/3 续期一次），掉到 TTL/3 以下说明连续续期失败已达 renewMaxFailures。
// period_claimed 则永不告警——它只说明本周期已被别的实例执行，是协同的正常结果，
// 10 台部署里 9 台天然长期处于该状态
func TestEscalatesToAlarm(t *testing.T) {
	const ttl = 30 * time.Second
	cases := []struct {
		name    string
		reason  skipReason
		pttl    time.Duration
		lockTTL time.Duration
		want    bool
	}{
		{"lock_busy 锁刚续期", skipLockBusy, 29 * time.Second, ttl, false},
		{"lock_busy 正常区间下沿（2/3 TTL）", skipLockBusy, 20 * time.Second, ttl, false},
		{"lock_busy 恰好 1/3 TTL", skipLockBusy, 10 * time.Second, ttl, false},
		{"lock_busy 低于 1/3 TTL", skipLockBusy, 9 * time.Second, ttl, true},
		{"lock_busy 即将过期", skipLockBusy, time.Second, ttl, true},
		{"lock_busy 拿不到 PTTL", skipLockBusy, 0, ttl, false},
		{"lock_busy TTL 未配置", skipLockBusy, 9 * time.Second, 0, false},
		{"period_claimed 永不告警", skipPeriodClaimed, time.Second, ttl, false},
		{"period_claimed 无 PTTL", skipPeriodClaimed, 0, ttl, false},
	}
	for _, tc := range cases {
		j := job{s: newTestScheduler(t), lockTTL: tc.lockTTL}
		if got := j.escalatesToAlarm(tc.reason, tc.pttl); got != tc.want {
			t.Errorf("%s: want %v, got %v（pttl=%v lockTTL=%v）", tc.name, tc.want, got, tc.pttl, tc.lockTTL)
		}
	}

	// 阈值除数可覆盖：默认按 TTL/3 判"续期已断"，改成 2 之后同样的 PTTL 不再算证据。
	// 覆盖必须真的接到判据上，而不是只改配置不生效
	j := job{s: newTestScheduler(t, WithStuckPTTLDivisor(2)), lockTTL: ttl}
	if j.escalatesToAlarm(skipLockBusy, 20*time.Second) {
		t.Error("除数取 2 时阈值升到 15s，20s 的 PTTL 不该算\"续期已断\"")
	}
	if !j.escalatesToAlarm(skipLockBusy, 14*time.Second) {
		t.Error("除数取 2 时 14s 的 PTTL 低于阈值 15s，必须告警")
	}
}

// TestStuckAlarmTextFollowsDivisor 告警文案里的阈值必须按实际除数生成：
// 判据是 lockPTTL < lockTTL/除数，除数可经 WithStuckPTTLDivisor 覆盖，
// 文案写死 1/3 会让收到告警的人按错的阈值去排查
func TestStuckAlarmTextFollowsDivisor(t *testing.T) {
	const (
		jobName = "testStuckAlarmText"
		lockTTL = 10 * time.Second
	)
	for _, tc := range []struct {
		name string
		opts []Option
		// want / unwanted 分别是该除数下应出现、不应出现的阈值写法
		want     string
		unwanted string
	}{
		{"默认除数 3", nil, "1/3", "1/2"},
		{"除数 2", []Option{WithStuckPTTLDivisor(2)}, "1/2", "1/3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := captureLogs(t)
			j := job{
				s:       newTestScheduler(t, tc.opts...),
				name:    jobName,
				lockKey: testKeyPrefix + ":cjLock:" + jobName,
				lockTTL: lockTTL,
				// PTTL 取 1s：两种除数下都低于阈值，确保一定告警
				pttl: func(context.Context) (time.Duration, error) { return time.Second, nil },
			}
			j.logCronSkip(context.Background(), skipLockBusy)

			entry := capture.wantLog(t, slog.LevelError, "PTTL 低于阈值必须告警")
			if !strings.Contains(entry.msg, tc.want) {
				t.Errorf("告警文案应写出实际阈值 %q，实际 %q", tc.want, entry.msg)
			}
			if strings.Contains(entry.msg, tc.unwanted) {
				t.Errorf("告警文案仍带着写死的 %q：除数已改，文案与判据不符：%q", tc.unwanted, entry.msg)
			}
			hint, _ := entry.field(t, "hint").(string)
			if want := "lockTTL/" + strings.TrimPrefix(tc.want, "1/"); !strings.Contains(hint, want) {
				t.Errorf("hint 应写出实际阈值 %q，实际 %q", want, hint)
			}
			if unwanted := "lockTTL/" + strings.TrimPrefix(tc.unwanted, "1/"); strings.Contains(hint, unwanted) {
				t.Errorf("hint 仍带着写死的 %q：%q", unwanted, hint)
			}
		})
	}
}

// TestSkipFirstEmitsInfo 首次竞选落败必须留一条 Info：
// 这是"多机部署确实生效、任务没有被重复执行"的唯一证据，静默掉等于看不见协同。
// 两种成因都必须有；第二次及之后必须完全静默（进程重启才重新记）
func TestSkipFirstEmitsInfo(t *testing.T) {
	const jobName = "testSkipFirstEmitsInfo"
	ctx := context.Background()

	for _, reason := range []skipReason{skipLockBusy, skipPeriodClaimed} {
		t.Run(string(reason), func(t *testing.T) {
			capture := captureLogs(t)
			j := newTestJob(t, testJobSpec{
				jobName:    jobName,
				expression: "0 30 9 * * *",
				lockTTL:    10 * time.Second,
				// 查不到锁的 PTTL：首次 Info 与"濒死"证据无关
				pttl: func(context.Context) (time.Duration, error) { return 0, errors.New("lock not found") },
			})
			var extra []any
			if reason == skipPeriodClaimed {
				extra = []any{"periodKey", "testapp:cjLock:any:ran:1"}
			}

			j.logCronSkip(ctx, reason, extra...)
			entry := capture.wantLog(t, slog.LevelInfo, "首次跳过必须留一条 Info（多机协同生效的证据）")
			if got := entry.field(t, "reason"); got != string(reason) {
				t.Errorf("reason 字段应为 %q，实际 %v", reason, got)
			}
			if got := entry.field(t, "jobName"); got != jobName {
				t.Errorf("jobName 字段应为 %q，实际 %v", jobName, got)
			}
			entry.field(t, "expression")
			entry.field(t, "lockKey")
			entry.field(t, "lockTTL")
			if len(extra) > 0 {
				entry.field(t, "periodKey")
			}
			// 没有读到 PTTL 就不要伪造这个字段：拿不到证据与"证据健康"是两回事
			if _, ok := entry.fields["lockPTTL"]; ok {
				t.Error("采样失败时不该输出 lockPTTL 字段")
			}

			// 之后的跳过不再逐条记录：本进程内只有这一条
			capture.reset()
			j.logCronSkip(ctx, reason, extra...)
			capture.wantSilent(t, "持续跳过只留首次一条")
		})
	}
}

// TestSkipLockBusyRisingEdge lock_busy 的告警按 PTTL 证据触发：
// 锁还在正常续期时完全静默，跌破阈值才报一条 Error，同一段滞留只报一次，
// 恢复后再次滞留必须能重新告警
func TestSkipLockBusyRisingEdge(t *testing.T) {
	const jobName = "testSkipLockBusyRisingEdge"
	ctx := context.Background()

	var (
		pttl    time.Duration
		pttlErr error
	)
	capture := captureLogs(t)
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
		pttl:       func(context.Context) (time.Duration, error) { return pttl, pttlErr },
	})
	state := j.s.skips.state(jobName, skipLockBusy)
	// 首次 Info 已"说过"，本用例只观察告警的上升沿
	state.markNoted()

	// 锁刚被续期：PTTL 远高于 lockTTL/3，没有证据
	pttl = 8 * time.Second
	j.logCronSkip(ctx, skipLockBusy)
	capture.wantSilent(t, "持锁者仍在续期，不该输出任何日志")
	if state.isStuck() {
		t.Fatal("健康 PTTL 不该被记成滞留")
	}

	// 跌破 lockTTL/3：说明续期已断，按 Error 告警（Warn 不进告警通道）
	pttl = 3 * time.Second
	j.logCronSkip(ctx, skipLockBusy)
	entry := capture.wantLog(t, slog.LevelError, "PTTL 跌破 lockTTL/3 必须按 Error 告警")
	entry.field(t, "lockPTTL")
	entry.field(t, "hint")
	if !state.isStuck() {
		t.Error("告警后应记下滞留标志，否则每个 tick 都会重复告警")
	}

	// 同一段滞留：只报一条
	capture.reset()
	j.logCronSkip(ctx, skipLockBusy)
	capture.wantSilent(t, "同一段滞留的告警至多一条")

	// 查不到 PTTL：既不算恢复，也不重复告警
	pttlErr = errors.New("redis timeout")
	capture.reset()
	j.logCronSkip(ctx, skipLockBusy)
	capture.wantSilent(t, "读不到 PTTL 时没有证据")
	if !state.isStuck() {
		t.Error("采样失败不该清掉滞留标志：读不到不等于持锁者恢复了")
	}

	// 锁被别的实例重新持有：状态归零，但不输出
	pttlErr = nil
	pttl = 8 * time.Second
	capture.reset()
	j.logCronSkip(ctx, skipLockBusy)
	capture.wantSilent(t, "恢复本身不是告警")
	if state.isStuck() {
		t.Error("采到健康 PTTL 后应清掉滞留标志，否则下一次滞留报不出来")
	}

	// 新的持锁者也死了：必须能再告一次
	pttl = 3 * time.Second
	capture.reset()
	j.logCronSkip(ctx, skipLockBusy)
	capture.wantLog(t, slog.LevelError, "恢复之后再次滞留必须能重新告警")
}

// TestSkipFirstSightingDyingLockIsAlarmOnly 首次跳过就发现持锁者已死时，
// 只报一条 Error：告警比"本机参与了竞争"更重要，也不能拖到下一次采样
func TestSkipFirstSightingDyingLockIsAlarmOnly(t *testing.T) {
	const jobName = "testSkipFirstSightingDyingLock"
	capture := captureLogs(t)
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
		pttl:       func(context.Context) (time.Duration, error) { return time.Second, nil },
	})

	j.logCronSkip(context.Background(), skipLockBusy)
	capture.wantLog(t, slog.LevelError, "首次就遇到濒死锁必须直接告警，且不额外补一条 Info")
	state := j.s.skips.state(jobName, skipLockBusy)
	if !state.isNoted() || !state.isStuck() {
		t.Errorf("两者同时成立时应同时记下：noted=%v stuck=%v", state.isNoted(), state.isStuck())
	}
}

// TestSkipPeriodClaimedNeverSamplesPTTL period_claimed 连 PTTL 都不查：
// 这把锁是自己刚抢到的，查出来只是自锁的剩余时间，拿它当证据会把
// 10 台部署里 9 台的稳态全变成告警
func TestSkipPeriodClaimedNeverSamplesPTTL(t *testing.T) {
	const jobName = "testSkipPeriodClaimedNoPTTL"
	capture := captureLogs(t)
	samples := 0
	j := newTestJob(t, testJobSpec{
		jobName:    jobName,
		expression: "0 30 9 * * *",
		lockTTL:    10 * time.Second,
		pttl: func(context.Context) (time.Duration, error) {
			samples++
			return time.Second, nil // 故意返回"看起来续期已断"的值
		},
	})
	state := j.s.skips.state(jobName, skipPeriodClaimed)
	state.markNoted()

	j.logCronSkip(context.Background(), skipPeriodClaimed, "periodKey", "testapp:cjLock:any:ran:1")
	capture.wantSilent(t, "period_claimed 是协同的正常结果，永不告警")
	if samples != 0 {
		t.Errorf("period_claimed 不该采样 PTTL，实际查了 %d 次", samples)
	}
	if state.isStuck() {
		t.Error("period_claimed 不参与证据判定，不该被记成滞留")
	}
}

// TestSkipUnknownReasonIsSilent 未登记的成因不应 panic，也不该打出空文案
func TestSkipUnknownReasonIsSilent(t *testing.T) {
	capture := captureLogs(t)
	j := newTestJob(t, testJobSpec{
		jobName:    "testSkipUnknownReason",
		expression: "0 30 9 * * *",
	})
	j.logCronSkip(context.Background(), skipReason("not_registered"))
	capture.wantSilent(t, "没有文案的成因打不出可读的日志，只能静默")
}

// TestSkipAlternatingOutagesCollapse 交替场景下每台每天只剩一条首次 Info。
//
// 10 台跑 1 秒级任务、锁很快释放时，每台大约 9 次跳过夹 1 次成功；
// 若"成功就清零"，一天会被切成 9600 期，每期一条首次 Info，单台 9600 条。
// 状态只是一个进程级布尔位，与成功次数、跳过间隔都无关
func TestSkipAlternatingOutagesCollapse(t *testing.T) {
	state := &skipState{}
	const skipsPerDay = 24 * 60 * 60 / 9 // 9 次跳过夹 1 次成功

	notes, risings := 0, 0
	for range skipsPerDay {
		if state.markNoted() {
			notes++
		}
		// 稳态竞争：锁一直正常续期，没有"濒死"证据
		if state.markStuck(false, true) {
			risings++
		}
	}
	if notes != 1 {
		t.Errorf("一整天交替跳过应只输出 1 条首次 Info，实际 %d 条 —— 状态被成功清零了？", notes)
	}
	if risings != 0 {
		t.Errorf("稳态竞争没有 PTTL 证据，不该告警，实际 %d 次", risings)
	}
}
