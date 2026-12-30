package zctask

import (
	"errors"
	"log/slog"
	"time"
)

// MinLease 允许的最小租约时长。
const MinLease = 300 * time.Millisecond

// ErrLeaseLost handler ctx 因租约失效被取消时的 context.Cause。
var ErrLeaseLost = errors.New("zctask: 已失去租约")

// ErrShutdownTimeout 停机等待超过 ShutdownTimeout 时 Run 的返回值，同时是 handler ctx 的强制取消原因。
var ErrShutdownTimeout = errors.New("zctask: 停机等待超时，强制取消任务")

// failureStage 标识失败发生在哪个阶段，是 classify 的唯一裁决输入。
type failureStage uint8

const (
	stageNone failureStage = iota
	stageDecode
	stageHandle
	stagePanic
	stageUnregistered
)

// String 返回稳定的阶段名，供 metrics 的 LabelStage 使用。
func (s failureStage) String() string {
	switch s {
	case stageDecode:
		return "decode"
	case stageHandle:
		return "handle"
	case stagePanic:
		return "panic"
	case stageUnregistered:
		return "unregistered"
	default:
		return "none"
	}
}

// classify 是错误分类、日志级别与 last_error 文本的单一判定点：
// 返回 permanent（是否 fail(permanent=1)）、日志级别与 last_error 文本（截断由 textutil.go 负责）。
//
// 分阶段口径：Decode 阶段任一 error（含 (nil, nil)）一律 permanent；Handle 阶段
// permanent 当且仅当 errors.Is(err, ErrPermanent)；panic 与未注册 Pattern 均按可重试处理。
func classify(stage failureStage, err error) (permanent bool, level slog.Level, text string) {
	switch stage {
	case stageDecode:
		if err == nil {
			err = errors.New("zctask: Decode 返回空实例 (nil, nil)")
		}
		return true, slog.LevelError, err.Error()
	case stagePanic:
		return false, slog.LevelError, errText(err)
	case stageUnregistered:
		return false, slog.LevelWarn, "未注册的任务类型: " + errText(err)
	case stageHandle:
		if err == nil {
			return false, slog.LevelInfo, ""
		}
		if errors.Is(err, ErrPermanent) {
			return true, slog.LevelError, err.Error()
		}
		return false, slog.LevelWarn, err.Error()
	default:
		return false, slog.LevelInfo, ""
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
