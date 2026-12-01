package zchttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// TestDefaultResponseJSON 验证默认响应回调输出 JSON
func TestDefaultResponseJSON(t *testing.T) {
	router := NewRouter()
	router.GET("/hello", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{Message: "hi " + req.Name}, nil
	})

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/hello?name=bob", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected json content-type, got %q", ct)
	}
	var out struct {
		Data    engineRes `json:"data"`
		Code    int       `json:"code"`
		Message string    `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Code != 0 || out.Message != "success" {
		t.Fatalf("expected code=0 message=success, got code=%d message=%q", out.Code, out.Message)
	}
	if out.Data.Message != "hi bob" {
		t.Fatalf("unexpected message: %s", out.Data.Message)
	}
}

// TestDefaultResponseSkipWhenWritten 验证 handler 已写入响应（如文件）时默认回调跳过 JSON
func TestDefaultResponseSkipWhenWritten(t *testing.T) {
	// handler 内通过 middleware 无关的方式直接写响应：这里用一个中间件在 next 前写文件内容
	router := NewRouter()
	router.Use(func(_ context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		// 模拟文件/自定义响应：设置头并写入 body
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Disposition", `attachment; filename="a.txt"`)
		_, _ = w.Write([]byte("file-content"))
		return next(w, r)
	})
	router.GET("/download", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{Message: "should-be-ignored"}, nil
	})

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/download", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("content-type should stay text/plain, got %q", ct)
	}
	if body := rec.Body.String(); body != "file-content" {
		t.Fatalf("body should be file-content (json skipped), got %q", body)
	}
}

// TestDefaultErrorHandler 验证默认错误回调返回 500 与统一 JSON 结构；
// m4：客户端仅收到通用 "internal server error"，内部错误详情不得泄漏
func TestDefaultErrorHandler(t *testing.T) {
	router := NewRouter()
	router.GET("/err", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{}, fmt.Errorf("sensitive db password=secret123")
	})

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/err", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected json content-type, got %q", ct)
	}
	var out struct {
		Data    any    `json:"data"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Code != http.StatusInternalServerError || out.Message != "internal server error" {
		t.Fatalf("unexpected json error: code=%d message=%q", out.Code, out.Message)
	}
	if strings.Contains(rec.Body.String(), "secret123") {
		t.Fatal("internal error detail leaked to client")
	}
}

// TestHandlerErrorReturns500 验证 handler 返回普通 error → OnError（500）
func TestHandlerErrorReturns500(t *testing.T) {
	router := NewRouter()
	router.GET("/fail", plainErrRouteHandler)
	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/fail", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 for handler error, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// TestDefaultErrorHandlerHtml 验证 Accept 包含 text/html 时错误回调返回 HTML；
// m4：HTML 分支同样脱敏，不包含内部错误详情
func TestDefaultErrorHandlerHtml(t *testing.T) {
	router := NewRouter()
	router.GET("/err", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{}, fmt.Errorf("boom")
	})

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/err", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("expected html content-type, got %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "internal server error") || !strings.Contains(body, "<h1>") {
		t.Fatalf("unexpected html body: %q", body)
	}
	if strings.Contains(body, "boom") {
		t.Fatalf("internal error detail leaked in html body: %q", body)
	}
}

// TestDefaultNotFoundJSON 验证未命中路由默认返回 404 与统一 JSON 结构
func TestDefaultNotFoundJSON(t *testing.T) {
	engine := NewEngine()

	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("expected json content-type, got %q", ct)
	}
	var out struct {
		Data    any    `json:"data"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Code != http.StatusNotFound || out.Message != "not found" {
		t.Fatalf("unexpected json: code=%d message=%q", out.Code, out.Message)
	}
}

// TestDefaultNotFoundHtml 验证 Accept 包含 text/html 时未命中路由返回 HTML
func TestDefaultNotFoundHtml(t *testing.T) {
	engine := NewEngine()

	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("expected html content-type, got %q", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "404") || !strings.Contains(body, "/missing") {
		t.Fatalf("unexpected html body: %q", body)
	}
}

// TestWantHtml 验证 Accept 头判定
func TestWantHtml(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"text/html,application/xhtml+xml", true},
		{"text/plain", true},
		{"application/json", false},
		{"", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.accept != "" {
			r.Header.Set("Accept", c.accept)
		}
		if got := WantHtml(r); got != c.want {
			t.Fatalf("WantHtml(%q)=%v, want %v", c.accept, got, c.want)
		}
	}
}

// TestCustomResponseAndErrorHandler 验证自定义响应/错误回调生效
func TestCustomResponseAndErrorHandler(t *testing.T) {
	router := NewRouter()
	router.GET("/ok", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{Message: "x"}, nil
	})
	router.GET("/bad", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{}, fmt.Errorf("bad")
	})

	engine := NewEngine()
	engine.Router = router
	engine.OnResponse = func(w http.ResponseWriter, r *http.Request, res any) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("custom-ok"))
	}
	engine.OnError = func(w http.ResponseWriter, r *http.Request, err error) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("custom-err:" + err.Error()))
	}

	// 成功路径
	recOK := httptest.NewRecorder()
	engine.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if recOK.Code != http.StatusCreated || recOK.Body.String() != "custom-ok" {
		t.Fatalf("custom response failed: code=%d body=%q", recOK.Code, recOK.Body.String())
	}

	// 错误路径
	recBad := httptest.NewRecorder()
	engine.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/bad", nil))
	if recBad.Code != http.StatusBadRequest || recBad.Body.String() != "custom-err:bad" {
		t.Fatalf("custom error failed: code=%d body=%q", recBad.Code, recBad.Body.String())
	}
}

// ======== 覆盖率补充测试 ========

// TestDefaultPanicHandler_JSON 验证 handler panic 时返回 500 JSON 响应
func TestDefaultPanicHandler_JSON(t *testing.T) {
	router := NewRouter()
	router.GET("/boom", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic("something went wrong")
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	// 响应体不应包含 panic 信息（安全：不向客户端泄露内部堆栈），仅包含通用错误消息
	body := rec.Body.String()
	if !strings.Contains(body, "internal server error") {
		t.Fatalf("response body should contain 'internal server error', got: %s", body)
	}
	if strings.Contains(body, "something went wrong") {
		t.Fatalf("response body should NOT contain panic message for security, got: %s", body)
	}
}

// TestDefaultPanicHandler_HTML 验证 panic 时请求 Accept: text/html 返回 HTML
func TestDefaultPanicHandler_HTML(t *testing.T) {
	router := NewRouter()
	router.GET("/boom", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic("html panic")
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	req.Header.Set("Accept", "text/html")
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content-type = %q, want text/html; charset=utf-8", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "500 Internal Server Error") {
		t.Fatalf("response should contain HTML 500 heading, got: %s", body)
	}
	// 安全：响应不应包含 panic 消息
	if strings.Contains(body, "html panic") {
		t.Fatalf("response should NOT contain panic message for security, got: %s", body)
	}
	if !strings.Contains(body, "internal server error") {
		t.Fatalf("response should contain 'internal server error', got: %s", body)
	}
}

// TestDefaultPanicHandler_SkipWhenWritten 验证 panic 时响应已写入则不再写入
func TestDefaultPanicHandler_SkipWhenWritten(t *testing.T) {
	router := NewRouter()
	router.GET("/boom", func(ctx context.Context, _ engineReq) (engineRes, error) {
		w, _ := ResponseWriterFromContext(ctx)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("partial"))
		panic("after write")
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/boom", nil)
	engine.ServeHTTP(rec, req)

	// 不应覆盖已写入的内容
	if body := rec.Body.String(); body != "partial" {
		t.Fatalf("body = %q, want 'partial' (panic handler should skip)", body)
	}
}

// TestDefaultValidationErrorHandler_HTML 验证校验失败 + Accept: text/html 时返回 HTML 400
func TestDefaultValidationErrorHandler_HTML(t *testing.T) {
	type valReq struct {
		Email string `json:"email" nonzero:"true"`
	}
	type valRes struct {
		OK bool `json:"ok"`
	}

	router := NewRouter()
	router.POST("/val", func(_ context.Context, _ valReq) (valRes, error) {
		return valRes{OK: true}, nil
	})

	engine := NewEngine()
	engine.Router = router

	// 发送空 JSON body，email 为空 → nonzero 校验失败
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/val", strings.NewReader(`{}`))
	req.Header.Set("Accept", "text/html")
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content-type = %q, want text/html; charset=utf-8", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "400 Bad Request") {
		t.Fatalf("response should contain HTML 400 heading, got: %s", body)
	}
}

// TestDefaultValidationErrorHandler_SkipWhenWritten 验证校验失败但响应已写入时跳过
func TestDefaultValidationErrorHandler_SkipWhenWritten(t *testing.T) {
	type valReq struct {
		Email string `json:"email" nonzero:"true"`
	}
	type valRes struct {
		OK bool `json:"ok"`
	}

	router := NewRouter()
	// 中间件提前写入响应
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("early"))
		return next(w, r)
	})
	router.POST("/val", func(_ context.Context, _ valReq) (valRes, error) {
		return valRes{OK: true}, nil
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/val", strings.NewReader(`{}`))
	engine.ServeHTTP(rec, req)

	// 响应应保持中间件写入的内容
	if body := rec.Body.String(); body != "early" {
		t.Fatalf("body = %q, want 'early'", body)
	}
}

// ======== 路由参数 e2e ========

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

// TestPathParamE2E_BindShortAndFullRoutes 验证显式短路由与完整路由：完整路由绑定两个参数，
// 短路由省略 comment_id 并保留 default；末尾斜杠归一化后命中短路由。
func TestPathParamE2E_BindShortAndFullRoutes(t *testing.T) {
	router := NewRouter()
	registerE2EPathParamRoutes(router)

	engine := NewEngine()
	engine.Router = router

	cases := []struct {
		path      string
		wantPost  int
		wantReply int
	}{
		{"/posts/1/comments/5", 1, 5},   // 完整路由提供两个参数
		{"/posts/1/comments", 1, 99},    // 短路由省略 comment_id，保留 default
		{"/posts/42/comments/", 42, 99}, // 末尾斜杠归一化后命中短路由
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", c.path, rec.Code)
		}
		var res e2ePathParamRes
		decodeData(t, rec, &res)
		if res.PostID != c.wantPost || res.CommentID != c.wantReply {
			t.Fatalf("GET %s = %+v, want post=%d comment=%d", c.path, res, c.wantPost, c.wantReply)
		}
	}
}

// TestPathParamE2E_InvalidValue400 验证必选参数类型转换失败返回 400（BindingError 通道）
func TestPathParamE2E_InvalidValue400(t *testing.T) {
	router := NewRouter()
	registerE2EPathParamRoutes(router)

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/posts/abc/comments", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid int param, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "invalid path parameter value") {
		t.Fatalf("response should contain binding error detail, got: %s", rec.Body.String())
	}
}

// TestPathParamE2E_NoMatch404 验证参数段数不匹配时返回 404
func TestPathParamE2E_NoMatch404(t *testing.T) {
	router := NewRouter()
	registerE2EPathParamRoutes(router)

	engine := NewEngine()
	engine.Router = router

	for _, path := range []string{"/posts", "/posts/1/extra/deep"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s expected 404, got %d", path, rec.Code)
		}
	}
}

// TestPathParamE2E_OverridesQuery 验证路径参数覆盖同名 query 参数
func TestPathParamE2E_OverridesQuery(t *testing.T) {
	router := NewRouter()
	registerE2EPathParamRoutes(router)

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/posts/7/comments/5?post_id=999&comment_id=888", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res e2ePathParamRes
	decodeData(t, rec, &res)
	if res.PostID != 7 || res.CommentID != 5 {
		t.Fatalf("path param should override query: got %+v, want post=7 comment=5", res)
	}
}

// TestPathParamE2E_WithBody 验证 POST 请求体与路径参数同时绑定
type e2eBodyParamReq struct {
	PostID int    `json:"post_id"`
	Body   string `json:"body"`
}
type e2eBodyParamRes struct {
	PostID int    `json:"post_id"`
	Body   string `json:"body"`
}

func TestPathParamE2E_WithBody(t *testing.T) {
	router := NewRouter()
	router.POST("/posts/{post_id}/comments", func(_ context.Context, req e2eBodyParamReq) (e2eBodyParamRes, error) {
		return e2eBodyParamRes{PostID: req.PostID, Body: req.Body}, nil
	})

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodPost, "/posts/3/comments", strings.NewReader(`{"body":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res e2eBodyParamRes
	decodeData(t, rec, &res)
	if res.PostID != 3 || res.Body != "hi" {
		t.Fatalf("got %+v, want post=3 body=hi", res)
	}
}

// TestPathParamE2E_GroupPrefix 验证分组前缀与参数路由组合
func TestPathParamE2E_GroupPrefix(t *testing.T) {
	router := NewRouter()
	api := router.Group("/api")
	api.GET("/items/{post_id}", e2ePathParamHandler)

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/api/items/8", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	var res e2ePathParamRes
	decodeData(t, rec, &res)
	if res.PostID != 8 {
		t.Fatalf("post_id = %d, want 8", res.PostID)
	}
}

// TestPathParamE2E_StaticRoutePreferred 验证较短静态路由优先于同位置的必选参数路由。
func TestPathParamE2E_StaticRoutePreferred(t *testing.T) {
	router := NewRouter()
	router.GET("/user", func(_ context.Context, _ helloReq) (helloRes, error) {
		return helloRes{Message: "static"}, nil
	})
	router.GET("/user/{name}", hello)

	engine := NewEngine()
	engine.Router = router

	// /user 命中静态路由
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/user", nil))
	var res helloRes
	decodeData(t, rec, &res)
	if res.Message != "static" {
		t.Fatalf("message = %q, want 'static' (static route preferred)", res.Message)
	}

	// /user/x 命中参数路由
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/user/x", nil))
	decodeData(t, rec, &res)
	if res.Message != "Hello, x" {
		t.Fatalf("message = %q, want 'Hello, x'", res.Message)
	}
}

// ======== Default*Handler 编码失败分支与 Run ========

// failingWriter 的 Write 永远失败，用于触发各 Default*Handler 的 json 编码失败分支
type failingWriter struct {
	header http.Header
	code   int
}

func (w *failingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }
func (w *failingWriter) WriteHeader(code int)      { w.code = code }

// TestDefaultResponseHandler_WriteFailOnlyLogs 验证编码成功但写入失败（如客户端断开）时只记录日志：
// 不在已提交的正文之后再调用 WriteHeader(500) 或追加纯文本
func TestDefaultResponseHandler_WriteFailOnlyLogs(t *testing.T) {
	w := &failingWriter{}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultResponseHandler(w, req, helloRes{Message: "hi"})
	if w.code != 0 {
		t.Fatalf("WriteHeader called with %d after write failure, want no call", w.code)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
}

// TestDefaultResponseHandler_EncodeFail 验证 res 无法编码为 JSON（含 func 字段）时：
// 不输出任何 JSON 片段，状态 500，Content-Type 改为 text/plain; charset=utf-8，正文为通用消息
func TestDefaultResponseHandler_EncodeFail(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultResponseHandler(rec, req, struct{ F func() }{F: func() {}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want text/plain; charset=utf-8", got)
	}
	if got := rec.Body.String(); got != "internal server error" {
		t.Fatalf("body = %q, want %q", got, "internal server error")
	}
}

// TestEncodeJSON_EncodeErrorWritesNothing 验证 encodeJSON 编码失败时返回可被 errors.Is(errJSONEncode)
// 识别的错误且不向 w 写入任何字节；写入失败则不带该标记
func TestEncodeJSON_EncodeErrorWritesNothing(t *testing.T) {
	var out bytes.Buffer
	err := encodeJSON(&out, map[string]any{"f": func() {}})
	if !errors.Is(err, errJSONEncode) {
		t.Fatalf("err = %v, want errJSONEncode", err)
	}
	var ute *json.UnsupportedTypeError
	if !errors.As(err, &ute) {
		t.Fatalf("err = %v, want wrapped *json.UnsupportedTypeError", err)
	}
	if out.Len() != 0 {
		t.Fatalf("wrote %q on encode failure, want nothing", out.String())
	}
	werr := encodeJSON(&failingWriter{}, map[string]string{"a": "b"})
	if werr == nil || errors.Is(werr, errJSONEncode) {
		t.Fatalf("write failure err = %v, want non-nil without errJSONEncode", werr)
	}
}

// TestDefaultResponseHandler_SkipWhenWritten 验证响应已写入时跳过
func TestDefaultResponseHandler_SkipWhenWritten(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &responseWriter{ResponseWriter: rec}
	rw.Header().Set("Content-Type", "text/plain")
	_, _ = rw.Write([]byte("custom"))

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultResponseHandler(rw, req, helloRes{Message: "hi"})

	if rec.Body.String() != "custom" {
		t.Fatalf("body = %q, want 'custom' (response already written)", rec.Body.String())
	}
}

// TestDefaultErrorHandler_EncodeFail 验证错误响应 JSON 编码失败时仅记录日志不 panic
func TestDefaultErrorHandler_EncodeFail(t *testing.T) {
	w := &failingWriter{}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultErrorHandler(w, req, fmt.Errorf("boom"))
	if w.code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", w.code)
	}
}

// TestDefaultValidationErrorHandler_EncodeFail 验证校验错误响应 JSON 编码失败分支
func TestDefaultValidationErrorHandler_EncodeFail(t *testing.T) {
	w := &failingWriter{}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultValidationErrorHandler(w, req, fmt.Errorf("bad param"))
	if w.code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", w.code)
	}
}

// TestDefaultPanicHandler_EncodeFail 验证 panic 响应 JSON 编码失败分支
func TestDefaultPanicHandler_EncodeFail(t *testing.T) {
	w := &failingWriter{}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultPanicHandler(w, req, "recovered")
	if w.code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", w.code)
	}
}

// TestDefaultNotFoundHandler_EncodeFail 验证 404 响应 JSON 编码失败分支
func TestDefaultNotFoundHandler_EncodeFail(t *testing.T) {
	w := &failingWriter{}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	DefaultNotFoundHandler(w, req)
	if w.code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404", w.code)
	}
}

// TestHttpEngine_Run_InvalidAddr 验证 Run 将监听错误透传返回（无效端口立即失败）
func TestHttpEngine_Run_InvalidAddr(t *testing.T) {
	engine := NewEngine()
	err := engine.Run(&http.Server{Addr: "127.0.0.1:-1"})
	if err == nil {
		t.Fatal("expected listen error for invalid addr, got nil")
	}
}

// TestDefaultErrorHandler_SkipWhenWritten 覆盖响应已写入时跳过的分支
func TestDefaultErrorHandler_SkipWhenWritten(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &responseWriter{ResponseWriter: rec}
	_, _ = rw.Write([]byte("partial"))
	DefaultErrorHandler(rw, httptest.NewRequest(http.MethodGet, "/x", nil), fmt.Errorf("boom"))
	if rec.Body.String() != "partial" {
		t.Fatalf("body = %q, want 'partial' (response already written)", rec.Body.String())
	}
}

// TestDefaultNotFoundHandler_SkipWhenWritten 覆盖响应已写入时跳过的分支
func TestDefaultNotFoundHandler_SkipWhenWritten(t *testing.T) {
	rec := httptest.NewRecorder()
	rw := &responseWriter{ResponseWriter: rec}
	_, _ = rw.Write([]byte("partial"))
	DefaultNotFoundHandler(rw, httptest.NewRequest(http.MethodGet, "/x", nil))
	if rec.Body.String() != "partial" {
		t.Fatalf("body = %q, want 'partial' (response already written)", rec.Body.String())
	}
}

// TestDefaultResponse_NoHTMLEscape 验证默认 JSON 响应不再对 < > & 做 HTML 转义（池化编码器行为锁死）
func TestDefaultResponse_NoHTMLEscape(t *testing.T) {
	type escRes struct {
		Text string `json:"text"`
	}
	router := NewRouter()
	router.GET("/esc", func(_ context.Context, req engineReq) (escRes, error) {
		return escRes{Text: "<b>a&b</b>"}, nil
	})
	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/esc", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<b>a&b</b>") {
		t.Fatalf("expected raw HTML chars in JSON body, got %q", body)
	}
	if strings.Contains(body, `\u003c`) {
		t.Fatalf("HTML escaping should be disabled, got %q", body)
	}
}

// countingReader 统计已读字节数，用于验证请求体排空上限
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type trackingReadCloser struct {
	r      io.Reader
	n      int64
	closed bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	return n, err
}

func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

// TestBodyDrainLimited 验证 handler 未消费的超大请求体不会被全量排空，
// 读取量不超过 maxBodyDrainBytes（防止慢客户端借排空占用服务端 IO）
func TestBodyDrainLimited(t *testing.T) {
	type drainEmptyReq struct{}
	type drainEmptyRes struct{ OK bool }
	router := NewRouter()
	router.POST("/drain", func(_ context.Context, req drainEmptyReq) (drainEmptyRes, error) {
		return drainEmptyRes{OK: true}, nil
	})
	engine := NewEngine()
	engine.Router = router

	big := make([]byte, 64<<10)
	cr := &countingReader{r: bytes.NewReader(big)}
	req := httptest.NewRequest(http.MethodPost, "/drain", cr)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if cr.n > maxBodyDrainBytes {
		t.Fatalf("drained %d bytes, want <= %d", cr.n, maxBodyDrainBytes)
	}
}

// TestNotFoundDrainsAndClosesBody 验证路由未命中的 404 请求也执行统一生命周期收尾：
// 限量排空入口请求体并调用 Close，而不是在路由查找后提前返回时遗漏清理。
func TestNotFoundDrainsAndClosesBody(t *testing.T) {
	body := &trackingReadCloser{r: strings.NewReader("unread body")}
	req := httptest.NewRequest(http.MethodPost, "/missing", nil)
	req.Body = body
	req.ContentLength = int64(len("unread body"))

	engine := NewEngine()
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if !body.closed {
		t.Fatal("404 request body was not closed")
	}
	if body.n != int64(len("unread body")) {
		t.Fatalf("drained bytes = %d, want %d", body.n, len("unread body"))
	}
}

// ======== m7-①: panic 中间件端到端测试 ========

// TestMiddlewarePanicE2E 验证中间件内 panic 时：
// ① 返回 500 且 OnPanic 被调用（recovered 为 panic 值）；
// ② 池化对象未被污染——同一 engine 上后续请求行为正常（连续多次 panic 均稳定恢复）。
func TestMiddlewarePanicE2E(t *testing.T) {
	recoveredCh := make(chan any, 3)
	router := NewRouter()
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		panic("middleware boom")
	})
	router.GET("/boom", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "unreachable"}, nil
	})

	engine := NewEngine()
	engine.Router = router
	engine.OnPanic = func(w http.ResponseWriter, r *http.Request, recovered any) {
		recoveredCh <- recovered
		DefaultPanicHandler(w, r, recovered)
	}

	// 连续 3 次 panic 请求：每次都应 500 + OnPanic 收到正确的 panic 值
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("request %d: expected 500, got %d", i, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "internal server error") {
			t.Fatalf("request %d: body should contain generic message, got %q", i, rec.Body.String())
		}
		select {
		case recovered := <-recoveredCh:
			if recovered != "middleware boom" {
				t.Fatalf("request %d: recovered = %v, want 'middleware boom'", i, recovered)
			}
		default:
			t.Fatalf("request %d: OnPanic was not called", i)
		}
	}

	// 池未污染验证：同一批全局池对象被另一个正常 engine 复用后行为不变
	okRouter := NewRouter()
	okRouter.GET("/ok", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "alive"}, nil
	})
	okEngine := NewEngine()
	okEngine.Router = okRouter
	rec := httptest.NewRecorder()
	okEngine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("pool contamination: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// ======== m5: MaxBodyBytes 请求体大小限制 ========

type maxBodyReq struct {
	Body string `json:"body"`
}

type maxBodyRes struct {
	Len int `json:"len"`
}

func maxBodyHandler(_ context.Context, req maxBodyReq) (maxBodyRes, error) {
	return maxBodyRes{Len: len(req.Body)}, nil
}

// TestMaxBodyBytesLimit 验证 MaxBodyBytes 超限请求绑定失败并映射为 400，
// 未超限请求正常绑定；0 表示不限制（NewEngine 默认 32MB，见 TestNewEngineDefaultMaxBodyBytes）
func TestMaxBodyBytesLimit(t *testing.T) {
	router := NewRouter()
	router.POST("/body", maxBodyHandler)

	engine := NewEngine()
	engine.Router = router
	engine.MaxBodyBytes = 32

	// 超限：>32 字节 → 400（*http.MaxBytesError 经绑定错误通道映射）
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/body", strings.NewReader(`{"body":"this body is definitely longer than 32 bytes"}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body: expected 400, got %d, body: %s", rec.Code, rec.Body.String())
	}

	// 未超限：<32 字节 → 200 且绑定成功
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/body", strings.NewReader(`{"body":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("small body: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
	var res maxBodyRes
	decodeData(t, rec, &res)
	if res.Len != 2 {
		t.Fatalf("body length = %d, want 2", res.Len)
	}
}

// TestMaxBodyBytesDisabled 验证 MaxBodyBytes 显式置 0 时不限制请求体大小。
// 注意：NewEngine 默认已为 32MB（ZCH-01），此处需显式置 0 才能还原"不限制"语义。
func TestMaxBodyBytesDisabled(t *testing.T) {
	router := NewRouter()
	router.POST("/body", maxBodyHandler)

	engine := NewEngine()
	engine.Router = router
	// 显式置 0：关闭请求体大小限制（默认 32MB 已被覆盖）
	engine.MaxBodyBytes = 0

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/body", strings.NewReader(`{"body":"unlimited"}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// TestNewEngineDefaultMaxBodyBytes 锁定 ZCH-01 修复：NewEngine 默认设置 MaxBodyBytes=32MB
// （修复前默认 0=不限制，默认配置下无请求体大小 DoS 防护），并端到端验证默认配置下
// 超限请求体被拒绝（400 *BindingError）。
func TestNewEngineDefaultMaxBodyBytes(t *testing.T) {
	engine := NewEngine()
	// 默认值断言：与 MultipartFormMaxMemory 对齐为 32MB
	if engine.MaxBodyBytes != 32<<20 {
		t.Fatalf("NewEngine default MaxBodyBytes = %d, want %d (32MB)", engine.MaxBodyBytes, int64(32<<20))
	}

	router := NewRouter()
	router.POST("/body", maxBodyHandler)
	engine.Router = router

	// 端到端：默认配置下发送超过 32MB 的请求体，应返回 400
	largeBody := `{"body":"` + strings.Repeat("a", 32<<20+1024) + `"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/body", strings.NewReader(largeBody))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized body under default config: expected 400, got %d", rec.Code)
	}

	// 未超限请求在默认配置下仍正常绑定（200）
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/body", strings.NewReader(`{"body":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("small body under default config: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// TestEncodeJSON_LargeBufferNotPooled 锁定 ZCH-03 修复：单次超大响应抬升的编码器缓冲
// 超过阈值（1MB）时不入池（交 GC 回收），避免大缓冲长期驻留固化内存峰值。
// 采用单元测试的原因：这是纯对象池内部行为（归还决策），无法经 HTTP 集成层观察。
func TestEncodeJSON_LargeBufferNotPooled(t *testing.T) {
	// 重置编码器池为全新且 New 逻辑一致的实例，确保归还行为可确定性观察
	jsonEncoderPool = sync.Pool{
		New: func() any {
			jb := &jsonBufEncoder{}
			jb.enc = json.NewEncoder(&jb.buf)
			jb.enc.SetEscapeHTML(false)
			return jb
		},
	}

	// 构造超过 maxPooledJSONBufCap（1MB）的超大响应，使编码器缓冲扩容超阈值
	largeData := strings.Repeat("x", maxPooledJSONBufCap+1024)
	var out bytes.Buffer
	if err := encodeJSON(&out, map[string]string{"data": largeData}); err != nil {
		t.Fatalf("encodeJSON large payload: %v", err)
	}

	// 再次取出编码器：正确实现下超大缓冲不入池，Get 得到全新小缓冲编码器；
	// 若修复缺失（大缓冲被归还），Get 将拿到 Cap>阈值 的编码器，测试失败
	jb := jsonEncoderPool.Get().(*jsonBufEncoder)
	if jb.buf.Cap() > maxPooledJSONBufCap {
		t.Errorf("oversized buffer (cap=%d) was returned to pool, want discarded (cap<=%d)", jb.buf.Cap(), maxPooledJSONBufCap)
	}
}

// ======== n10①: typed-nil error 归一化 ========

// typedNilErr 自定义错误类型：handler 返回 (*typedNilErr)(nil) 时接口非 nil
// 但指针为空，应归一化为 nil 走成功路径
type typedNilErr struct{}

func (e *typedNilErr) Error() string { return "typed nil" }

// TestTypedNilErrorNormalized 验证 handler 返回 (*MyErr)(nil) 时归一化为 nil 错误走成功路径（200），
// 而非误判为 error 走 500
func TestTypedNilErrorNormalized(t *testing.T) {
	router := NewRouter()
	router.GET("/typed-nil", func(_ context.Context, _ engineReq) (engineRes, *typedNilErr) {
		var err *typedNilErr = nil
		return engineRes{Message: "success via typed-nil"}, err
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/typed-nil", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("typed-nil error should be normalized to nil: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
	var res engineRes
	decodeData(t, rec, &res)
	if res.Message != "success via typed-nil" {
		t.Fatalf("message = %q, want 'success via typed-nil'", res.Message)
	}
}

// TestTypedNilErrorNonNilStillPropagates 对照组：typed-nil 检测只归一化 nil 指针，
// 非 nil 的 typed error 仍走错误通道（500）
func TestTypedNilErrorNonNilStillPropagates(t *testing.T) {
	router := NewRouter()
	router.GET("/typed-err", func(_ context.Context, _ engineReq) (engineRes, *typedNilErr) {
		return engineRes{}, &typedNilErr{}
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/typed-err", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("non-nil typed error should propagate: expected 500, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// ======== n10①扩展: 非指针 nilable 类型 typed-nil 归一化（Minor-3） ========

// mapTypedNilErr / sliceTypedNilErr：以 map/slice 实现 error 的罕见自定义类型，
// handler 返回其 nil 值时接口非 nil，应归一化为 nil 走成功路径

type mapTypedNilErr map[string]string

func (e mapTypedNilErr) Error() string { return "map typed nil" }

type sliceTypedNilErr []string

func (e sliceTypedNilErr) Error() string { return "slice typed nil" }

// TestTypedNilMapErrorNormalized 验证 handler 返回 mapTypedNilErr(nil) 时归一化为 nil 错误（200）
func TestTypedNilMapErrorNormalized(t *testing.T) {
	router := NewRouter()
	router.GET("/map-nil", func(_ context.Context, _ engineReq) (engineRes, mapTypedNilErr) {
		var err mapTypedNilErr
		return engineRes{Message: "success via map typed-nil"}, err
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/map-nil", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("map typed-nil error should be normalized to nil: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
	var res engineRes
	decodeData(t, rec, &res)
	if res.Message != "success via map typed-nil" {
		t.Fatalf("message = %q, want 'success via map typed-nil'", res.Message)
	}
}

// TestTypedNilSliceErrorNormalized 验证 handler 返回 sliceTypedNilErr(nil) 时归一化为 nil 错误（200）
func TestTypedNilSliceErrorNormalized(t *testing.T) {
	router := NewRouter()
	router.GET("/slice-nil", func(_ context.Context, _ engineReq) (engineRes, sliceTypedNilErr) {
		var err sliceTypedNilErr
		return engineRes{Message: "success via slice typed-nil"}, err
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slice-nil", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("slice typed-nil error should be normalized to nil: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
	var res engineRes
	decodeData(t, rec, &res)
	if res.Message != "success via slice typed-nil" {
		t.Fatalf("message = %q, want 'success via slice typed-nil'", res.Message)
	}
}

// TestTypedNilMapErrorNonNilStillPropagates 对照组：非 nil 的 map 类型错误仍走错误通道（500）
func TestTypedNilMapErrorNonNilStillPropagates(t *testing.T) {
	router := NewRouter()
	router.GET("/map-err", func(_ context.Context, _ engineReq) (engineRes, mapTypedNilErr) {
		return engineRes{}, mapTypedNilErr{"k": "v"}
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/map-err", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("non-nil map error should propagate: expected 500, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// ======== Minor-4: OnPanic 自身 panic 时包装器仍归还池 ========

// TestOnPanicPanicStillReleasesWriter 验证 OnPanic 回调自身 panic 时不会再次向外传播，
// 未写响应时由引擎兜底返回 500，包装器仍被重置归还且后续请求不受影响。
func TestOnPanicPanicStillReleasesWriter(t *testing.T) {
	var captured *responseWriter
	router := NewRouter()
	router.GET("/boom", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic("handler boom")
	})

	engine := NewEngine()
	engine.Router = router
	engine.OnPanic = func(w http.ResponseWriter, r *http.Request, recovered any) {
		if recovered != "handler boom" {
			t.Fatalf("recovered = %v, want 'handler boom'", recovered)
		}
		captured = baseResponseWriter(w)
		panic("OnPanic boom")
	}

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("secondary panic fallback status = %d, want 500", rec.Code)
	}
	if captured == nil {
		t.Fatal("OnPanic was not called")
	}
	if captured.ResponseWriter != nil || captured.written {
		t.Fatal("responseWriter was not released after OnPanic panic (pool leak)")
	}

	// 后续请求正常：另一 engine 复用同一全局池，行为不受影响
	okRouter := NewRouter()
	okRouter.GET("/ok", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "alive"}, nil
	})
	okEngine := NewEngine()
	okEngine.Router = okRouter
	rec = httptest.NewRecorder()
	okEngine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("pool not reusable: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

// ======== 通配尾段 {name...} 与 KeepRawBody 端到端 ========

type catchAllE2EReq struct {
	Rest string `json:"rest" default:"none"`
}

type catchAllE2ERes struct {
	Rest string `json:"rest"`
}

func catchAllE2EHandler(_ context.Context, req catchAllE2EReq) (catchAllE2ERes, error) {
	return catchAllE2ERes{Rest: req.Rest}, nil
}

// TestCatchAllParamBindingE2E 经 ServeHTTP 验证通配捕获值绑定到 Req：多段与单段捕获原样写入；
// /dify 与 /dify/ 归一化后零段命中，字段保留 default；分组前缀下注册同样生效；
// 同名 query 被路径参数覆盖（path > query）。
func TestCatchAllParamBindingE2E(t *testing.T) {
	router := NewRouter()
	router.GET("/dify/{rest...}", catchAllE2EHandler)
	router.Group("/api").GET("/files/{rest...}", catchAllE2EHandler)
	engine := NewEngine()
	engine.Router = router

	cases := []struct {
		target string
		want   string
	}{
		{"/dify/v1/chat-messages", "v1/chat-messages"},
		{"/dify/health", "health"},
		{"/dify", "none"},
		{"/dify/", "none"},
		{"/dify/a/b?rest=query", "a/b"},
		{"/api/files/a/b.txt", "a/b.txt"},
		{"/api/files", "none"},
	}
	for _, c := range cases {
		t.Run(c.target, func(t *testing.T) {
			rec := serveJSONOn(t, engine, http.MethodGet, c.target, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d, body: %s", rec.Code, rec.Body.String())
			}
			var res catchAllE2ERes
			decodeData(t, rec, &res)
			if res.Rest != c.want {
				t.Fatalf("rest = %q, want %q", res.Rest, c.want)
			}
		})
	}
}

// TestCatchAllDecodedPathE2E 锁死捕获值来源为已百分号解码的 r.URL.Path 且不做路径清理：
// %2F 还原为 /、%3F 还原为 ?（不被当作 query 分隔）、%2e%2e 还原为 .. 原样捕获、./ 原样保留。
// 若改为按 RawPath 匹配或在路由层 path.Clean，此用例失败。
func TestCatchAllDecodedPathE2E(t *testing.T) {
	router := NewRouter()
	router.GET("/dify/{rest...}", catchAllE2EHandler)
	engine := NewEngine()
	engine.Router = router

	cases := []struct {
		target string
		want   string
	}{
		{"/dify/a%2Fb", "a/b"},
		{"/dify/q%3Fx", "q?x"},
		{"/dify/%2e%2e/etc/passwd", "../etc/passwd"},
		{"/dify/./x", "./x"},
	}
	for _, c := range cases {
		t.Run(c.target, func(t *testing.T) {
			rec := serveJSONOn(t, engine, http.MethodGet, c.target, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d, body: %s", rec.Code, rec.Body.String())
			}
			var res catchAllE2ERes
			decodeData(t, rec, &res)
			if res.Rest != c.want {
				t.Fatalf("rest = %q, want %q", res.Rest, c.want)
			}
		})
	}
}

// TestCatchAllZeroSegmentNonzeroE2E 验证通配字段带 nonzero 时，零段命中（字段保持零值）校验失败返回 400，
// 有捕获值时正常 200。
func TestCatchAllZeroSegmentNonzeroE2E(t *testing.T) {
	type nonzeroCatchAllReq struct {
		Rest string `json:"rest" nonzero:"true"`
	}
	router := NewRouter()
	router.GET("/dify/{rest...}", func(_ context.Context, req nonzeroCatchAllReq) (catchAllE2ERes, error) {
		return catchAllE2ERes{Rest: req.Rest}, nil
	})
	engine := NewEngine()
	engine.Router = router

	for _, target := range []string{"/dify", "/dify/"} {
		if rec := serveJSONOn(t, engine, http.MethodGet, target, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 for zero-segment nonzero field, got %d, body: %s", target, rec.Code, rec.Body.String())
		}
	}
	if rec := serveJSONOn(t, engine, http.MethodGet, "/dify/x", ""); rec.Code != http.StatusOK {
		t.Fatalf("/dify/x: expected 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
}

type rawBodyE2EReq struct {
	KeepRawBody
	Rest string `json:"rest"`
	Sig  string `json:"sig" nonzero:"true"`
}

type rawBodyE2ERes struct {
	Rest    string `json:"rest"`
	Sig     string `json:"sig"`
	Body    string `json:"body"`
	ReadErr string `json:"read_err"`
}

func rawBodyE2EHandler(ctx context.Context, req rawBodyE2EReq) (rawBodyE2ERes, error) {
	res := rawBodyE2ERes{Rest: req.Rest, Sig: req.Sig}
	r, ok := RequestFromContext(ctx)
	if !ok {
		return res, errors.New("request not in context")
	}
	b, err := io.ReadAll(r.Body)
	res.Body = string(b)
	if err != nil {
		res.ReadErr = err.Error()
	}
	return res, nil
}

// TestKeepRawBodyE2E 经 ServeHTTP 验证 KeepRawBody：handler 经 RequestFromContext 读到逐字节完整的原始请求体
// （body 中的同名字段不参与绑定）；路径参数与 query 照常绑定、nonzero 照常校验（body 携带 sig 也不能满足）；
// MaxBodyBytes 仍包裹请求体，超限时 handler 读取得到 "request body too large"；GET 路由嵌入无副作用。
func TestKeepRawBodyE2E(t *testing.T) {
	router := NewRouter()
	router.POST("/hook/{rest...}", rawBodyE2EHandler)
	router.GET("/hook/{rest...}", rawBodyE2EHandler)
	engine := NewEngine()
	engine.Router = router

	t.Run("原始请求体完整可读", func(t *testing.T) {
		body := `{"sig":"body","rest":"body"}`
		rec := serveJSONOn(t, engine, http.MethodPost, "/hook/a/b?sig=query", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d, body: %s", rec.Code, rec.Body.String())
		}
		var res rawBodyE2ERes
		decodeData(t, rec, &res)
		if res.Rest != "a/b" || res.Sig != "query" {
			t.Fatalf("path/query binding mismatch: %+v", res)
		}
		if res.Body != body || res.ReadErr != "" {
			t.Fatalf("raw body = %q (err %q), want %q", res.Body, res.ReadErr, body)
		}
	})

	t.Run("nonzero仅看query", func(t *testing.T) {
		rec := serveJSONOn(t, engine, http.MethodPost, "/hook/a", `{"sig":"body"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 (sig only in body is not bound), got %d, body: %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("超MaxBodyBytes读取报错", func(t *testing.T) {
		small := NewEngine()
		small.Router = router
		small.MaxBodyBytes = 8
		rec := serveJSONOn(t, small, http.MethodPost, "/hook/a?sig=q", `{"payload":"0123456789"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d, body: %s", rec.Code, rec.Body.String())
		}
		var res rawBodyE2ERes
		decodeData(t, rec, &res)
		if !strings.Contains(res.ReadErr, "request body too large") {
			t.Fatalf("read error should mention 'request body too large', got %q", res.ReadErr)
		}
	})

	t.Run("GET嵌入无副作用", func(t *testing.T) {
		rec := serveJSONOn(t, engine, http.MethodGet, "/hook/x?sig=q", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d, body: %s", rec.Code, rec.Body.String())
		}
		var res rawBodyE2ERes
		decodeData(t, rec, &res)
		if res.Rest != "x" || res.Sig != "q" || res.Body != "" {
			t.Fatalf("unexpected GET result: %+v", res)
		}
	})
}

// upstreamCapture 记录反向代理上游收到的请求
type upstreamCapture struct {
	method      string
	escapedPath string
	rawQuery    string
	body        []byte
	readErr     error
}

// TestKeepRawBodyReverseProxyE2E 以真实监听的引擎 + httputil.ReverseProxy 转发到 httptest 上游，锁死代理链路：
// POST 请求体逐字节到达上游；请求路径中的 %2F 经 EscapedPath 原样转发（不被解码成 /）；
// query 透传；上游的状态码、响应头、响应体原样回到客户端，handler 写入后引擎不追加任何输出。
func TestKeepRawBodyReverseProxyE2E(t *testing.T) {
	captured := make(chan upstreamCapture, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		captured <- upstreamCapture{method: r.Method, escapedPath: r.URL.EscapedPath(), rawQuery: r.URL.RawQuery, body: b, readErr: err}
		w.Header().Set("X-Upstream", "1")
		w.WriteHeader(http.StatusCreated)
		if _, err := io.WriteString(w, "upstream-ok"); err != nil {
			t.Errorf("upstream write: %v", err)
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream url: %v", err)
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.RawPath = strings.TrimPrefix(pr.In.URL.EscapedPath(), "/dify")
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, "/dify")
		},
	}
	type proxyReq struct {
		KeepRawBody
		Rest string `json:"rest"`
	}
	gotRest := make(chan string, 1)
	router := NewRouter()
	router.POST("/dify/{rest...}", func(ctx context.Context, req proxyReq) (struct{}, error) {
		gotRest <- req.Rest
		r, _ := RequestFromContext(ctx)
		w, _ := ResponseWriterFromContext(ctx)
		proxy.ServeHTTP(w, r)
		return struct{}{}, nil
	})
	engine := NewEngine()
	engine.Router = router
	srv := httptest.NewServer(engine)
	defer srv.Close()

	body := `{"query":"hi","stream":false}`
	resp, err := http.Post(srv.URL+"/dify/v1/a%2Fb?x=1", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close response: %v", err)
	}

	if resp.StatusCode != http.StatusCreated || resp.Header.Get("X-Upstream") != "1" {
		t.Fatalf("upstream status/header not relayed: %d %v", resp.StatusCode, resp.Header)
	}
	if string(respBody) != "upstream-ok" {
		t.Fatalf("response body = %q, want exactly %q (engine must not append output)", respBody, "upstream-ok")
	}
	if rest := <-gotRest; rest != "v1/a/b" {
		t.Fatalf("handler rest = %q, want decoded %q", rest, "v1/a/b")
	}
	up := <-captured
	if up.readErr != nil {
		t.Fatalf("upstream read body: %v", up.readErr)
	}
	if up.method != http.MethodPost || up.escapedPath != "/v1/a%2Fb" || up.rawQuery != "x=1" {
		t.Fatalf("upstream request mismatch: method=%s path=%s query=%s", up.method, up.escapedPath, up.rawQuery)
	}
	if string(up.body) != body {
		t.Fatalf("upstream body = %q, want %q", up.body, body)
	}
}

// TestCatchAllStaticFileServeE2E 以 fstest.MapFS + fs.Sub 限定根目录、http.ServeFileFS 提供文件，锁死静态文件场景：
// 多级路径 200 且内容一致；零段回退 index.html；Range 返回 206；HEAD 有 Content-Length 无响应体；
// 不存在的文件 404；%2e%2e 穿越请求（捕获值还原为 ..）被拒绝（非 200）且不泄漏根外 secret.txt 内容。
func TestCatchAllStaticFileServeE2E(t *testing.T) {
	const secret = "TOPSECRET"
	assets, err := fs.Sub(fstest.MapFS{
		"secret.txt":         {Data: []byte(secret)},
		"public/index.html":  {Data: []byte("<h1>home</h1>")},
		"public/css/app.css": {Data: []byte("body{color:red}")},
	}, "public")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	type staticReq struct {
		File string `json:"file"`
	}
	serveStatic := func(ctx context.Context, req staticReq) (struct{}, error) {
		r, _ := RequestFromContext(ctx)
		w, _ := ResponseWriterFromContext(ctx)
		name := req.File
		if name == "" {
			name = "index.html"
		}
		http.ServeFileFS(w, r, assets, name)
		return struct{}{}, nil
	}
	router := NewRouter()
	static := router.Group("/static")
	static.GET("/{file...}", serveStatic)
	static.HEAD("/{file...}", serveStatic)
	engine := NewEngine()
	engine.Router = router

	do := func(method, target string, header http.Header) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		for k, v := range header {
			req.Header[k] = v
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	t.Run("多级路径", func(t *testing.T) {
		rec := do(http.MethodGet, "/static/css/app.css", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "body{color:red}" {
			t.Fatalf("got %d %q", rec.Code, rec.Body.String())
		}
	})
	t.Run("零段回退index", func(t *testing.T) {
		rec := do(http.MethodGet, "/static", nil)
		if rec.Code != http.StatusOK || rec.Body.String() != "<h1>home</h1>" {
			t.Fatalf("got %d %q", rec.Code, rec.Body.String())
		}
	})
	t.Run("Range", func(t *testing.T) {
		rec := do(http.MethodGet, "/static/css/app.css", http.Header{"Range": {"bytes=0-3"}})
		if rec.Code != http.StatusPartialContent || rec.Body.String() != "body" {
			t.Fatalf("got %d %q, want 206 %q", rec.Code, rec.Body.String(), "body")
		}
	})
	t.Run("HEAD", func(t *testing.T) {
		rec := do(http.MethodHead, "/static/css/app.css", nil)
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("got %d with %d body bytes, want 200 and empty body", rec.Code, rec.Body.Len())
		}
		if got := rec.Header().Get("Content-Length"); got != "15" {
			t.Fatalf("Content-Length = %q, want 15", got)
		}
	})
	t.Run("不存在", func(t *testing.T) {
		if rec := do(http.MethodGet, "/static/missing.txt", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("got %d, want 404", rec.Code)
		}
	})
	t.Run("穿越被拒", func(t *testing.T) {
		rec := do(http.MethodGet, "/static/%2e%2e/secret.txt", nil)
		if rec.Code == http.StatusOK {
			t.Fatalf("traversal request must not succeed, got 200: %q", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("traversal leaked content outside root: %q", rec.Body.String())
		}
	})
}

// ==================== ServeHTTP 端到端基准与并发压测 ====================

// benchExpectOK 基准用例的正确性守卫：用独立 Recorder 断言一次请求返回 200，
// 防止后续优化破坏行为时基准仍照常跑（基准本身不做断言）
func benchExpectOK(tb testing.TB, e *HttpEngine, req *http.Request) {
	tb.Helper()
	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		tb.Fatalf("benchmark scenario broken: %s %s expected 200, got %d, body: %s",
			req.Method, req.URL.Path, w.Code, w.Body.String())
	}
}

// ---------- 基准测试用 handler 与 Req/Res ----------

type benchSimpleReq struct {
	Name string `json:"name" form:"name"`
	Age  int    `json:"age" form:"age"`
}

type benchSimpleRes struct {
	OK bool `json:"ok"`
}

func benchSimpleHandler(_ context.Context, _ *benchSimpleReq) (benchSimpleRes, error) {
	return benchSimpleRes{OK: true}, nil
}

type benchNestedItem struct {
	Title  string `json:"title" nonzero:"true"`
	Score  int    `json:"score"`
	Detail *struct {
		Desc string `json:"desc" nonzero:"true"`
	} `json:"detail"`
}

type benchNestedReq struct {
	ID    string            `json:"id" nonzero:"true"`
	Items []benchNestedItem `json:"items"`
}

type benchNestedRes struct {
	Count int `json:"count"`
}

func benchNestedHandler(_ context.Context, req *benchNestedReq) (benchNestedRes, error) {
	return benchNestedRes{Count: len(req.Items)}, nil
}

type benchPathParamReq struct {
	UserID string `json:"userId"`
}

type benchPathParamRes struct {
	UserID string `json:"userId"`
}

func benchPathParamHandler(_ context.Context, req *benchPathParamReq) (benchPathParamRes, error) {
	return benchPathParamRes{UserID: req.UserID}, nil
}

// ---------- 基准用例 ----------

// 静态路由 + GET query 绑定：最小热路径
func BenchmarkServeHTTP_StaticRoute_GET(b *testing.B) {
	e := NewEngine()
	e.Router.GET("/api/user", benchSimpleHandler)
	benchExpectOK(b, e, httptest.NewRequest(http.MethodGet, "/api/user?name=alice&age=18", nil))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 每迭代新建 Recorder：复用会让响应体与 header 在迭代间累积，污染 allocs 度量
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/user?name=alice&age=18", nil)
		e.ServeHTTP(w, req)
	}
}

// 静态路由 + POST JSON 绑定：典型业务路径
func BenchmarkServeHTTP_StaticRoute_POST_JSON(b *testing.B) {
	e := NewEngine()
	e.Router.POST("/api/user", benchSimpleHandler)
	body := `{"name":"alice","age":18}`
	check := httptest.NewRequest(http.MethodPost, "/api/user", strings.NewReader(body))
	check.Header.Set("Content-Type", "application/json")
	benchExpectOK(b, e, check)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 每迭代新建 Recorder：复用会让响应体与 header 在迭代间累积，污染 allocs 度量
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/user", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		e.ServeHTTP(w, req)
	}
}

// 嵌套结构体 + nonzero 校验 + 请求阶段默认值：暴露反射遍历/元信息重建开销
func BenchmarkServeHTTP_Nested_Nonzero(b *testing.B) {
	e := NewEngine()
	e.Router.POST("/api/nested", benchNestedHandler)
	body := `{"id":"x1","items":[{"title":"a","score":1,"detail":{"desc":"d1"}},{"title":"b","score":2,"detail":{"desc":"d2"}}]}`
	check := httptest.NewRequest(http.MethodPost, "/api/nested", strings.NewReader(body))
	check.Header.Set("Content-Type", "application/json")
	benchExpectOK(b, e, check)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 每迭代新建 Recorder：复用会让响应体与 header 在迭代间累积，污染 allocs 度量
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/nested", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		e.ServeHTTP(w, req)
	}
}

// 参数路由基数树匹配路径：与 StaticRoute_GET 使用相同的 handler 形状（benchSimpleHandler，
// 仅路径注册方式不同），使基准真正隔离路由匹配开销（含路径参数绑定）
func BenchmarkServeHTTP_ParamRoute(b *testing.B) {
	e := NewEngine()
	e.Router.GET("/api/{name}", benchSimpleHandler)
	benchExpectOK(b, e, httptest.NewRequest(http.MethodGet, "/api/alice?age=18", nil))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 每迭代新建 Recorder：复用会让响应体与 header 在迭代间累积，污染 allocs 度量
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/alice?age=18", nil)
		e.ServeHTTP(w, req)
	}
}

// 带中间件链（3 层）的路径：runChain 闭包分配
func BenchmarkServeHTTP_WithMiddlewares(b *testing.B) {
	e := NewEngine()
	noop := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}
	e.Router.Use(noop, noop, noop)
	e.Router.GET("/api/user", benchSimpleHandler)
	benchExpectOK(b, e, httptest.NewRequest(http.MethodGet, "/api/user?name=alice&age=18", nil))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 每迭代新建 Recorder：复用会让响应体与 header 在迭代间累积，污染 allocs 度量
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/user?name=alice&age=18", nil)
		e.ServeHTTP(w, req)
	}
}

// handler 内 io.Copy 大文件下载（n7-B）：验证 responseWriter.ReadFrom 透传（sendfile 优化）路径的基准，
// 与底层 io.ReaderFrom 组合后 io.Copy 不再逐字节拷贝。
// 每迭代新建 Recorder 防止 4MB 响应体在复用 Recorder 中无限累积。
func BenchmarkServeHTTP_LargeFileDownload(b *testing.B) {
	const fileSize = 4 << 20 // 4MB
	payload := strings.Repeat("f", fileSize)
	e := NewEngine()
	e.Router.GET("/file", func(ctx context.Context, _ benchSimpleReq) (benchSimpleRes, error) {
		w, _ := ResponseWriterFromContext(ctx)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, err := io.Copy(w, strings.NewReader(payload))
		return benchSimpleRes{}, err
	})
	benchExpectOK(b, e, httptest.NewRequest(http.MethodGet, "/file", nil))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/file", nil))
	}
}

// TestServeHTTP_ConcurrentStress 并发压测：验证 requestState 每请求隔离、
// structMeta 全局缓存并发安全（建议配合 go test -race 运行）
func TestServeHTTP_ConcurrentStress(t *testing.T) {
	e := NewEngine()
	e.Router.POST("/api/nested", benchNestedHandler)
	e.Router.GET("/api/user", benchSimpleHandler)
	e.Router.GET("/api/user/{userId}/profile", benchPathParamHandler)
	body := `{"id":"x1","items":[{"title":"a","score":1,"detail":{"desc":"d1"}}]}`
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				req := httptest.NewRequest(http.MethodPost, "/api/nested", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				e.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Errorf("nested: expected 200, got %d", w.Code)
					return
				}
				w2 := httptest.NewRecorder()
				e.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/user?name=a&age=1", nil))
				if w2.Code != http.StatusOK {
					t.Errorf("get: expected 200, got %d", w2.Code)
					return
				}
				w3 := httptest.NewRecorder()
				e.ServeHTTP(w3, httptest.NewRequest(http.MethodGet, "/api/user/42/profile", nil))
				if w3.Code != http.StatusOK || !strings.Contains(w3.Body.String(), "42") {
					t.Errorf("param: expected 200 with userId 42, got %d %s", w3.Code, w3.Body.String())
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestServeHTTP_BindErrorSkipsPath 验证 query/body 绑定失败时 path 参数不写入：
// 中间件通过 BoundReqFromContext 读到模板 default 7 与 *BindingError，而不是路径值 5；
// handler 不会被调用。该用例锁死 docs/architecture.md 与 docs/parameter-binding.md
// 中“仅在 bindRequestData 成功后才 bindPathParams”的条件描述。
func TestServeHTTP_BindErrorSkipsPath(t *testing.T) {
	type bindErrPathReq struct {
		ID int `json:"id" default:"7"`
	}

	var seenID int
	var seenErr error
	handlerCalled := false
	e := NewEngine()
	e.Router.POST("/probe/{id}", func(_ context.Context, req bindErrPathReq) (struct{}, error) {
		handlerCalled = true
		return struct{}{}, nil
	}, func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		req, err := BoundReqFromContext[*bindErrPathReq](ctx)
		if req != nil {
			seenID = req.ID
		}
		seenErr = err
		return next(w, r)
	})

	rec := serveJSONOn(t, e, http.MethodPost, "/probe/5", `{bad`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400，body=%q", rec.Code, rec.Body.String())
	}
	var be *BindingError
	if !errors.As(seenErr, &be) {
		t.Fatalf("BoundReqFromContext 应返回 *BindingError，实际: %v", seenErr)
	}
	if seenID != 7 {
		t.Fatalf("绑定失败时 path 不应写入，ID 应为 default 7，实际: %d", seenID)
	}
	if handlerCalled {
		t.Fatal("绑定失败时 handler 不应被调用")
	}
}

// TestHttpEngine_MultiLevelStructPointerE2E 验证 JSON 绑定产生 **struct 后，
// nonzero 校验与请求阶段 default 都会穿透非 nil 指针链；空必填返回 400，合法请求补默认值后 200。
func TestHttpEngine_MultiLevelStructPointerE2E(t *testing.T) {
	type inner struct {
		Name  string  `json:"name" nonzero:"true"`
		Label *string `json:"label" default:"filled"`
	}
	type req struct {
		Inner **inner `json:"inner"`
	}
	type res struct {
		Name  string `json:"name"`
		Label string `json:"label"`
	}
	router := NewRouter()
	router.POST("/deep", func(_ context.Context, req req) (res, error) {
		out := res{}
		if req.Inner != nil && *req.Inner != nil {
			out.Name = (*req.Inner).Name
			if (*req.Inner).Label != nil {
				out.Label = *(*req.Inner).Label
			}
		}
		return out, nil
	})
	engine := NewEngine()
	engine.Router = router

	rec := serveJSONOn(t, engine, http.MethodPost, "/deep", `{"inner":{"name":""}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty nested required field: status = %d, want 400, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "inner.name") {
		t.Fatalf("validation error should identify inner.name, body=%s", rec.Body.String())
	}

	rec = serveJSONOn(t, engine, http.MethodPost, "/deep", `{"inner":{"name":"ok"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid nested request: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got res
	decodeData(t, rec, &got)
	if got.Name != "ok" || got.Label != "filled" {
		t.Fatalf("nested result = %+v, want name=ok label=filled", got)
	}
}

// TestHttpEngine_NilRequestFromNext 验证 next(w, nil) 不会污染错误与 panic 收尾：
// 位图与递归两条链路径下，成功、普通错误、handler panic 均使用当前 request，
// 普通错误/panic 返回默认 500 且不逃逸引擎恢复；RequestFromContext 仍返回原 request。
func TestHttpEngine_NilRequestFromNext(t *testing.T) {
	type req struct{}
	type res struct {
		Path string `json:"path"`
	}
	for _, layers := range []int{1, 65} {
		for _, mode := range []string{"success", "error", "panic"} {
			t.Run(fmt.Sprintf("layers=%d/%s", layers, mode), func(t *testing.T) {
				var seenReq *http.Request
				router := NewRouter()
				handler := func(ctx context.Context, _ req) (res, error) {
					seenReq, _ = RequestFromContext(ctx)
					switch mode {
					case "error":
						return res{}, errors.New("handler failed")
					case "panic":
						panic("handler panic")
					default:
						return res{Path: seenReq.URL.Path}, nil
					}
				}
				mws := make([]MiddlewareHandler, 0, layers)
				for i := 0; i < layers; i++ {
					if i == layers-1 {
						mws = append(mws, func(_ context.Context, w http.ResponseWriter, _ *http.Request, next NextFunc) error {
							return next(w, nil)
						})
						continue
					}
					mws = append(mws, func(_ context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
						return next(w, r)
					})
				}
				router.GET("/nil-next", handler, mws...)

				engine := NewEngine()
				engine.Router = router
				original := httptest.NewRequest(http.MethodGet, "/nil-next", nil)
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, original)

				if seenReq != original {
					t.Fatalf("handler RequestFromContext = %p, want original %p", seenReq, original)
				}
				switch mode {
				case "success":
					if rec.Code != http.StatusOK {
						t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
					}
					var got res
					decodeData(t, rec, &got)
					if got.Path != "/nil-next" {
						t.Fatalf("response path = %q, want /nil-next", got.Path)
					}
				default:
					if rec.Code != http.StatusInternalServerError {
						t.Fatalf("status = %d, want 500, body=%s", rec.Code, rec.Body.String())
					}
				}
			})
		}
	}
}

// TestServeHTTP_ErrAbortHandlerRealServer 锁死 net/http 的 abort 哨兵语义（DOC-22）：
// 真实 server 下 panic(http.ErrAbortHandler) 必须原样穿透框架，客户端拿到连接中断（EOF），
// OnPanic 不被调用；handler / 中间件 / 响应回调三条路径分别覆盖。
// 对照组：普通 panic 仍 500 且 OnPanic 调用；被 %w 包装的哨兵**不是**哨兵（net/http 用等值比较），
// 仍走 OnPanic；abort 之后同一 engine 的后续请求正常，池化对象未被污染。
func TestServeHTTP_ErrAbortHandlerRealServer(t *testing.T) {
	panicCalls := make(chan any, 8)
	router := NewRouter()
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		if r.URL.Path == "/abort-middleware" {
			panic(http.ErrAbortHandler)
		}
		return next(w, r)
	})
	router.GET("/abort-handler", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic(http.ErrAbortHandler)
	})
	router.GET("/abort-middleware", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "unreachable"}, nil
	})
	router.GET("/abort-callback", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "callback aborts"}, nil
	})
	router.GET("/abort-wrapped", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic(fmt.Errorf("wrapped: %w", http.ErrAbortHandler))
	})
	router.GET("/normal-panic", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic("boom")
	})
	router.GET("/ok", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "alive"}, nil
	})

	engine := NewEngine()
	engine.Router = router
	engine.OnPanic = func(w http.ResponseWriter, r *http.Request, recovered any) {
		panicCalls <- recovered
		DefaultPanicHandler(w, r, recovered)
	}
	engine.OnResponse = func(w http.ResponseWriter, r *http.Request, res any) {
		if r.URL.Path == "/abort-callback" {
			panic(http.ErrAbortHandler)
		}
		DefaultResponseHandler(w, r, res)
	}
	srv := httptest.NewServer(engine)
	defer srv.Close()
	// 关闭 keep-alive：abort 时连接被服务端直接关闭，客户端必须观察到 EOF 而非复用连接
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	defer client.CloseIdleConnections()

	for _, path := range []string{"/abort-handler", "/abort-middleware", "/abort-callback"} {
		resp, err := client.Get(srv.URL + path)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			if readErr != nil {
				t.Fatalf("%s: 读响应体失败: %v", path, readErr)
			}
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Fatalf("%s: 关闭响应体失败: %v", path, closeErr)
			}
			t.Fatalf("%s: 哨兵 panic 应中断连接，实际得到 status=%d body=%q", path, resp.StatusCode, body)
		}
		select {
		case got := <-panicCalls:
			t.Fatalf("%s: 哨兵不应到达 OnPanic，实际收到 %v", path, got)
		default:
		}
	}

	// 普通 panic 与 %w 包装的哨兵都走 OnPanic → 500
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/normal-panic", "boom"},
		{"/abort-wrapped", "wrapped:"},
	} {
		resp, err := client.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatalf("%s: 请求失败: %v", tc.path, err)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s: 读响应体失败: %v", tc.path, err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("%s: 关闭响应体失败: %v", tc.path, err)
		}
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("%s: 期望 500，实际 %d body=%s", tc.path, resp.StatusCode, body)
		}
		select {
		case got := <-panicCalls:
			if !strings.Contains(fmt.Sprint(got), tc.want) {
				t.Fatalf("%s: OnPanic 收到 %v，应含 %q", tc.path, got, tc.want)
			}
		default:
			t.Fatalf("%s: OnPanic 未被调用", tc.path)
		}
	}

	// abort 之后引擎仍正常服务（池化 ResponseWriter 未泄漏状态）
	resp, err := client.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("abort 后请求失败: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("abort 后读响应体失败: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("abort 后关闭响应体失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "alive") {
		t.Fatalf("abort 后引擎异常: status=%d body=%s", resp.StatusCode, body)
	}
}

// wrapErrReq 用于错误链分发回归：query 的 n 转换失败产生 *BindingError。
type wrapErrReq struct {
	N int `json:"n"`
}

// wrapErrSingle 实现单层 Unwrap 的自定义包装错误。
type wrapErrSingle struct{ inner error }

func (e *wrapErrSingle) Error() string { return "single: " + e.inner.Error() }
func (e *wrapErrSingle) Unwrap() error { return e.inner }

// wrapErrMulti 实现 Unwrap() []error 的自定义包装错误（errors.Join 同形态）。
type wrapErrMulti struct{ inners []error }

func (e *wrapErrMulti) Error() string   { return "multi" }
func (e *wrapErrMulti) Unwrap() []error { return e.inners }

// TestEngineErrorDispatch_WrappedChain 锁死 DOC-29：错误分发用 errors.As 沿错误链匹配，
// 中间件用 %w / errors.Join / 自定义 Unwrap（两种形态）包装下游 *BindingError 后仍走 400，
// 消息保留包装前缀；替换为无关联的新 error 才落到 500；返回 nil 吞错则引擎不写响应。
func TestEngineErrorDispatch_WrappedChain(t *testing.T) {
	cases := []struct {
		name     string
		wrap     func(error) error
		wantCode int
		wantMsg  []string
	}{
		{"percent_w", func(err error) error { return fmt.Errorf("mw wrap: %w", err) },
			http.StatusBadRequest, []string{"mw wrap:", "n"}},
		{"errors_join", func(err error) error { return errors.Join(err, errors.New("extra")) },
			http.StatusBadRequest, []string{"n", "extra"}},
		{"custom_unwrap", func(err error) error { return &wrapErrSingle{inner: err} },
			http.StatusBadRequest, []string{"single:", "n"}},
		{"custom_unwrap_slice", func(err error) error { return &wrapErrMulti{inners: []error{errors.New("side"), err}} },
			http.StatusBadRequest, []string{"n"}},
		{"replaced", func(error) error { return errors.New("replaced") },
			http.StatusInternalServerError, []string{"internal server error"}},
		{"swallowed_nil", func(error) error { return nil }, http.StatusOK, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			router := NewRouter()
			router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
				return c.wrap(next(w, r))
			})
			router.GET("/wrap", func(_ context.Context, req wrapErrReq) (engineRes, error) {
				return engineRes{Message: "ok"}, nil
			})
			engine := NewEngine()
			engine.Router = router

			req := httptest.NewRequest(http.MethodGet, "/wrap?n=abc", nil)
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != c.wantCode {
				t.Fatalf("code = %d, want %d (body=%s)", rec.Code, c.wantCode, rec.Body.String())
			}
			body := rec.Body.String()
			for _, want := range c.wantMsg {
				if !strings.Contains(body, want) {
					t.Fatalf("body 应含 %q，实际 %s", want, body)
				}
			}
			if c.name == "swallowed_nil" && body != "" {
				t.Fatalf("吞错后引擎不写响应，body 应为空，实际 %s", body)
			}
			if c.name == "replaced" && strings.Contains(body, "mw wrap") {
				t.Fatalf("替换错误不应保留原文案，实际 %s", body)
			}
		})
	}

	t.Run("double_wrap_two_layers", func(t *testing.T) {
		router := NewRouter()
		router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
			return fmt.Errorf("outer: %w", next(w, r))
		})
		router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
			return fmt.Errorf("inner: %w", next(w, r))
		})
		router.GET("/wrap", func(_ context.Context, req wrapErrReq) (engineRes, error) {
			return engineRes{}, nil
		})
		engine := NewEngine()
		engine.Router = router
		req := httptest.NewRequest(http.MethodGet, "/wrap?n=abc", nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("两层 %%w 包装仍应 400，实际 %d", rec.Code)
		}
		for _, want := range []string{"outer:", "inner:"} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Fatalf("body 应含 %q，实际 %s", want, rec.Body.String())
			}
		}
	})

	t.Run("wrapped_validation_error", func(t *testing.T) {
		router := NewRouter()
		router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
			return fmt.Errorf("mw: %w", next(w, r))
		})
		router.GET("/ve", func(_ context.Context, _ engineReq) (engineRes, error) {
			return engineRes{}, NewValidationError("name", "must not be empty", nil)
		})
		engine := NewEngine()
		engine.Router = router
		req := httptest.NewRequest(http.MethodGet, "/ve", nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("包装后的 ValidationError 仍应 400，实际 %d", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "must not be empty") {
			t.Fatalf("body 应保留校验文案，实际 %s", rec.Body.String())
		}
	})
}

// TestDefaultCallbacks_ContentNegotiation 锁死 DOC-31：内容协商只作用于失败路径。
// 成功响应恒 application/json（Accept: text/html 也不变），400/404/500/panic 四条失败路径
// 在 Accept: text/html 下返回 text/html，在无 Accept 时返回 application/json。
func TestDefaultCallbacks_ContentNegotiation(t *testing.T) {
	router := NewRouter()
	router.GET("/ok", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "hi"}, nil
	})
	router.GET("/bad", func(_ context.Context, req wrapErrReq) (engineRes, error) {
		return engineRes{}, nil
	})
	router.GET("/err", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{}, errors.New("boom")
	})
	router.GET("/panic", func(_ context.Context, _ engineReq) (engineRes, error) {
		panic("boom")
	})
	engine := NewEngine()
	engine.Router = router

	cases := []struct {
		name     string
		path     string
		wantCode int
		wantHTML bool
	}{
		{"success", "/ok", http.StatusOK, false},
		{"binding_400", "/bad?n=abc", http.StatusBadRequest, true},
		{"notfound_404", "/missing", http.StatusNotFound, true},
		{"error_500", "/err", http.StatusInternalServerError, true},
		{"panic_500", "/panic", http.StatusInternalServerError, true},
	}
	for _, accept := range []string{"", "text/html"} {
		label := accept
		if label == "" {
			label = "no_accept"
		}
		for _, c := range cases {
			t.Run(label+"/"+c.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, c.path, nil)
				if accept != "" {
					req.Header.Set("Accept", accept)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				if rec.Code != c.wantCode {
					t.Fatalf("code = %d, want %d", rec.Code, c.wantCode)
				}
				wantCT := "application/json"
				if c.wantHTML && accept == "text/html" {
					wantCT = "text/html; charset=utf-8"
				}
				if got := rec.Header().Get("Content-Type"); got != wantCT {
					t.Fatalf("Content-Type = %q, want %q", got, wantCT)
				}
				if c.name == "success" {
					var res engineRes
					decodeData(t, rec, &res)
					if res.Message != "hi" {
						t.Fatalf("成功响应体应仍是统一 JSON 包装，实际 %+v", res)
					}
				}
			})
		}
	}
}
