package zctask

import (
	"errors"
	"sync"
)

// handlerRegistry 只负责注册表与原型 Decode 分发；注册期状态裁决交给 lifecycle.go，
// 执行边界交给 executor.go。稳态下只读，用 RWMutex 保证 -race 下无竞争。
type handlerRegistry struct {
	mu sync.RWMutex
	m  map[string]TaskHandler
}

func newHandlerRegistry() *handlerRegistry {
	return &handlerRegistry{m: make(map[string]TaskHandler)}
}

// Handle 注册处理器：必须在 Run 之前调用；重复注册、空 Pattern、nil 返回 error。
// 注册期 Pattern() 的 panic 属调用方代码错误，不捕获、直接暴露；接口 nil 显式拒绝，
// typed nil 不反射判空（见 docs/usage.md「任务契约」）。
func (q *Queue) Handle(task TaskHandler) error {
	if task == nil {
		return errors.New("zctask: 任务处理器为 nil")
	}
	pattern := task.Pattern()
	if pattern == "" {
		return errors.New("zctask: 任务 Pattern 为空")
	}
	return q.life.withRegistration(func() error {
		q.handlers.mu.Lock()
		defer q.handlers.mu.Unlock()
		if _, exists := q.handlers.m[pattern]; exists {
			return errors.New("zctask: 任务 Pattern 重复注册: " + pattern)
		}
		q.handlers.m[pattern] = task
		return nil
	})
}

func (r *handlerRegistry) lookup(pattern string) (TaskHandler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.m[pattern]
	return h, ok
}

func (r *handlerRegistry) empty() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.m) == 0
}
