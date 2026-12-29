package zctask

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// classify 分阶段口径的表驱动锁死：Decode 阶段任一 error → permanent=1；
// Handle 阶段 permanent=1 当且仅当 errors.Is(err, ErrPermanent)。
func TestClassify(t *testing.T) {
	cases := []struct {
		name      string
		stage     failureStage
		err       error
		permanent bool
		level     slog.Level
		textHas   string
	}{
		{"Decode 返回 nil 实例", stageDecode, nil, true, slog.LevelError, "Decode 返回空实例"},
		{"Decode 普通 error 仍不可恢复", stageDecode, errors.New("bad payload"), true, slog.LevelError, "bad payload"},
		{"Decode 包装 Permanent", stageDecode, Permanent(errors.New("bad json")), true, slog.LevelError, "bad json"},
		{"Handle 普通错误可重试", stageHandle, errors.New("临时失败"), false, slog.LevelWarn, "临时失败"},
		{"Handle Permanent", stageHandle, Permanent(errors.New("参数非法")), true, slog.LevelError, "参数非法"},
		{"Handle 包装 ErrPermanent", stageHandle, fmt.Errorf("wrap: %w", ErrPermanent), true, slog.LevelError, "wrap"},
		{"panic 可重试但记 ERROR", stagePanic, errors.New("panic: index out of range"), false, slog.LevelError, "panic"},
		{"未注册 Pattern 可重试记 WARN", stageUnregistered, fmt.Errorf("send:new"), false, slog.LevelWarn, "未注册的任务类型: send:new"},
		{"成功无失败", stageNone, nil, false, slog.LevelInfo, ""},
		{"Handle nil 不失败", stageHandle, nil, false, slog.LevelInfo, ""},
		{"未知阶段保守放行", failureStage(255), errors.New("ignored"), false, slog.LevelInfo, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			permanent, level, text := classify(tc.stage, tc.err)
			if permanent != tc.permanent || level != tc.level {
				t.Fatalf("classify=(%v,%v)，期望 (%v,%v)", permanent, level, tc.permanent, tc.level)
			}
			if tc.textHas != "" && !strings.Contains(text, tc.textHas) {
				t.Fatalf("text=%q 未包含 %q", text, tc.textHas)
			}
		})
	}
}

func TestExportedErrors(t *testing.T) {
	for _, err := range []error{ErrPermanent, ErrLeaseLost, ErrShutdownTimeout} {
		if err == nil || err.Error() == "" {
			t.Fatal("导出错误哨兵应有可读文本")
		}
	}
	if ErrPermanent == ErrLeaseLost || ErrLeaseLost == ErrShutdownTimeout {
		t.Fatal("错误哨兵必须是不同实例")
	}
}
