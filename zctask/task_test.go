package zctask

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestPermanent(t *testing.T) {
	if Permanent(nil) != nil {
		t.Fatal("Permanent(nil) 应返回 nil")
	}
	base := errors.New("原始原因")
	err := Permanent(base)
	if !errors.Is(err, ErrPermanent) || !errors.Is(err, base) {
		t.Fatal("Permanent 错误链应同时保留原错误与哨兵")
	}
	if !strings.Contains(err.Error(), "原始原因") {
		t.Fatalf("错误文本丢失原因: %v", err)
	}
}

func TestEncodeDecodeJSON(t *testing.T) {
	payload, err := EncodeJSON(map[string]any{"email": "a@example.com"})
	if err != nil {
		t.Fatalf("EncodeJSON: %v", err)
	}
	h, err := DecodeJSON[jsonTask](payload)
	if err != nil {
		t.Fatalf("DecodeJSON: %v", err)
	}
	v, ok := h.(*jsonTask)
	if !ok || v.Email != "a@example.com" {
		t.Fatalf("应返回新的 *jsonTask 实例: %#v", h)
	}
	_, err = DecodeJSON[jsonTask]([]byte("{invalid"))
	if err == nil || !errors.Is(err, ErrPermanent) {
		t.Fatalf("解码失败应自动包装 Permanent，实际 %v", err)
	}
}

func TestJSONHelperSemantics(t *testing.T) {
	// 与 encoding/json 一致：null 不额外拒绝、[]byte base64、RawMessage 原样透传。
	h, err := DecodeJSON[jsonTask]([]byte("null"))
	if err != nil || h == nil {
		t.Fatalf("null 应按 json 语义成功: %v", err)
	}
	b, err := EncodeJSON([]byte{1, 2, 3})
	if err != nil || string(b) != `"AQID"` {
		t.Fatalf("[]byte 应 base64 编码: %s %v", b, err)
	}
	raw := json.RawMessage(`{"a":1}`)
	b, err = EncodeJSON(raw)
	if err != nil || string(b) != `{"a":1}` {
		t.Fatalf("RawMessage 应原样透传: %s %v", b, err)
	}
	if _, err := EncodeJSON(math.NaN()); err == nil {
		t.Fatal("不可 JSON 编码值应返回 error")
	}
}

func TestMsTime(t *testing.T) {
	got := msTime(1767225600000)
	if got.Location() != time.UTC || got.UnixMilli() != 1767225600000 {
		t.Fatalf("msTime 应换算为 UTC: %v", got)
	}
}

// jsonTask 供 helper 测试使用，*jsonTask 实现 TaskHandler。
type jsonTask struct {
	Email string `json:"email"`
}

func (*jsonTask) Pattern() string { return "test:json" }
func (*jsonTask) Decode(payload []byte) (TaskHandler, error) {
	return DecodeJSON[jsonTask](payload)
}
func (*jsonTask) Handle(context.Context, TaskInfo) error { return nil }
