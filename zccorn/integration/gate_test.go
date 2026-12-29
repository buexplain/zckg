package integration

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccorn"

	"github.com/redis/go-redis/v9"
)

// 本文件证明闸门阶段（取锁、写周期标记、采样 PTTL）的两路放弃——预算到期与调度停止——
// 在真客户端 + 真 Redis 上的行为，以及它们各自的边界。
//
// 边界（go-redis v9.24.1 + zclock v1.15.0 实测）：
//   - 取锁走 zclock 的 eval，zclock 自己按 ctx 掐表：预算到期与停止都能立刻放弃，
//     与客户端是否把 ctx 截止压到 socket 上无关；
//   - 写周期标记与采样 PTTL 直接走客户端：只有客户端开启 ContextTimeoutEnabled 时
//     预算才能截断在途读；取消永远截不断在途读，触发最多滞留到客户端自己的 ReadTimeout。
//     分类不受影响——放弃后照样静默或只告警一次。
//
// 现场由 faultProxy 制造：被卡住的那类命令既不转发也不回包，真 Redis 上没有副作用。

// hungClient 连故障代理的客户端。关掉重试：否则卡住的命令会被重发，
// 把"多久放弃"放大成多次 ReadTimeout，计时断言就失去意义
func hungClient(t *testing.T, addr string, ctxTimeoutEnabled bool, readTimeout time.Duration) redis.UniversalClient {
	t.Helper()
	client := redis.NewClient(&redis.Options{
		Addr:                  addr,
		MaxRetries:            -1,
		ReadTimeout:           readTimeout,
		WriteTimeout:          readTimeout,
		DialTimeout:           2 * time.Second,
		ContextTimeoutEnabled: ctxTimeoutEnabled,
	})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// waitLog 等到出现文案包含 sub 的日志，返回第一条
func waitLog(t *testing.T, logs *logCollector, sub string, d time.Duration) logRecord {
	t.Helper()
	var found logRecord
	waitFor(t, d, "出现日志："+sub, func() bool {
		got := filterLogs(logs.snapshot(), sub)
		if len(got) == 0 {
			return false
		}
		found = got[0]
		return true
	})
	return found
}

// errorLogs 取全部 Error 级日志：告警通道只收 Error
func errorLogs(entries []logRecord) []logRecord {
	var out []logRecord
	for _, l := range entries {
		if l.Level == slog.LevelError.String() {
			out = append(out, l)
		}
	}
	return out
}

// TestGateBudgetAbandonsHungLockStage 取锁卡死时，闸门预算到期即放弃本次触发：
// 任务体不执行、只告警一次（持续卡死不逐拍刷）、不打跳过日志、
// 真 Redis 上不留下任务锁与周期标记
func TestGateBudgetAbandonsHungLockStage(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const jobName = "itHungLock"
	lockKey := prefix + ":cjLock:" + jobName

	logs := &logCollector{}
	defer logs.install()()

	proxy := newFaultProxy(t, redisAddr(), func(kind string) bool { return kind == kindLock })
	hc := hungClient(t, proxy.addr(), true, 2*time.Second)
	s, err := zccorn.New(hc, prefix, zccorn.WithGateTimeout(300*time.Millisecond))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var runs atomic.Int32
	if _, err := s.Register(zccorn.Job{
		Name:       jobName,
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	sentAt := proxy.waitKind(t, kindLock, 15*time.Second)
	alarm := waitLog(t, logs, "本次未执行（Redis 不可用？）", 15*time.Second)

	// 预算到期即放弃：远早于客户端自己的 ReadTimeout（2s）
	if took := alarm.since(sentAt); took > time.Second {
		t.Errorf("取锁卡死时闸门预算没有截断：命令发出后 %v 才告警（客户端 ReadTimeout 是 2s）", took)
	}
	if got := fieldOf(t, alarm, "stage"); got != "取锁" {
		t.Errorf("告警 stage=%v，应为 取锁", got)
	}

	// 覆盖后续几拍，同时让首次卡住的命令被客户端超时回收（zclock 随后按 token 清理）
	time.Sleep(3 * time.Second)
	entries := logs.snapshot()
	if got := len(filterLogs(entries, "本次未执行（Redis 不可用？）")); got != 1 {
		t.Errorf("持续卡死期间应只告警 1 次，实际 %d 条：%+v", got, filterLogs(entries, "本次未执行（Redis 不可用？）"))
	}
	if runs.Load() != 0 {
		t.Errorf("闸门被放弃的触发不得执行任务体，实际执行 %d 次", runs.Load())
	}
	if skips := filterLogs(entries, "跳过本次触发"); len(skips) != 0 {
		t.Errorf("取锁卡死不是“未抢到锁”，不得打跳过日志：%+v", skips)
	}
	if recovered := filterLogs(entries, "定时任务执行已恢复"); len(recovered) != 0 {
		t.Errorf("从未恢复过，不得打恢复日志：%+v", recovered)
	}
	s.Stop()

	// 卡住的取锁根本没被转发：真 Redis 上既没有任务锁也没有周期标记
	if n, err := client.Exists(context.Background(), lockKey).Result(); err != nil {
		t.Fatalf("查任务锁失败: %v", err)
	} else if n != 0 {
		t.Error("任务锁出现在真 Redis 上：被放弃的取锁不该留下锁")
	}
	if keys := scanKeys(t, client, prefix+":cjLock:"+jobName+":ran:*"); len(keys) != 0 {
		t.Errorf("被放弃的触发不得写周期标记，实际 %d 个：%v", len(keys), keys)
	}
}

// TestStopAbandonsHungLockStageSilently 触发正卡在取锁时停止调度：本次触发立刻放弃，
// 且必须静默——它既不是"未抢到锁"也不是 Redis 故障，误报会让停止看起来像一次业务跳过
func TestStopAbandonsHungLockStageSilently(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	proxy := newFaultProxy(t, redisAddr(), func(kind string) bool { return kind == kindLock })
	hc := hungClient(t, proxy.addr(), true, 2*time.Second)
	// 预算给足 30 秒：这里要证明的是"停止"能掐掉闸门，而不是预算到期
	s, err := zccorn.New(hc, newPrefix(t), zccorn.WithGateTimeout(30*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var runs atomic.Int32
	if _, err := s.Register(zccorn.Job{
		Name:       "itStopInGate",
		Expression: "* * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	proxy.waitKind(t, kindLock, 15*time.Second)
	s.StopScheduling()
	// 越过客户端 ReadTimeout：卡住的命令此时才返回。若停止没有掐掉闸门，
	// 此刻 gateCtx 仍未取消，zccorn 会把它当成 Redis 故障告警
	time.Sleep(3 * time.Second)

	entries := logs.snapshot()
	if errs := errorLogs(entries); len(errs) != 0 {
		t.Errorf("停止掐掉的触发必须静默，实际 %d 条 Error：%+v", len(errs), errs)
	}
	if runs.Load() != 0 {
		t.Errorf("停止掐掉的触发不得执行任务体，实际执行 %d 次", runs.Load())
	}
	if skips := filterLogs(entries, "跳过本次触发"); len(skips) != 0 {
		t.Errorf("停止掐掉的触发不得打跳过日志：%+v", skips)
	}
	if recovered := filterLogs(entries, "定时任务执行已恢复"); len(recovered) != 0 {
		t.Errorf("停止掐掉的触发不得清 Redis 故障态：%+v", recovered)
	}
	s.Stop()
}

// TestGateBudgetOnHungMarkerStage 周期标记写不进去时，闸门预算同样放弃本次触发并告警一次；
// 但这一步直接走客户端，预算能不能截断在途写取决于客户端是否开启 ContextTimeoutEnabled。
// 两种客户端都必须：任务体不执行、任务锁由 defer 释放、周期标记一个都不写
func TestGateBudgetOnHungMarkerStage(t *testing.T) {
	cases := []struct {
		name        string
		ctxTimeout  bool
		readTimeout time.Duration
		minAlarm    time.Duration
		maxAlarm    time.Duration
	}{
		{"客户端把 ctx 截止压到 socket 上", true, 5 * time.Second, 0, time.Second},
		{"客户端不理会 ctx 截止", false, 1500 * time.Millisecond, time.Second, 6 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := mustRedis(t)
			prefix := newPrefix(t)
			cleanPrefix(t, client, prefix)
			const jobName = "itHungMarker"
			lockKey := prefix + ":cjLock:" + jobName

			logs := &logCollector{}
			defer logs.install()()

			proxy := newFaultProxy(t, redisAddr(), func(kind string) bool { return kind == kindMarker })
			hc := hungClient(t, proxy.addr(), tc.ctxTimeout, tc.readTimeout)
			s, err := zccorn.New(hc, prefix, zccorn.WithGateTimeout(300*time.Millisecond))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			var runs atomic.Int32
			if _, err := s.Register(zccorn.Job{
				Name: jobName,
				// 3 秒一拍：卡住的标记最多滞留 1.5 秒，两次触发不重叠。
				// 重叠时"未抢到锁"分支会清掉 Redis 故障态，同一段故障会被拆成两次告警
				Expression: "*/3 * * * * *",
				Run:        func(context.Context) error { runs.Add(1); return nil },
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			if err := s.StartScheduling(); err != nil {
				t.Fatalf("StartScheduling: %v", err)
			}

			sentAt := proxy.waitKind(t, kindMarker, 15*time.Second)
			alarm := waitLog(t, logs, "本次未执行（Redis 不可用？）", 20*time.Second)
			took := alarm.since(sentAt)
			if took < tc.minAlarm || took > tc.maxAlarm {
				t.Errorf("周期标记卡住后 %v 才告警：应在 [%v,%v] 内（预算 300ms，客户端 ReadTimeout %v）",
					took, tc.minAlarm, tc.maxAlarm, tc.readTimeout)
			}
			if got := fieldOf(t, alarm, "stage"); got != "周期标记" {
				t.Errorf("告警 stage=%v，应为 周期标记", got)
			}
			// Stop 等在跑的触发收尾（客户端不理会 ctx 时它们要等满 ReadTimeout）
			s.Stop()

			if runs.Load() != 0 {
				t.Errorf("周期标记没写成不得执行任务体，实际执行 %d 次", runs.Load())
			}
			if got := len(filterLogs(logs.snapshot(), "本次未执行（Redis 不可用？）")); got != 1 {
				t.Errorf("持续卡死期间应只告警 1 次，实际 %d 条", got)
			}
			// 锁抢到了、标记没写成：锁必须由 defer 释放，标记一个都不该有
			if n, err := client.Exists(context.Background(), lockKey).Result(); err != nil {
				t.Fatalf("查任务锁失败: %v", err)
			} else if n != 0 {
				t.Error("任务锁没有释放：闸门放弃后锁会一直占到期满")
			}
			if keys := scanKeys(t, client, prefix+":cjLock:"+jobName+":ran:*"); len(keys) != 0 {
				t.Errorf("周期标记不该出现（被卡住的写没有转发），实际 %d 个：%v", len(keys), keys)
			}
		})
	}
}

// TestStopDoesNotCutHungMarkerStage 边界：写周期标记直接走客户端，取消截不断在途写。
// 停止之后触发仍会滞留到客户端 ReadTimeout 才返回——但分类必须正确：
// 不告警、不打跳过日志、任务体不执行，Stop 也不得因此放弃等待
func TestStopDoesNotCutHungMarkerStage(t *testing.T) {
	logs := &logCollector{}
	defer logs.install()()

	proxy := newFaultProxy(t, redisAddr(), func(kind string) bool { return kind == kindMarker })
	hc := hungClient(t, proxy.addr(), true, 1500*time.Millisecond)
	s, err := zccorn.New(hc, newPrefix(t), zccorn.WithGateTimeout(30*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var runs atomic.Int32
	if _, err := s.Register(zccorn.Job{
		Name: "itStopInMarker",
		// 3 秒一拍：同一时刻只有一次触发卡在周期标记上，Stop 的等待时长才可预期
		Expression: "*/3 * * * * *",
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	proxy.waitKind(t, kindMarker, 15*time.Second)
	s.StopScheduling()
	begin := time.Now()
	s.Stop()
	waited := time.Since(begin)

	if waited < time.Second {
		t.Errorf("Stop 只等了 %v：卡在周期标记的触发应滞留到客户端 ReadTimeout（1.5s）", waited)
	}
	if waited > 8*time.Second {
		t.Errorf("Stop 等了 %v：远超 stopTimeout 预算", waited)
	}
	entries := logs.snapshot()
	if errs := errorLogs(entries); len(errs) != 0 {
		t.Errorf("停止掐掉的触发必须静默，实际 %d 条 Error：%+v", len(errs), errs)
	}
	if runs.Load() != 0 {
		t.Errorf("停止掐掉的触发不得执行任务体，实际执行 %d 次", runs.Load())
	}
	if gaveUp := filterLogs(entries, "等待在跑定时任务退出超时"); len(gaveUp) != 0 {
		t.Errorf("滞留时间短于 stopTimeout，不该放弃等待：%+v", gaveUp)
	}
}

// TestGateBudgetOnHungPttlsSample 边界：未抢到锁时采样 PTTL 也直接走客户端，
// 预算能不能截断同样取决于客户端。但采样失败只是"没有证据"——
// 不得因此告警成 Redis 故障，也不得让这次跳过消失：首次跳过日志照留一条
func TestGateBudgetOnHungPttlsSample(t *testing.T) {
	cases := []struct {
		name        string
		ctxTimeout  bool
		readTimeout time.Duration
		minSkip     time.Duration
		maxSkip     time.Duration
	}{
		{"客户端把 ctx 截止压到 socket 上", true, 5 * time.Second, 0, time.Second},
		{"客户端不理会 ctx 截止", false, 1500 * time.Millisecond, time.Second, 6 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := mustRedis(t)
			prefix := newPrefix(t)
			cleanPrefix(t, client, prefix)
			const jobName = "itHungPttl"
			lockKey := prefix + ":cjLock:" + jobName
			// 外部持锁 60 秒：每次触发都走"未抢到锁"分支，随后采样 PTTL
			if err := client.Set(context.Background(), lockKey, "foreign-holder", 60*time.Second).Err(); err != nil {
				t.Fatalf("写入外部锁失败: %v", err)
			}

			logs := &logCollector{}
			defer logs.install()()

			proxy := newFaultProxy(t, redisAddr(), func(kind string) bool { return kind == kindPTTL })
			hc := hungClient(t, proxy.addr(), tc.ctxTimeout, tc.readTimeout)
			s, err := zccorn.New(hc, prefix, zccorn.WithGateTimeout(300*time.Millisecond))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			var runs atomic.Int32
			if _, err := s.Register(zccorn.Job{
				Name:       jobName,
				Expression: "* * * * * *",
				Run:        func(context.Context) error { runs.Add(1); return nil },
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}
			if err := s.StartScheduling(); err != nil {
				t.Fatalf("StartScheduling: %v", err)
			}

			sentAt := proxy.waitKind(t, kindPTTL, 15*time.Second)
			skip := waitLog(t, logs, "跳过本次触发", 20*time.Second)
			took := skip.since(sentAt)
			if took < tc.minSkip || took > tc.maxSkip {
				t.Errorf("PTTL 采样卡住后 %v 才记跳过：应在 [%v,%v] 内（预算 300ms，客户端 ReadTimeout %v）",
					took, tc.minSkip, tc.maxSkip, tc.readTimeout)
			}
			if got := fieldOf(t, skip, "reason"); got != "lock_busy" {
				t.Errorf("跳过成因 reason=%v，应为 lock_busy", got)
			}
			s.Stop()

			entries := logs.snapshot()
			if got := len(filterLogs(entries, "跳过本次触发")); got != 1 {
				t.Errorf("持续跳过应只留一条首次 Info，实际 %d 条：%+v", got, filterLogs(entries, "跳过本次触发"))
			}
			if errs := errorLogs(entries); len(errs) != 0 {
				t.Errorf("采样不到 PTTL 只是没有证据，不得告警：%+v", errs)
			}
			if runs.Load() != 0 {
				t.Errorf("锁在别人手里时不该执行，实际执行 %d 次", runs.Load())
			}
		})
	}
}
