// Package boundedcache 提供读路径无锁、写入路径有界的进程级缓存，
// 供 zcdb / zchttp 缓存由 reflect.Type 确定性重建的只读元信息。
package boundedcache

import "sync"

// Cache 有界缓存：Load 走 sync.Map 无锁；仅未命中写入时持锁执行容量检查与淘汰。
// 淘汰采用整表清空（generation reset）而非 LRU：不引入链表维护与读路径锁竞争，
// 且缓存项均为可由键确定性重建的元信息，清空只影响命中率、不影响正确性。
// 缓存值须构建后只读、不可变；零值不可使用，须经 New 构造。
type Cache[K comparable, V any] struct {
	mu   sync.Mutex
	data sync.Map // map[K]V
	size int
	max  int
}

// New 创建容量上限为 max 的缓存；max <= 0 时按 1 处理。
func New[K comparable, V any](max int) *Cache[K, V] {
	if max <= 0 {
		max = 1
	}
	return &Cache[K, V]{max: max}
}

// Load 返回键 k 对应的缓存值。
func (c *Cache[K, V]) Load(k K) (V, bool) {
	if v, ok := c.data.Load(k); ok {
		return v.(V), true
	}
	var zero V
	return zero, false
}

// Delete 删除键 k 并维护条目计数，供测试隔离使用。
func (c *Cache[K, V]) Delete(k K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, loaded := c.data.LoadAndDelete(k); loaded && c.size > 0 {
		c.size--
	}
}

// Len 返回当前条目数，供观测与测试使用。
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.size
}

// GetOrBuild 优先命中缓存；未命中时在锁外调用 build，再在锁内按容量写入。
// 并发首次构建同一键时所有调用方返回同一份缓存实例；build 可能被重复调用，
// 要求同一键的构建结果确定性相同（只读元信息满足该前提）。
func (c *Cache[K, V]) GetOrBuild(k K, build func() V) V {
	if v, ok := c.Load(k); ok {
		return v
	}
	v := build()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.size >= c.max {
		c.data.Range(func(kk, _ any) bool {
			c.data.Delete(kk)
			return true
		})
		c.size = 0
	}
	if actual, loaded := c.data.LoadOrStore(k, v); loaded {
		return actual.(V)
	}
	c.size++
	return v
}
