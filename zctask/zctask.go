package zctask

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// MinLease 允许的最小租约时长。
const MinLease = 300 * time.Millisecond

// TaskID 是任务唯一标识，入队时生成。
type TaskID string

// ErrPermanent 是不可恢复错误的哨兵：errors.Is(err, zctask.ErrPermanent) 为真时，
// 队列直接把任务转入死信，不按退避重试。
var ErrPermanent = errors.New("zctask: 不可恢复错误")

// ErrLeaseLost handler ctx 因租约失效被取消时的 context.Cause。
var ErrLeaseLost = errors.New("zctask: 已失去租约")

// ErrShutdownTimeout 停机等待超过 ShutdownTimeout 时 Run 的返回值，同时是 handler ctx 的强制取消原因。
var ErrShutdownTimeout = errors.New("zctask: 停机等待超时，强制取消任务")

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

type enqueueConfig struct {
	delay          time.Duration
	maxAttempts    int
	maxAttemptsSet bool // 区分「未传 WithMaxAttempts（沿用默认/原值）」与「显式传入（需校验 >=1）」
}

// EnqueueOption 覆盖单个任务的入队参数。
type EnqueueOption func(*enqueueConfig)

// WithDelay 延迟 d 后到期；d == 0 等价立即执行，负数在 Enqueue 时返回 error。
func WithDelay(d time.Duration) EnqueueOption {
	return func(c *enqueueConfig) { c.delay = d }
}

// WithMaxAttempts 覆盖该任务的最大尝试次数（含首次执行）；n < 1 时在 Enqueue / ReplayDead 返回 error。
func WithMaxAttempts(n int) EnqueueOption {
	return func(c *enqueueConfig) {
		c.maxAttempts = n
		c.maxAttemptsSet = true
	}
}

type queueConfig struct {
	concurrency     int
	pollInterval    time.Duration
	lease           time.Duration
	shutdownTimeout time.Duration
	maxAttempts     int
	backoffBase     time.Duration
	backoffCap      time.Duration
	deadMaxLen      int
}

func defaultQueueConfig() queueConfig {
	return queueConfig{
		concurrency:     10,
		pollInterval:    time.Second,
		lease:           30 * time.Second,
		shutdownTimeout: 10 * time.Second,
		maxAttempts:     3,
		backoffBase:     5 * time.Second,
		backoffCap:      5 * time.Minute,
		deadMaxLen:      1000,
	}
}

func (c queueConfig) validate() error {
	switch {
	case c.concurrency <= 0:
		return fmt.Errorf("zctask: 并发数非法 concurrency=%d", c.concurrency)
	case c.pollInterval <= 0:
		return fmt.Errorf("zctask: 轮询间隔非法 pollInterval=%v", c.pollInterval)
	case c.lease < MinLease:
		return fmt.Errorf("zctask: 租约时长 %v 小于 MinLease %v", c.lease, MinLease)
	case c.shutdownTimeout <= 0:
		return fmt.Errorf("zctask: 停机等待预算非法 shutdownTimeout=%v", c.shutdownTimeout)
	case c.maxAttempts < 1:
		return fmt.Errorf("zctask: 最大尝试次数非法 maxAttempts=%d", c.maxAttempts)
	case c.backoffBase <= 0 || c.backoffCap < c.backoffBase:
		return fmt.Errorf("zctask: 退避区间非法 base=%v cap=%v", c.backoffBase, c.backoffCap)
	case c.deadMaxLen < 0:
		return fmt.Errorf("zctask: 死信上限非法 deadMaxLen=%d", c.deadMaxLen)
	}
	return nil
}

// Option 覆盖队列级默认参数。
type Option func(*queueConfig)

func WithConcurrency(n int) Option {
	return func(c *queueConfig) { c.concurrency = n }
}

func WithPollInterval(d time.Duration) Option {
	return func(c *queueConfig) { c.pollInterval = d }
}

func WithLease(d time.Duration) Option {
	return func(c *queueConfig) { c.lease = d }
}

func WithShutdownTimeout(d time.Duration) Option {
	return func(c *queueConfig) { c.shutdownTimeout = d }
}

func WithDefaultMaxAttempts(n int) Option {
	return func(c *queueConfig) { c.maxAttempts = n }
}

func WithRetryBackoff(base, cap time.Duration) Option {
	return func(c *queueConfig) {
		c.backoffBase = base
		c.backoffCap = cap
	}
}

func WithDeadLetterMaxLen(n int) Option {
	return func(c *queueConfig) { c.deadMaxLen = n }
}

// Queue 是一个由 keyPrefix 隔离的任务队列命名空间。
type Queue struct {
	client    redis.UniversalClient
	keyPrefix string
	cfg       queueConfig
}

// New 构造队列；keyPrefix 由调用方显式传入，用于隔离同一 Redis DB 下的多个队列。
func New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Queue, error) {
	if client == nil {
		return nil, errors.New("zctask: Redis 客户端为空")
	}
	if keyPrefix == "" {
		return nil, errors.New("zctask: keyPrefix 为空")
	}
	cfg := defaultQueueConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Queue{client: client, keyPrefix: keyPrefix, cfg: cfg}, nil
}

// Enqueue 投递任务：task 为 nil、Pattern 为空、选项非法或 Encode 失败时，
// 在写 Redis 前直接返回 error。
func (q *Queue) Enqueue(ctx context.Context, task Task, opts ...EnqueueOption) (TaskID, error) {
	_ = ctx
	_ = task
	_ = opts
	// TODO: 校验 task/Pattern/Encode，调用 enqueue Lua 脚本
	return "", nil
}

// Handle 注册处理器：必须在 Run 之前调用；重复注册、空 Pattern、nil 返回 error。
func (q *Queue) Handle(task TaskHandler) error {
	_ = task
	// TODO: 校验并入表（Run 启动后只读，无需并发锁）
	return nil
}

// Run 阻塞运行消费者：ctx 取消后未开始的动作停止，在途任务等待跑完。
func (q *Queue) Run(ctx context.Context) error {
	_ = ctx
	// TODO: 轮询循环、租约续期与优雅停机
	return nil
}

// DeadTasks 返回死信列表（最新在前）。
func (q *Queue) DeadTasks(ctx context.Context, limit int) ([]DeadTask, error) {
	_ = ctx
	_ = limit
	// TODO: 读取 dead list 与任务记录
	return nil, nil
}

// ReplayDead 重放一条死信（重置 attempts，保留 TaskID）；未命中返回 (false, nil)。
func (q *Queue) ReplayDead(ctx context.Context, id TaskID, opts ...EnqueueOption) (bool, error) {
	_ = ctx
	_ = id
	_ = opts
	// TODO: replayDead Lua 脚本
	return false, nil
}

// DeleteDead 删除一条死信；未命中返回 (false, nil)。
func (q *Queue) DeleteDead(ctx context.Context, id TaskID) (bool, error) {
	_ = ctx
	_ = id
	// TODO: deleteDead Lua 脚本
	return false, nil
}
