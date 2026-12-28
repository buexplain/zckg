package zctask

import (
	"strings"
	"testing"
)

func TestQueueKeysDerivation(t *testing.T) {
	k := newQueueKeys("{myapp}:orders")
	want := []string{
		"{myapp}:orders:tq:ready",
		"{myapp}:orders:tq:delayed",
		"{myapp}:orders:tq:processing",
		"{myapp}:orders:tq:dead",
		"{myapp}:orders:tq:tasks",
	}
	got := k.keys()
	if len(got) != 5 {
		t.Fatalf("固定 key 应为 5 个，实际 %d", len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("KEYS[%d] 应为 %s，实际 %s", i+1, want[i], got[i])
		}
	}
	// hash tag 派生出的 5 个 key 保持同槽前缀。
	for _, key := range got {
		if !strings.HasPrefix(key, "{myapp}:orders:tq:") {
			t.Fatalf("key 未带预期 hash tag 前缀: %s", key)
		}
	}
}

func TestQueueKeysPrefixIsolation(t *testing.T) {
	a := newQueueKeys("app:a").keys()
	b := newQueueKeys("app:b").keys()
	set := make(map[string]bool)
	for _, key := range a {
		set[key] = true
	}
	for _, key := range b {
		if set[key] {
			t.Fatalf("不同前缀不应共享 key: %s", key)
		}
	}
}

func TestTaskFieldSuffixes(t *testing.T) {
	want := []string{"type", "payload", "attempts", "max_attempts", "created_at",
		"run_at", "token", "last_error", "failed_at"}
	if len(taskFieldSuffixes) != 9 {
		t.Fatalf("5.1 固定字段后缀应为 9 项，实际 %d", len(taskFieldSuffixes))
	}
	for i := range want {
		if taskFieldSuffixes[i] != want[i] {
			t.Fatalf("第 %d 项应为 %s，实际 %s（顺序即 HMGET/HDEL 顺序）", i, want[i], taskFieldSuffixes[i])
		}
	}
	k := newQueueKeys("app")
	if got := k.field("id-1", "token"); got != "id-1:token" {
		t.Fatalf("field 拼接错误: %s", got)
	}
	fields := k.fields("id-1")
	if len(fields) != 9 {
		t.Fatalf("fields 应返回 9 项，实际 %d", len(fields))
	}
	for i, suffix := range taskFieldSuffixes {
		if fields[i] != "id-1:"+suffix {
			t.Fatalf("fields[%d]=%s，期望 id-1:%s", i, fields[i], suffix)
		}
	}
}
