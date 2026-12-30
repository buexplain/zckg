package zccron

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestNewJob newJob 负责把一条 Job 配置变成运行期任务：表达式归一、
// 锁 key/所有者派生、锁 TTL。这些值直接决定"哪些实例互斥"，不是内部细节
func TestNewJob(t *testing.T) {
	s := newTestScheduler(t)
	const jobName = "testNewJob"

	t.Run("表达式两侧空格被归一", func(t *testing.T) {
		j, err := s.newJob(Job{Name: jobName, Expression: "  0 30 9 * * *  ", Run: noop})
		if err != nil {
			t.Fatalf("合法表达式不应失败: %v", err)
		}
		if j.expression != "0 30 9 * * *" {
			t.Errorf("表达式应去掉两侧空格，实际 %q", j.expression)
		}
		if j.sched.Next(time.Now()).IsZero() {
			t.Error("应解析出可用的调度计划")
		}
	})

	t.Run("锁 key 与所有者按 keyPrefix 派生", func(t *testing.T) {
		j, err := s.newJob(Job{Name: jobName, Expression: "0 30 9 * * *", Run: noop})
		if err != nil {
			t.Fatalf("合法表达式不应失败: %v", err)
		}
		if want := testKeyPrefix + ":cjLock:" + jobName; j.lockKey != want {
			t.Errorf("锁 key 应为 %q，实际 %q", want, j.lockKey)
		}
		if !strings.HasPrefix(j.owner, testKeyPrefix+"/") {
			t.Errorf("所有者应由 keyPrefix 与进程号组成，实际 %q", j.owner)
		}
	})

	t.Run("锁 TTL 按调度周期推导", func(t *testing.T) {
		j, err := s.newJob(Job{Name: jobName, Expression: "0 30 9 * * *", Run: noop})
		if err != nil {
			t.Fatalf("合法表达式不应失败: %v", err)
		}
		// 每日任务：24h/6=4h，取到上限。各周期的取值由 TestDefaultLockTTL 覆盖，
		// 这里只钉住 newJob 确实接上了推导
		if j.lockTTL != 10*time.Minute {
			t.Errorf("锁 TTL 应按周期推导为 10m0s，实际 %v", j.lockTTL)
		}
	})

	t.Run("空表达式", func(t *testing.T) {
		for _, expression := range []string{"", "   "} {
			if _, err := s.newJob(Job{Name: jobName, Expression: expression, Run: noop}); !errors.Is(err, errExpressionEmpty) {
				t.Errorf("表达式 %q 应判定为空表达式，实际 %v", expression, err)
			}
		}
	})

	t.Run("非法表达式", func(t *testing.T) {
		_, err := s.newJob(Job{Name: jobName, Expression: "61 * * * * *", Run: noop})
		if err == nil {
			t.Fatal("非法表达式应返回错误")
		}
		if errors.Is(err, errExpressionEmpty) {
			t.Error("非法表达式不能与\"空表达式\"混为一谈：两者都让注册失败，但错误要能区分")
		}
	})
}
