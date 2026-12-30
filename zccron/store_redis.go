package zccron

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// redisMarker 周期幂等标记的 Redis 实现：SETNX 带 TTL，key 到期由 Redis 自动删除
type redisMarker struct {
	client redis.UniversalClient
}

func (m redisMarker) claim(ctx context.Context, key, owner string, ttl time.Duration) (bool, error) {
	return m.client.SetNX(ctx, key, owner, ttl).Result()
}
