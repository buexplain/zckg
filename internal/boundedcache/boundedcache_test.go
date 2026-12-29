package boundedcache

import (
	"fmt"
	"sync"
	"testing"
)

// TestCache_BoundedEviction 验证条目数达到上限时整表淘汰并写入新条目，
// 缓存始终有界，且命中与重复构建同一键不会虚增计数。
func TestCache_BoundedEviction(t *testing.T) {
	c := New[string, int](3)
	for i := 1; i <= 3; i++ {
		k := fmt.Sprintf("k%d", i)
		if got := c.GetOrBuild(k, func() int { return i }); got != i {
			t.Fatalf("GetOrBuild(%q) = %d, want %d", k, got, i)
		}
	}
	if got := c.Len(); got != 3 {
		t.Fatalf("写入 3 个键后 Len = %d, want 3", got)
	}
	// 重复命中同一键不得增加计数
	if got := c.GetOrBuild("k1", func() int { return 999 }); got != 1 {
		t.Fatalf("命中已有键应返回原值 1, got %d", got)
	}
	if got := c.Len(); got != 3 {
		t.Fatalf("命中后 Len = %d, want 3", got)
	}
	// 第 4 个键触发整表淘汰，仅新键保留
	if got := c.GetOrBuild("k4", func() int { return 4 }); got != 4 {
		t.Fatalf("GetOrBuild(k4) = %d, want 4", got)
	}
	if got := c.Len(); got != 1 {
		t.Fatalf("淘汰后 Len = %d, want 1", got)
	}
	if _, ok := c.Load("k1"); ok {
		t.Error("淘汰后旧键 k1 不应再命中")
	}
	if v, ok := c.Load("k4"); !ok || v != 4 {
		t.Errorf("淘汰后新键 k4 应命中 4, got (%d, %v)", v, ok)
	}
}

// TestCache_DeleteAndRebuild 验证 Delete 维护计数且删除后 GetOrBuild 可重新构建。
func TestCache_DeleteAndRebuild(t *testing.T) {
	c := New[string, int](2)
	c.GetOrBuild("a", func() int { return 1 })
	c.GetOrBuild("b", func() int { return 2 })
	c.Delete("a")
	if got := c.Len(); got != 1 {
		t.Fatalf("Delete 后 Len = %d, want 1", got)
	}
	if _, ok := c.Load("a"); ok {
		t.Error("Delete 后键 a 不应命中")
	}
	if got := c.GetOrBuild("a", func() int { return 10 }); got != 10 {
		t.Fatalf("重新构建 a = %d, want 10", got)
	}
	if got := c.Len(); got != 2 {
		t.Fatalf("重新构建后 Len = %d, want 2", got)
	}
}

// TestCache_ConcurrentAccess 验证并发 GetOrBuild/Load/Delete 无数据竞争且条目数不超上限。
func TestCache_ConcurrentAccess(t *testing.T) {
	const max = 16
	c := New[int, int](max)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				k := (n + j) % 32
				c.GetOrBuild(k, func() int { return k * 10 })
				c.Load(k)
				if j%7 == 0 {
					c.Delete(k)
				}
			}
		}(i)
	}
	wg.Wait()
	if got := c.Len(); got > max {
		t.Fatalf("并发访问后 Len = %d, 超过上限 %d", got, max)
	}
}

// TestCache_NonPositiveMax 验证非正上限退化为 1，避免零值上限导致无界增长。
func TestCache_NonPositiveMax(t *testing.T) {
	for _, max := range []int{0, -1} {
		c := New[int, int](max)
		c.GetOrBuild(1, func() int { return 1 })
		c.GetOrBuild(2, func() int { return 2 })
		if got := c.Len(); got != 1 {
			t.Errorf("New(%d) 后 Len = %d, want 1", max, got)
		}
	}
}
