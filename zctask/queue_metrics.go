package zctask

import (
	"context"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// collectDepth 按轮询节拍采集队列深度与滞后仪表，仅在注入 Metrics 时由 scheduler 调用。
// 到期时刻统一由 Redis TIME 取得，与 delayed/processing 的 score 同源，避免本机时钟漂移
// （与 Lua 脚本的 now 口径一致，见 docs/maintainers.md「Redis 数据模型」）。
// 每项命令无论成败都过 reportRedis：失败按阶段收敛日志并跳过该仪表、不影响主消费流程，
// 成功则清除该阶段的收敛状态（否则 active 永久驻留，后续故障被永久静默）。
func (q *Queue) collectDepth(ctx context.Context) {
	t, err := q.client.Time(ctx).Result()
	q.reportRedis("metrics:time", err)
	if err != nil {
		return
	}
	now := t.UnixMilli()

	n, err := q.client.LLen(ctx, q.keys.ready).Result()
	q.depthSample("ready", EventQueueDepthReady, float64(n), err)

	n, err = q.client.ZCard(ctx, q.keys.delayed).Result()
	q.depthSample("delayed", EventQueueDepthDelayed, float64(n), err)

	earliest, err := q.client.ZRangeByScoreWithScores(ctx, q.keys.delayed, &redis.ZRangeBy{
		Min: "-inf", Max: "+inf", Offset: 0, Count: 1,
	}).Result()
	q.reportRedis("metrics:delayed_lag", err)
	if err == nil {
		q.record(EventQueueDelayedLagMs, 0, 0, delayedLag(now, earliest))
	}

	n, err = q.client.ZCard(ctx, q.keys.processing).Result()
	q.depthSample("processing", EventQueueDepthProcessing, float64(n), err)

	n, err = q.client.ZCount(ctx, q.keys.processing, "-inf", strconv.FormatInt(now, 10)).Result()
	q.depthSample("expired_processing", EventQueueExpiredProcessing, float64(n), err)

	n, err = q.client.LLen(ctx, q.keys.dead).Result()
	q.depthSample("dead", EventQueueDepthDead, float64(n), err)
}

// depthSample 把一次深度查询的结果转成 gauge 事件与故障收敛日志。
// 成功与失败都必须过 reportRedis：只报失败会让收敛标记永久驻留，该阶段后续故障不再记 ERROR、
// 恢复 INFO 永不触发（见 queue_metrics_test.go 的 TestDepthSampleStageRecovery）。
func (q *Queue) depthSample(stage, event string, value float64, err error) {
	q.reportRedis("metrics:"+stage, err)
	if err != nil {
		return
	}
	q.record(event, 0, 0, value)
}

// delayedLag 返回最早到期任务相对 Redis now 的逾期毫秒；无到期任务返回 0。
func delayedLag(now int64, earliest []redis.Z) float64 {
	if len(earliest) == 0 {
		return 0
	}
	return float64(max(0, now-int64(earliest[0].Score)))
}
