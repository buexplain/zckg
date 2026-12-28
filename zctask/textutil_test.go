package zctask

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateLastErrorRuneBoundary(t *testing.T) {
	orig := maxLastErrorBytes
	maxLastErrorBytes = 10
	defer func() { maxLastErrorBytes = orig }()

	// 「中」为 3 字节：上限 10 时只能保留 3 个完整 rune（9 字节），不能切开第 4 个。
	got := truncateLastError(strings.Repeat("中", 10))
	assertUTF8Bounded(t, got, 10)
	if got != "中中中" {
		t.Fatalf("应按 rune 边界截断，实际 %q", got)
	}
	if got := truncateLastError("hello"); got != "hello" {
		t.Fatalf("短文本应原样返回，实际 %q", got)
	}
}

func TestTruncateLastErrorInvalidUTF8(t *testing.T) {
	got := truncateLastError("a" + string([]byte{0xff}) + "中b")
	assertUTF8Bounded(t, got, maxLastErrorBytes)
	if got != "a中b" {
		t.Fatalf("非法字节应跳过且结果合法 UTF-8，实际 %q", got)
	}
}

func TestTruncateLastErrorAllSources(t *testing.T) {
	orig := maxLastErrorBytes
	maxLastErrorBytes = 32
	defer func() { maxLastErrorBytes = orig }()

	sources := []string{
		errors.New("handler 返回错误：依赖超时，需要重试").Error(),
		Permanent(errors.New("业务参数非法：收件人为空")).Error(),
		"Decode 失败: invalid character 'x' looking for beginning of value",
		"未注册的任务类型: send:new-type",
		reclaimReasonText,
	}
	for _, src := range sources {
		got := truncateLastError(src)
		assertUTF8Bounded(t, got, maxLastErrorBytes)
		if !utf8.ValidString(got) {
			t.Fatalf("来源 %q 截断后不是合法 UTF-8", src)
		}
		if len(src) > maxLastErrorBytes && len(got) == 0 {
			t.Fatalf("来源 %q 被截断为空", src)
		}
	}
}

func TestTruncateLastErrorDefaultLimit(t *testing.T) {
	if maxLastErrorBytes != 1024 || maxPayloadBytes != 1<<20 {
		t.Fatalf("固定内部常量默认值偏离: lastError=%d payload=%d", maxLastErrorBytes, maxPayloadBytes)
	}
	got := truncateLastError(strings.Repeat("中文错误", 1000))
	assertUTF8Bounded(t, got, 1024)
}
