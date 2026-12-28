package zctask

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// TaskID 是任务唯一标识，入队时生成。
type TaskID string

// ErrPermanent 是不可恢复错误的哨兵：errors.Is(err, zctask.ErrPermanent) 为真时，
// 队列直接把任务转入死信，不按退避重试。
var ErrPermanent = errors.New("zctask: 不可恢复错误")

// Permanent 把 err 标记为不可恢复错误（例如 payload 解码失败、业务参数非法），
// 队列识别后直接转入死信、不重试；err 为 nil 时返回 nil。
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

type permanentError struct {
	err error
}

func (e *permanentError) Error() string {
	return "zctask: 不可恢复错误: " + e.err.Error()
}

func (e *permanentError) Unwrap() error {
	return e.err
}

func (e *permanentError) Is(target error) bool {
	return target == ErrPermanent
}

// EncodeJSON 用 encoding/json 序列化任务数据，供具体任务的 Encode 转调；框架自身不感知 JSON。
func EncodeJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}

// DecodeJSON 用 encoding/json 把 payload 反序列化成新的任务实例，供具体任务的 Decode 转调。
// T 为任务结构体类型（如 SendEmail），要求 *T 实现 TaskHandler；解码失败返回 Permanent(err)。
func DecodeJSON[T any, PT interface {
	*T
	TaskHandler
}](payload []byte) (TaskHandler, error) {
	v := new(T)
	if err := json.Unmarshal(payload, v); err != nil {
		return nil, Permanent(err)
	}
	return PT(v), nil
}

// Task 是生产者侧任务契约：路由名 + 序列化。
type Task interface {
	Pattern() string
	Encode() ([]byte, error)
}

// TaskInfo 是单次任务执行的运行期元数据，不参与 payload 序列化。
type TaskInfo struct {
	ID          TaskID
	Pattern     string    // 本次任务的路由名（来自队列信封字段，不依赖 payload 内容）
	Attempt     int       // 第几次尝试，从 1 开始；被回收的尝试已计入，回收本身不增加次数
	MaxAttempts int       // 最大尝试次数（含首次执行）
	EnqueuedAt  time.Time // 入队时刻
	RunAt       time.Time // 最近一次计划执行时刻
}

// DeadTask 是死信队列中的任务记录。
type DeadTask struct {
	ID          TaskID
	Pattern     string
	Payload     []byte // task.Encode 得到的原始字节，格式由任务自行解释
	Attempts    int
	MaxAttempts int
	LastError   string
	CreatedAt   time.Time
	FailedAt    time.Time
}

// TaskHandler 是消费者侧任务契约：路由名 + 反序列化 + 处理逻辑。
// 框架消费时先用注册原型调用 Decode 得到新任务实例，再在新实例上调用 Handle（receiver 即本次业务数据）。
type TaskHandler interface {
	Pattern() string
	// Decode 把存储的 payload 反序列化成新的任务实例（与 Encode 使用同一种格式）。
	Decode(payload []byte) (TaskHandler, error)
	Handle(ctx context.Context, info TaskInfo) error
}

// msTime 把 Redis 服务端毫秒时间戳换算为 UTC time.Time（5.2 字段映射）。
func msTime(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}
