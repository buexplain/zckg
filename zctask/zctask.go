package zctask

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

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

type Task struct {
	PatternName string `json:"pattern"`
}

func (r Task) Pattern() string {
	return r.PatternName
}

// TaskInterface 是任务数据与生产者需要实现的最小契约。
type TaskInterface interface {
	Pattern() string
	Payload() ([]byte, error)
}

// HandlerInterface 是消费者处理器契约：接收框架按注册原型反序列化后的任务对象。
type HandlerInterface interface {
	Handle(ctx context.Context, task TaskInterface) error
}

// TaskHandler 同时提供路由、序列化与处理逻辑，用于注册消费者。
type TaskHandler interface {
	TaskInterface
	HandlerInterface
}

type enqueueConfig struct {
	delay       time.Duration
	maxAttempts int
}

// EnqueueOption 覆盖单个任务的入队参数。
type EnqueueOption func(*enqueueConfig)

func WithDelay(d time.Duration) EnqueueOption {
	return func(c *enqueueConfig) { c.delay = d }
}

func WithMaxAttempts(n int) EnqueueOption {
	return func(c *enqueueConfig) { c.maxAttempts = n }
}

type Queue struct {
}

func New(client redis.UniversalClient, keyPrefix string) *Queue {
	//keyPrefix  必须显示传递进来
	return &Queue{}
}

// Enqueue 投递任务：Payload 的错误或序列化失败必须在写 Redis 前返回。
func (q *Queue) Enqueue(ctx context.Context, task TaskInterface, opts ...EnqueueOption) (TaskID, error) {
	_ = ctx
	_ = task
	_ = opts
	// TODO: 校验 task/Pattern/Payload，调用 enqueue Lua 脚本
	return "", nil
}

// Handle 注册处理器：必须在 Run 之前调用；重复注册、空 Pattern、nil 返回 error。
func (q *Queue) Handle(task TaskHandler) error {
	_ = task
	// TODO: 校验并入表（Run 启动后只读，无需并发锁）
	return nil
}

func (q *Queue) Run(ctx context.Context) error {
	_ = ctx
	// TODO: 轮询循环、租约续期与优雅停机
	return nil
}
