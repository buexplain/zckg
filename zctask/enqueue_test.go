package zctask

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type stubTask struct {
	pattern string
	payload []byte
	err     error
}

func (s *stubTask) Pattern() string         { return s.pattern }
func (s *stubTask) Encode() ([]byte, error) { return s.payload, s.err }

func TestEnqueueValidationBeforeRedis(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	ctx := context.Background()
	encodeErr := errors.New("encode boom")

	cases := []struct {
		name string
		task Task
		opts []EnqueueOption
		want string
	}{
		{"nil task", nil, nil, "任务为 nil"},
		{"空 Pattern", &stubTask{pattern: ""}, nil, "Pattern 为空"},
		{"Encode 失败", &stubTask{pattern: "p", err: encodeErr}, nil, "Encode 失败"},
		{"负延迟", &stubTask{pattern: "p", payload: []byte("x")}, []EnqueueOption{WithDelay(-time.Second)}, "延迟时长非法"},
		{"非法次数", &stubTask{pattern: "p", payload: []byte("x")}, []EnqueueOption{WithMaxAttempts(0)}, "最大尝试次数非法"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := fs.count("enqueue")
			id, err := q.Enqueue(ctx, tc.task, tc.opts...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望错误含 %q，实际 %v", tc.want, err)
			}
			if id != "" {
				t.Fatalf("失败不应返回 TaskID，实际 %s", id)
			}
			if fs.count("enqueue") != before {
				t.Fatal("校验失败时不应写 Redis")
			}
		})
	}
}

func TestEnqueuePayloadSoftLimit(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	orig := maxPayloadBytes
	maxPayloadBytes = 8
	defer func() { maxPayloadBytes = orig }()

	if _, err := q.Enqueue(context.Background(), &stubTask{pattern: "p", payload: bytes.Repeat([]byte("x"), 9)}); err == nil ||
		!strings.Contains(err.Error(), "软上限") {
		t.Fatalf("超过软上限应在写 Redis 前拒绝，实际 %v", err)
	}
	if fs.count("enqueue") != 0 {
		t.Fatal("payload 超限时不应产生任何 key 写入")
	}
	id, err := q.Enqueue(context.Background(), &stubTask{pattern: "p", payload: []byte("12345678")})
	if err != nil || id == "" {
		t.Fatalf("等于上限应允许: %s %v", id, err)
	}
}

func TestEnqueueArgsAndOptions(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t, WithDefaultMaxAttempts(7))
	payload := []byte{0, 1, 2, 0xff}
	id, err := q.Enqueue(context.Background(), &stubTask{pattern: "send:email", payload: payload},
		WithDelay(1500*time.Millisecond), WithMaxAttempts(4))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	args := fs.lastArgs("enqueue")
	if len(args) != 5 || args[0] != id || args[1] != "send:email" ||
		!bytes.Equal(args[2].([]byte), payload) || args[3] != int64(1500) || args[4] != 4 {
		t.Fatalf("ARGV 契约不符: %v", args)
	}
	// 未传 WithMaxAttempts 时沿用队列默认值。
	if _, err := q.Enqueue(context.Background(), &stubTask{pattern: "p", payload: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if got := fs.lastArgs("enqueue")[4]; got != 7 {
		t.Fatalf("应沿用默认 maxAttempts=7，实际 %v", got)
	}
}

func TestEnqueueRedisIntegration(t *testing.T) {
	client := newTestRedis(t)
	q := newTestQueue(t, client)
	ctx := context.Background()

	id, err := q.Enqueue(ctx, &stubTask{pattern: "send:email", payload: []byte("raw\x00bytes")})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if id == "" {
		t.Fatal("应返回非空 TaskID")
	}
	fields := hfields(t, client, q, string(id))
	if fields[0] != "send:email" || fields[1] != "raw\x00bytes" || fields[2] != "0" ||
		fields[3] != "3" || fields[5] == nil {
		t.Fatalf("入队字段不符合固定 9 字段契约: %v", fields)
	}
	// reserve 的首项 id 必须等于 Enqueue 的 TaskID。
	task, err := q.scripts.reserve(ctx, "tok-enqueue", 30000)
	if err != nil || task == nil || task.id != id {
		t.Fatalf("reserve 应回传同一 id: %+v %v", task, err)
	}
	if !bytes.Equal(task.payload, []byte("raw\x00bytes")) {
		t.Fatalf("payload 原始字节被改写: %v", task.payload)
	}
	if task.attempt != 1 || task.maxAttempts != 3 {
		t.Fatalf("attempt 应在 reserve 加 1: %+v", task)
	}
	if ok, err := q.scripts.ack(ctx, id, "tok-enqueue"); err != nil || !ok {
		t.Fatalf("ack: %v %v", ok, err)
	}
	assertNoFieldResidue(t, client, q, string(id))
	assertInvariants(t, client, q.keys)
}

// TestEnqueueMetrics 验证成功、Encode 失败与存储失败三条路径的 EventEnqueue 计数与 label。
func TestEnqueueMetrics(t *testing.T) {
	q, fs, _, _ := newTestQueueWithSeams(t)
	m := newFakeMetrics()
	q.metrics = m
	ctx := context.Background()

	if _, err := q.Enqueue(ctx, &stubTask{pattern: "p:ok", payload: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(ctx, &stubTask{pattern: "p:bad", err: errors.New("encode boom")}); err == nil {
		t.Fatal("Encode 失败应返回 error")
	}
	fs.enqueueFn = func() error { return errors.New("redis down") }
	if _, err := q.Enqueue(ctx, &stubTask{pattern: "p:down", payload: []byte("x")}); err == nil {
		t.Fatal("存储失败应返回 error")
	}

	evs := m.list()
	if len(evs) != 3 {
		t.Fatalf("应发出 3 条事件，实际 %d", len(evs))
	}
	for _, e := range evs {
		if e.Name != EventEnqueue || e.Count != 1 || e.Labels[LabelQueue] != q.keyPrefix {
			t.Fatalf("EventEnqueue 公共字段不符: %+v", e)
		}
	}
	if evs[0].Labels[LabelPattern] != "p:ok" || evs[0].Labels[LabelOutcome] != OutcomeOK {
		t.Fatalf("成功事件不符: %+v", evs[0])
	}
	if evs[1].Labels[LabelPattern] != "p:bad" || evs[1].Labels[LabelOutcome] != OutcomeError {
		t.Fatalf("Encode 失败事件不符: %+v", evs[1])
	}
	if evs[2].Labels[LabelPattern] != "p:down" || evs[2].Labels[LabelOutcome] != OutcomeError {
		t.Fatalf("存储失败事件不符: %+v", evs[2])
	}

	// 前置校验失败（任务 nil / Pattern 为空）发生在读取 Pattern 之前：
	// EventEnqueue 只带 queue 与 outcome，不携带 LabelPattern（与 usage.md 事件表一致）。
	if _, err := q.Enqueue(ctx, nil); err == nil {
		t.Fatal("任务为 nil 应返回 error")
	}
	if _, err := q.Enqueue(ctx, &stubTask{pattern: ""}); err == nil {
		t.Fatal("Pattern 为空应返回 error")
	}
	evs = m.list()[len(evs):]
	if len(evs) != 2 {
		t.Fatalf("前置校验失败应发出 2 条事件，实际 %d", len(evs))
	}
	for _, e := range evs {
		if e.Name != EventEnqueue || e.Count != 1 || e.Labels[LabelQueue] != q.keyPrefix ||
			e.Labels[LabelOutcome] != OutcomeError || len(e.Labels) != 2 {
			t.Fatalf("前置校验失败事件应仅含 queue 与 outcome、无 LabelPattern: %+v", e)
		}
	}
}
