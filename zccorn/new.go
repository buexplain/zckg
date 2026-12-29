package zccorn

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"time"

	"github.com/buexplain/zckg/zclock"
	"github.com/redis/go-redis/v9"
	"github.com/robfig/cron/v3"
)

// 本文件负责构造与装配：选定任务锁与周期标记的后端、校验运行参数、搭好 cron。
// 调度器自身的行为在 scheduler.go。

// New 构造多实例部署用的调度器：任务锁走 zclock 的 Redis 租约锁、周期标记走 SETNX，
// 两者都以 client 为后端。keyPrefix 派生任务锁与周期标记的 key（调用方一般传应用名）：
// 改名等于换了一把锁，滚动发布期间新旧实例互不互斥、同一任务会被两个实例同时执行。
//
// 只接受触发点按绝对时间对齐的 cron 表达式（含 @daily 等描述符）。@every 从注册时刻起算，
// 各实例触发点错开、周期标记无法跨实例对齐，Register 会拒绝它（见 Job.Expression）。
//
// client 与 keyPrefix 缺失（client 含 typed nil）、Option 取值非法时返回 error，不 panic 也不兜底：
// 没有 keyPrefix，不同应用会抢同一把锁；没有 Redis，取锁与周期标记都无从谈起。
// 出错时不返回调度器——半成品一旦被注册任务，锁与周期标记的口径就是错的
func New(client redis.UniversalClient, keyPrefix string, opts ...Option) (*Scheduler, error) {
	if isNilRedisClient(client) {
		return nil, errors.New("zccorn: Redis 客户端为空")
	}
	return newScheduler(keyPrefix,
		func(lockKey string, ttl time.Duration) zclock.Locker {
			return zclock.NewRedisLock(client, lockKey, ttl)
		},
		redisMarker{client: client},
		false,
		opts...,
	)
}

// isNilRedisClient 判断 UniversalClient 是否为 nil 或 typed nil
// （如 var c *redis.Client; New(c, ...)）。interface == nil 拦不住 typed nil，
// 它会漏到首次取锁时 zclock.NewRedisLock 的 panic，被 cron.Recover 吞成"任务静默不跑"
func isNilRedisClient(client redis.UniversalClient) bool {
	if client == nil {
		return true
	}
	v := reflect.ValueOf(client)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// NewLocal 构造单机单进程部署用的调度器：任务锁用 zclock 的进程内租约锁（LocalLock）、
// 周期幂等标记用进程内 map，都不需要部署 Redis。
//
// 只适用于"确定只有一个进程在跑"的部署：多实例下每个进程各跑各的，同一任务同一周期
// 会被执行多次。
//
// @every 在这里可用：单进程只有一个实例，每周期天然只执行一次（多实例的 New 会拒绝它）。
//
// 与 Redis 后端的差异（选型前必须知道）：
//   - 互斥范围是整个进程：zclock 的进程内租约表是包级全局的，同进程内再建一个调度器、
//     且 keyPrefix 相同时，两者会互斥（Redis 后端下同理，只是跨进程）；
//   - 周期幂等标记同样是进程级共享的：同进程内同 keyPrefix 的两个调度器，同一周期
//     只执行一次（与锁同范围）；
//   - 租约语义与 Redis 后端一致：同样有 TTL、看门狗续期与失锁判定，任务 ctx 会在失锁
//     （续期发现租约已过期或已被他人持有）或持锁超过 zclock 的最长时限时被取消；
//     进程卡死超过 TTL 时，下一次触发可接管租约；
//   - 进程重启后锁与标记一起失效
//
// keyPrefix 缺失或 Option 取值非法时返回 error，不返回调度器
func NewLocal(keyPrefix string, opts ...Option) (*Scheduler, error) {
	return newScheduler(keyPrefix,
		func(lockKey string, ttl time.Duration) zclock.Locker {
			return zclock.NewLocalLock(lockKey, ttl)
		},
		localMarks,
		true,
		opts...,
	)
}

// newScheduler 装配两套后端并校验运行参数。锁与标记的实现在 New / NewLocal 里选定，
// 这里只关心与后端无关的部分
func newScheduler(keyPrefix string, newLock func(string, time.Duration) zclock.Locker, periodMarker marker, allowEvery bool, opts ...Option) (*Scheduler, error) {
	if keyPrefix == "" {
		return nil, errors.New("zccorn: keyPrefix 为空：任务锁与周期标记都由它派生，缺失会让不同应用抢同一把锁")
	}
	cfg := config{
		newLock:        newLock,
		marker:         periodMarker,
		allowEvery:     allowEvery,
		keyPrefix:      keyPrefix,
		owner:          fmt.Sprintf("%s/%d", keyPrefix, os.Getpid()),
		lockTTLMin:     defaultLockTTLMin,
		lockTTLMax:     defaultLockTTLMax,
		lockTTLDivisor: defaultLockTTLDivisor,
		stuckDivisor:   defaultStuckDivisor,
		stopTimeout:    defaultStopTimeout,
		gateTimeout:    defaultGateTimeout,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	stopCtx, stopCancel := context.WithCancel(context.Background())
	return &Scheduler{
		cfg: cfg,
		cron: cron.New(
			// panic 兜底按任务注入（见 schedule），让恢复日志带上 jobName / lockKey
			cron.WithParser(cronParser),
		),
		failures:   failureTable{state: map[string]failure{}},
		entries:    map[JobID]*registeredJob{},
		cells:      map[string]*lockTTLCell{},
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
	}, nil
}

// cronLogAdapter 把 cron 内部日志（如任务 panic 恢复）汇入 slog 默认 logger，实现 cron.Logger。
// 只做接口适配：zccorn 自己的日志一律直接走 slog.Default()。
// 每条任务构造时带入 jobName / lockKey，让 panic 日志与其它日志字段口径一致
type cronLogAdapter struct {
	jobName string
	lockKey string
}

func (a cronLogAdapter) attrs() []any {
	attrs := []any{"zckg", "zccorn"}
	if a.jobName != "" {
		attrs = append(attrs, "jobName", a.jobName)
	}
	if a.lockKey != "" {
		attrs = append(attrs, "lockKey", a.lockKey)
	}
	return attrs
}

func (a cronLogAdapter) Info(msg string, keysAndValues ...any) {
	slog.Default().Info(msg, append(a.attrs(), keysAndValues...)...)
}

func (a cronLogAdapter) Error(err error, msg string, keysAndValues ...any) {
	attrs := append(a.attrs(), keysAndValues...)
	slog.Default().Error(msg, append(attrs, "error", err.Error())...)
}
