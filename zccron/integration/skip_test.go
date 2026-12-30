package integration

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buexplain/zckg/zccron"
)

// 本文件证明跳过日志的收敛形态：每任务每成因至多一条首次 Info，
// 两种成因（未抢到锁 / 本周期已被认领）各自记首次、互不吞掉，稳态下没有任何 Error。

// TestSkipLogsConvergePerReason 同一个任务先后经历两种跳过成因：
// 阶段一锁被外部持有（lock_busy），阶段二锁放开但后面几个周期的标记已被写掉（period_claimed），
// 阶段三标记过期后真正执行。
//
// 两种成因各存一份状态：共用一份会让其中一种的"首次已说过"把另一种的首次吞掉，
// 两者交替出现时日志上只能看到其中一种
func TestSkipLogsConvergePerReason(t *testing.T) {
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const (
		jobName = "itSkipReasons"
		expr    = "* * * * * *"
	)
	lockKey := prefix + ":cjLock:" + jobName

	logs := &logCollector{}
	defer logs.install()()

	var runs atomic.Int32
	s, err := zccron.New(client, prefix)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := s.Register(zccron.Job{
		Name:       jobName,
		Expression: expr,
		Run:        func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("StartScheduling: %v", err)
	}

	// 阶段一：锁被外部持有 60 秒 → 每次触发都抢不到锁
	if err := client.Set(context.Background(), lockKey, "foreign-holder", 60*time.Second).Err(); err != nil {
		t.Fatalf("写入外部锁失败: %v", err)
	}
	time.Sleep(3 * time.Second)

	// 阶段二：先把后面几个周期的标记写掉，再放开锁 → 触发抢得到锁，但本周期已被认领。
	// 标记 key = 任务锁 key + ":ran:" + 归一调度 + ":" + 桶号（tick 的 Unix 秒）
	segment := probeMarkerSegment(t, expr)
	now := time.Now()
	for sec := 1; sec <= 5; sec++ {
		tick := now.Add(time.Duration(sec) * time.Second).Truncate(time.Second)
		key := fmt.Sprintf("%s:ran:%s:%d", lockKey, segment, tick.Unix())
		if err := client.Set(context.Background(), key, "foreign-claimer", 10*time.Second).Err(); err != nil {
			t.Fatalf("写入外部周期标记失败: %v", err)
		}
	}
	if err := client.Del(context.Background(), lockKey).Err(); err != nil {
		t.Fatalf("删除外部锁失败: %v", err)
	}
	time.Sleep(4 * time.Second)

	// 阶段三：标记覆盖不到的周期里任务真正执行
	waitFor(t, 20*time.Second, "放开锁与标记后任务执行", func() bool { return runs.Load() > 0 })
	s.Stop()

	entries := logs.snapshot()
	skips := filterLogs(entries, "跳过本次触发")
	byReason := map[string]int{}
	for _, l := range skips {
		if got := fieldOf(t, l, "jobName"); got != jobName {
			t.Errorf("跳过日志 jobName=%v，应为 %s", got, jobName)
		}
		reason, _ := fieldOf(t, l, "reason").(string)
		byReason[reason]++
	}
	if byReason["lock_busy"] != 1 {
		t.Errorf("未抢到锁应恰好留一条首次 Info，实际 %d 条", byReason["lock_busy"])
	}
	if byReason["period_claimed"] != 1 {
		t.Errorf("本周期已被认领应恰好留一条首次 Info，实际 %d 条", byReason["period_claimed"])
	}
	if len(skips) != 2 {
		t.Errorf("两种成因各至多一条首次 Info，实际共 %d 条：%+v", len(skips), skips)
	}
	if errs := errorLogs(entries); len(errs) != 0 {
		t.Errorf("稳态跳过不得有任何 Error：%+v", errs)
	}
}

// probeMarkerSegment 让一个探针调度器真跑一拍，读出该表达式在周期标记 key 里的归一调度片段：
// key 规则不对外导出，用例自己拼一套归一逻辑就等于没测
func probeMarkerSegment(t *testing.T, expression string) string {
	t.Helper()
	client := mustRedis(t)
	prefix := newPrefix(t)
	cleanPrefix(t, client, prefix)
	const probeJob = "probeMarkerSegment"

	s, err := zccron.New(client, prefix)
	if err != nil {
		t.Fatalf("构造探针调度器失败: %v", err)
	}
	if _, err := s.Register(zccron.Job{Name: probeJob, Expression: expression, Run: noop}); err != nil {
		t.Fatalf("探针注册 %q 失败: %v", expression, err)
	}
	if err := s.StartScheduling(); err != nil {
		t.Fatalf("探针 StartScheduling 失败: %v", err)
	}
	defer s.Stop()

	pattern := prefix + ":cjLock:" + probeJob + ":ran:*"
	waitFor(t, 15*time.Second, "探针写下一个周期标记", func() bool {
		return len(scanKeys(t, client, pattern)) > 0
	})
	return markerSegment(t, scanKeys(t, client, pattern)[0])
}
