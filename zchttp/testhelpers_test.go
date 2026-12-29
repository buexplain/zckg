// 跨测试文件共享的请求/响应类型、请求执行与 panic 断言辅助。
package zchttp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type engineReq struct {
	Name string `json:"name"`
}

type engineRes struct {
	Message string `json:"message"`
}

type helloReq struct {
	Name string `json:"name"`
}

type helloRes struct {
	Message string `json:"message"`
}

func hello(_ context.Context, req helloReq) (helloRes, error) {
	return helloRes{Message: "Hello, " + req.Name}, nil
}

// paramReq 覆盖参数路由测试所需的各类字段
type paramReq struct {
	PostID    int    `json:"post_id"`
	CommentID int64  `json:"comment_id"`
	ID        string `json:"id"`
	X         string `json:"x"`
	Y         string `json:"y"`
}

type paramRes struct {
	Echo string `json:"echo"`
}

func paramEcho(_ context.Context, req paramReq) (paramRes, error) {
	return paramRes{Echo: fmt.Sprintf("post=%d comment=%d id=%s x=%s", req.PostID, req.CommentID, req.ID, req.X)}, nil
}

// decodeData 从统一响应结构 {data,code,message} 中解析 data 字段到 v
func decodeData(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if err := json.Unmarshal(env.Data, v); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
}

// selfPtr 病态自引用指针类型：Elem() 返回自身，无限解引用
type selfPtr *selfPtr

// e2ePathParamReq 覆盖必选 int 参数与短路由保留 default 的字段
type e2ePathParamReq struct {
	PostID    int `json:"post_id"`
	CommentID int `json:"comment_id" default:"99"`
}

type e2ePathParamRes struct {
	PostID    int `json:"post_id"`
	CommentID int `json:"comment_id"`
}

func e2ePathParamHandler(_ context.Context, req e2ePathParamReq) (e2ePathParamRes, error) {
	return e2ePathParamRes{PostID: req.PostID, CommentID: req.CommentID}, nil
}

// registerE2EPathParamRoutes 用显式短路由 + 完整路由替代已移除的 {name?} 语法。
func registerE2EPathParamRoutes(router *Router) {
	router.GET("/posts/{post_id}/comments", e2ePathParamHandler)
	router.GET("/posts/{post_id}/comments/{comment_id}", e2ePathParamHandler)
}

type catchAllE2EReq struct {
	Rest string `json:"rest" default:"none"`
}

type catchAllE2ERes struct {
	Rest string `json:"rest"`
}

func catchAllE2EHandler(_ context.Context, req catchAllE2EReq) (catchAllE2ERes, error) {
	return catchAllE2ERes{Rest: req.Rest}, nil
}

type oaJSONNameNested struct {
	V string `form:"v" json:"value"`
}

type oaJSONNameBase struct {
	Inner string `json:"inner" default:"x"`
}

// oaJSONNameReq 汇集 form 名与 json 名分歧的各种写法：双标签、json:"-"、json:"-,"、仅 form 标签、
// 空 json 名、非法 json 名、form:"-"、带 json 名的嵌入。
type oaJSONNameReq struct {
	Q              string `form:"q" json:"keyword" nonzero:"true"`
	H              string `form:"h" json:"-"`
	Dash           string `json:"-,"`
	Plain          string `form:"p"`
	Opt            string `json:",omitempty"`
	Bad            string `json:"a'b"`
	Hidden         string `form:"-" json:"hidden"`
	oaJSONNameBase `json:"base"`
	Nested         oaJSONNameNested `json:"nested"`
}

type oaJSONNameRes struct {
	Q, H, Dash, Plain, Hidden, Inner, Nested string
}

func oaJSONNamePost(_ context.Context, req oaJSONNameReq) (oaJSONNameRes, error) {
	return oaJSONNameRes{Q: req.Q, H: req.H, Dash: req.Dash, Plain: req.Plain, Hidden: req.Hidden,
		Inner: req.Inner, Nested: req.Nested.V}, nil
}

type testReq struct {
	Name string `json:"name"`
}

// defaultReq 通过 default 标签为字段设置默认值
type defaultReq struct {
	Keyword  string   `json:"keyword" default:"all"`
	Page     int      `json:"page" default:"1"`
	PageSize int      `json:"page_size" default:"20"`
	Sort     string   `json:"sort" default:"created_at"`
	Tags     []string `json:"tags" default:"a,b,c"`
}

type defaultRes struct {
	Keyword  string   `json:"keyword"`
	Page     int      `json:"page"`
	PageSize int      `json:"page_size"`
	Sort     string   `json:"sort"`
	Tags     []string `json:"tags"`
}

func defaultHandler(_ context.Context, req defaultReq) (defaultRes, error) {
	return defaultRes{
		Keyword:  req.Keyword,
		Page:     req.Page,
		PageSize: req.PageSize,
		Sort:     req.Sort,
		Tags:     req.Tags,
	}, nil
}

// serveJSONOn 在已构造好的 Handler 上执行一次请求并返回响应记录器：
// body 非空时以 JSON 请求发送（Content-Type: application/json），body 为空时不带请求体。
// 不介入引擎构造，供需要对同一 engine 连续发起多次请求的场景使用；不解码响应。
func serveJSONOn(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// serveRequest 以指定 Router 构造引擎并执行一次请求，返回响应记录器。
// body 非空时按 JSON 请求发送；不解码响应，状态码与响应体断言由调用方完成。
func serveRequest(t *testing.T, router *Router, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	engine := NewEngine()
	engine.Router = router
	return serveJSONOn(t, engine, method, target, body)
}

// expectPanicContains 断言 fn 触发 panic，且 panic 消息包含所有 want 子串
func expectPanicContains(t *testing.T, want []string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic containing %v, got none", want)
		}
		msg := fmt.Sprintf("%v", r)
		for _, w := range want {
			if !strings.Contains(msg, w) {
				t.Fatalf("panic message should contain %q, got: %s", w, msg)
			}
		}
	}()
	fn()
}

// assertTerminatesWith 在独立 goroutine 中执行 fn 并返回其结果，用于锁死自引用/环类型
// 在深度上限与防环机制下不会死循环；panic 被显式转为失败而非吞掉，断言统一在主测试
// goroutine 完成（避免子 goroutine 调用 t.Fatal 导致 Goexit 后永远等不到结果）。
// 超时取 10s 以免 CI 高负载假阳性；Go 无法强杀 goroutine，真实死循环时残留协程
// 仅发生在用例已判定失败的分支。
func assertTerminatesWith[T any](t *testing.T, name string, fn func() T) T {
	t.Helper()
	type outcome struct {
		val      T
		panicVal any
	}
	ch := make(chan outcome, 1)
	go func() {
		var o outcome
		defer func() {
			if p := recover(); p != nil {
				o.panicVal = p
			}
			ch <- o
		}()
		o.val = fn()
	}()
	select {
	case got := <-ch:
		if got.panicVal != nil {
			t.Fatalf("%s panicked: %v", name, got.panicVal)
		}
		return got.val
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not terminate within 10s (possible infinite recursion/loop)", name)
	}
	var zero T
	return zero
}
