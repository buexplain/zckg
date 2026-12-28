package zctask

import (
	"context"
	"strings"
	"sync"
	"testing"
)

type stubHandler struct {
	pattern string
	decode  func([]byte) (TaskHandler, error)
	handle  func(context.Context, TaskInfo) error
}

func (h *stubHandler) Pattern() string { return h.pattern }
func (h *stubHandler) Decode(payload []byte) (TaskHandler, error) {
	if h.decode != nil {
		return h.decode(payload)
	}
	return h, nil
}
func (h *stubHandler) Handle(ctx context.Context, info TaskInfo) error {
	if h.handle != nil {
		return h.handle(ctx, info)
	}
	return nil
}

func TestHandleValidation(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	if err := q.Handle(nil); err == nil || !strings.Contains(err.Error(), "nil") {
		t.Fatalf("nil 处理器应报错，实际 %v", err)
	}
	if err := q.Handle(&stubHandler{pattern: ""}); err == nil || !strings.Contains(err.Error(), "Pattern 为空") {
		t.Fatalf("空 Pattern 应报错，实际 %v", err)
	}
	h := &stubHandler{pattern: "send:email"}
	if err := q.Handle(h); err != nil {
		t.Fatalf("首次注册: %v", err)
	}
	if err := q.Handle(h); err == nil || !strings.Contains(err.Error(), "重复注册") {
		t.Fatalf("重复注册应报错，实际 %v", err)
	}
	got, ok := q.handlers.lookup("send:email")
	if !ok || got != h {
		t.Fatal("注册表应可查到原型")
	}
	if _, ok := q.handlers.lookup("unknown"); ok {
		t.Fatal("未注册 Pattern 不应命中")
	}
}

func TestHandleAfterRunRejected(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	if err := q.life.beginRun(); err != nil {
		t.Fatal(err)
	}
	if err := q.Handle(&stubHandler{pattern: "p"}); err == nil || !strings.Contains(err.Error(), "Run 已启动") {
		t.Fatalf("Run 启动后注册应报错，实际 %v", err)
	}
}

func TestHandleConcurrentRegistrationRace(t *testing.T) {
	q, _, _, _ := newTestQueueWithSeams(t)
	var wg sync.WaitGroup
	ok := make(chan int, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := q.Handle(&stubHandler{pattern: "same:pattern"}); err == nil {
				ok <- 1
			}
		}()
	}
	wg.Wait()
	close(ok)
	n := 0
	for range ok {
		n++
	}
	if n != 1 {
		t.Fatalf("并发重复注册应恰好成功 1 次，实际 %d", n)
	}
}
