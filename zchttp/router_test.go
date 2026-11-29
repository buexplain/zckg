package zchttp

import (
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type helloReq struct {
	Name string `json:"name"`
}
type helloRes struct {
	Message string `json:"message"`
}

func hello(_ context.Context, req helloReq) (helloRes, error) {
	return helloRes{Message: "Hello, " + req.Name}, nil
}

// TestBasic 验证根路径 "/" 静态路由的最小可用链路：GET / 命中 hello handler，
// 返回 HTTP 200，且 Name 未传时 Res 为 Message="Hello, "（确认空 Req 也走完整绑定与响应流程）。
func TestBasic(t *testing.T) {
	router := NewRouter()
	router.GET("/", hello)

	rec := serveRequest(t, router, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body: %s", rec.Code, rec.Body.String())
	}
	var res helloRes
	decodeData(t, rec, &res)
	if res.Message != "Hello, " {
		t.Fatalf("unexpected response message: %q, want %q", res.Message, "Hello, ")
	}
}

// helloPtr 使用结构体指针作为参数与返回值，验证指针类型支持
func helloPtr(_ context.Context, req *helloReq) (*helloRes, error) {
	return &helloRes{Message: "Hello, " + req.Name}, nil
}

// TestPointerHandler 验证 handler 可使用结构体指针作为 Req/Res
func TestPointerHandler(t *testing.T) {
	router := NewRouter()
	router.POST("/ptr", helloPtr)

	engine := NewEngine()
	engine.Router = router

	body := strings.NewReader(`{"name":"world"}`)
	req := httptest.NewRequest(http.MethodPost, "/ptr", body)
	rec := httptest.NewRecorder()

	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	var res helloRes
	decodeData(t, rec, &res)
	if res.Message != "Hello, world" {
		t.Fatalf("unexpected response message: %s", res.Message)
	}
}

// TestOnionMiddlewareOrder 验证洋葱模型中间件的执行顺序：
// 前置逻辑按注册顺序执行，handler 在最内层，后置逻辑按逆序执行
func TestOnionMiddlewareOrder(t *testing.T) {
	var order []string

	mwA := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "A-before")
		err := next(w, r)
		order = append(order, "A-after")
		return err
	}

	mwB := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "B-before")
		err := next(w, r)
		order = append(order, "B-after")
		return err
	}

	router := NewRouter()
	router.Use(mwA, mwB)
	router.POST("/test", func(ctx context.Context, req helloReq) (helloRes, error) {
		order = append(order, "handler")
		return helloRes{Message: "Hello, " + req.Name}, nil
	})

	engine := NewEngine()
	engine.Router = router

	body := strings.NewReader(`{"name":"world"}`)
	req := httptest.NewRequest(http.MethodPost, "/test", body)
	rec := httptest.NewRecorder()

	engine.ServeHTTP(rec, req)

	expected := []string{"A-before", "B-before", "handler", "B-after", "A-after"}
	if len(order) != len(expected) {
		t.Fatalf("execution order length mismatch: got %v, want %v", order, expected)
	}
	for i, v := range expected {
		if order[i] != v {
			t.Fatalf("execution order mismatch at index %d: got %q, want %q", i, order[i], v)
		}
	}

	var res helloRes
	decodeData(t, rec, &res)
	if res.Message != "Hello, world" {
		t.Fatalf("unexpected response message: %s", res.Message)
	}
}

// TestOnionMiddlewareShortCircuit 验证中间件不调用 next 时短路，后续中间件与 handler 不执行
func TestOnionMiddlewareShortCircuit(t *testing.T) {
	var order []string

	mwA := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "A-before")
		// 不调用 next，直接短路
		order = append(order, "A-after")
		return nil
	}

	mwB := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "B-before")
		err := next(w, r)
		order = append(order, "B-after")
		return err
	}

	router := NewRouter()
	router.Use(mwA, mwB)
	router.POST("/test", func(ctx context.Context, req helloReq) (helloRes, error) {
		order = append(order, "handler")
		return helloRes{Message: "Hello, " + req.Name}, nil
	})

	engine := NewEngine()
	engine.Router = router

	body := strings.NewReader(`{"name":"world"}`)
	req := httptest.NewRequest(http.MethodPost, "/test", body)
	rec := httptest.NewRecorder()

	engine.ServeHTTP(rec, req)

	// mwA 不调用 next，所以 mwB 和 handler 不应执行
	expected := []string{"A-before", "A-after"}
	if len(order) != len(expected) {
		t.Fatalf("execution order length mismatch: got %v, want %v", order, expected)
	}
	for i, v := range expected {
		if order[i] != v {
			t.Fatalf("execution order mismatch at index %d: got %q, want %q", i, order[i], v)
		}
	}
}

// TestOnionMiddlewareErrorPropagation 验证 handler 错误通过洋葱链向上传播，
// 中间件可拦截错误，未被拦截的错误最终由引擎返回 500
func TestOnionMiddlewareErrorPropagation(t *testing.T) {
	var capturedErr error

	mwA := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		err := next(w, r)
		if err != nil {
			capturedErr = err
		}
		return err
	}

	router := NewRouter()
	router.Use(mwA)
	router.POST("/test", func(ctx context.Context, req helloReq) (helloRes, error) {
		return helloRes{}, fmt.Errorf("handler error")
	})

	engine := NewEngine()
	engine.Router = router

	body := strings.NewReader(`{"name":"world"}`)
	req := httptest.NewRequest(http.MethodPost, "/test", body)
	rec := httptest.NewRecorder()

	engine.ServeHTTP(rec, req)

	if capturedErr == nil {
		t.Fatal("middleware should have captured the handler error")
	}
	if capturedErr.Error() != "handler error" {
		t.Fatalf("unexpected captured error: %v", capturedErr)
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", rec.Code)
	}
}

// ======== P0 补充测试 ========

// TestRouteConflictPanic 验证同一 method+path 注册两次时 panic 并包含冲突信息
func TestRouteConflictPanic(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic on route conflict, got none")
		}
		msg := fmt.Sprintf("%v", r)
		if !strings.Contains(msg, "route conflict") {
			t.Fatalf("panic message should contain 'route conflict', got: %s", msg)
		}
		if !strings.Contains(msg, "POST") || !strings.Contains(msg, "/dup") {
			t.Fatalf("panic message should contain method and path, got: %s", msg)
		}
	}()

	router := NewRouter()
	router.POST("/dup", hello)
	router.POST("/dup", hello) // 重复注册，应 panic
}

// TestSamePathDifferentMethodNoConflict 验证相同路径不同方法不冲突
func TestSamePathDifferentMethodNoConflict(t *testing.T) {
	router := NewRouter()
	router.GET("/api", hello)
	router.POST("/api", hello)
	router.PUT("/api", hello)
	router.DELETE("/api", hello)
	// 无 panic 即通过
}

// TestGroupPrefixConcat 验证 Group 路由前缀拼接正确
func TestGroupPrefixConcat(t *testing.T) {
	router := NewRouter()
	api := router.Group("/api")
	api.GET("/users", hello)
	api.POST("/users", hello)

	engine := NewEngine()
	engine.Router = router

	// GET /api/users 应可达
	req := httptest.NewRequest(http.MethodGet, "/api/users?name=test", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/users expected 200, got %d", rec.Code)
	}

	// POST /api/users 应可达
	body := strings.NewReader(`{"name":"test"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/users", body)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/users expected 200, got %d", rec.Code)
	}

	// GET /users（无前缀）应 404
	req = httptest.NewRequest(http.MethodGet, "/users?name=test", nil)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /users expected 404, got %d", rec.Code)
	}
}

// TestNestedSubGroup 验证嵌套子分组前缀叠加
func TestNestedSubGroup(t *testing.T) {
	router := NewRouter()
	api := router.Group("/api")
	v1 := api.Group("/v1")
	v1.GET("/items", hello)

	engine := NewEngine()
	engine.Router = router

	// GET /api/v1/items 应可达
	req := httptest.NewRequest(http.MethodGet, "/api/v1/items?name=test", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/items expected 200, got %d", rec.Code)
	}

	// GET /api/items 应 404
	req = httptest.NewRequest(http.MethodGet, "/api/items?name=test", nil)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/items expected 404, got %d", rec.Code)
	}
}

// TestGroupPathWithoutLeadingSlash 验证分组、子分组和路由路径均可省略前导斜杠，
// 拼接结果仍为具有段边界的 /api/v1/items，而不是直接连接成错误路径。
func TestGroupPathWithoutLeadingSlash(t *testing.T) {
	router := NewRouter()
	router.Group("api").Group("v1").GET("items", hello)

	rec := serveRequest(t, router, http.MethodGet, "/api/v1/items?name=test", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/items expected 200, got %d", rec.Code)
	}
}

// TestGroupMiddlewareWithGlobalMiddleware 验证全局中间件 + 分组中间件的叠加顺序
func TestGroupMiddlewareWithGlobalMiddleware(t *testing.T) {
	var order []string

	globalMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "global-before")
		err := next(w, r)
		order = append(order, "global-after")
		return err
	}

	groupMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "group-before")
		err := next(w, r)
		order = append(order, "group-after")
		return err
	}

	router := NewRouter()
	router.Use(globalMW)
	api := router.Group("/api", groupMW)
	api.POST("/action", func(ctx context.Context, req helloReq) (helloRes, error) {
		order = append(order, "handler")
		return helloRes{Message: req.Name}, nil
	})

	engine := NewEngine()
	engine.Router = router

	body := strings.NewReader(`{"name":"test"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/action", body)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	// 全局在外层，分组在内层
	expected := []string{"global-before", "group-before", "handler", "group-after", "global-after"}
	if len(order) != len(expected) {
		t.Fatalf("execution order = %v, want %v", order, expected)
	}
	for i, v := range expected {
		if order[i] != v {
			t.Fatalf("order[%d] = %q, want %q", i, order[i], v)
		}
	}
}

// TestNestedGroupMiddlewareInheritance 验证子分组继承父分组中间件
func TestNestedGroupMiddlewareInheritance(t *testing.T) {
	var order []string

	parentMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "parent")
		return next(w, r)
	}
	childMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "child")
		return next(w, r)
	}

	router := NewRouter()
	api := router.Group("/api", parentMW)
	v1 := api.Group("/v1", childMW)
	v1.POST("/run", func(ctx context.Context, req helloReq) (helloRes, error) {
		order = append(order, "handler")
		return helloRes{}, nil
	})

	engine := NewEngine()
	engine.Router = router

	body := strings.NewReader(`{"name":"x"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/run", body)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	expected := []string{"parent", "child", "handler"}
	if len(order) != len(expected) {
		t.Fatalf("order = %v, want %v", order, expected)
	}
	for i, v := range expected {
		if order[i] != v {
			t.Fatalf("order[%d] = %q, want %q", i, order[i], v)
		}
	}
}

// TestAllHTTPMethods 验证所有 HTTP 方法均可注册并正确路由
func TestAllHTTPMethods(t *testing.T) {
	router := NewRouter()
	router.GET("/m", hello)
	router.POST("/m", hello)
	router.PUT("/m", hello)
	router.DELETE("/m", hello)
	router.PATCH("/m", hello)
	router.HEAD("/m", hello)
	router.OPTIONS("/m", hello)
	router.CONNECT("/m", hello)
	router.TRACE("/m", hello)

	engine := NewEngine()
	engine.Router = router

	methods := []string{
		http.MethodGet, http.MethodPost, http.MethodPut,
		http.MethodDelete, http.MethodPatch, http.MethodHead,
		http.MethodOptions, http.MethodConnect, http.MethodTrace,
	}

	for _, method := range methods {
		var req *http.Request
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete {
			req = httptest.NewRequest(method, "/m?name=test", nil)
		} else {
			req = httptest.NewRequest(method, "/m", strings.NewReader(`{"name":"test"}`))
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s /m expected 200, got %d", method, rec.Code)
		}
	}
}

// TestAny 验证 Router.Any 与 RouterGroup.Any 均为全部 9 个受支持的方法注册路由，
// 分组版本同时拼接前缀；不受支持的自定义方法不被注册。
func TestAny(t *testing.T) {
	cases := []struct {
		name     string
		target   string
		register func(*Router)
	}{
		{"Router", "/any", func(r *Router) { r.Any("/any", hello) }},
		{"RouterGroup", "/api/any", func(r *Router) { r.Group("/api").Any("/any", hello) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter()
			tc.register(router)
			engine := NewEngine()
			engine.Router = router

			for _, method := range allHTTPMethods {
				t.Run(method, func(t *testing.T) {
					target := tc.target
					var body io.Reader
					if method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete {
						target += "?name=test"
					} else {
						body = strings.NewReader(`{"name":"test"}`)
					}
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, httptest.NewRequest(method, target, body))
					if rec.Code != http.StatusOK {
						t.Fatalf("%s %s expected 200, got %d", method, target, rec.Code)
					}
				})
			}

			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest("PROPFIND", tc.target, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("PROPFIND %s expected 404, got %d", tc.target, rec.Code)
			}
		})
	}
}

// TestAnyRegistrationIsAtomic 验证 Router.Any 与 RouterGroup.Any 遇到任一方法冲突时，
// 不会把冲突前已预检通过的方法残留到真实路由树或顺序索引中。
func TestAnyRegistrationIsAtomic(t *testing.T) {
	cases := []struct {
		name     string
		path     string
		register func(*Router)
	}{
		{name: "Router", path: "/atomic", register: func(r *Router) { r.Any("/atomic", hello) }},
		{name: "RouterGroup", path: "/api/atomic", register: func(r *Router) { r.Group("/api").Any("atomic", hello) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter()
			router.POST(tc.path, hello)

			expectPanicContains(t, []string{"route conflict", http.MethodPost, tc.path}, func() {
				tc.register(router)
			})

			if len(router.routes) != 1 {
				t.Fatalf("route record count = %d, want 1 after failed Any", len(router.routes))
			}
			for _, method := range allHTTPMethods {
				entry, _ := router.match(method, tc.path)
				if method == http.MethodPost {
					if entry == nil {
						t.Fatal("pre-existing POST route was lost")
					}
					continue
				}
				if entry != nil {
					t.Fatalf("failed Any left a residual %s route", method)
				}
			}
		})
	}
}

// ======== P1 补充测试 ======

// TestNormalizePrefix 验证 normalizePrefix 规范化逻辑
func TestNormalizePrefix(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"", ""},
		{"/", ""},
		{"api", "/api"},
		{"/api", "/api"},
		{"/api/", "/api"},
		{"api/", "/api"},
		{"/api/v1/", "/api/v1"},
	}
	for _, c := range cases {
		got := normalizePrefix(c.input)
		if got != c.want {
			t.Errorf("normalizePrefix(%q) = %q, want %q", c.input, got, c.want)
		}
	}
}

// TestNormalizePath 验证 normalizePath 规范化逻辑
func TestNormalizePath(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"", "/"},
		{"/", "/"},
		{"/hello", "/hello"},
		{"/hello/", "/hello"},
		{"/hello/world/", "/hello/world"},
		{"hello", "/hello"},
		{"hello/", "/hello"},
		{"hello/world", "/hello/world"},
		{"//", "/"},
	}
	for _, c := range cases {
		got := normalizePath(c.input)
		if got != c.want {
			t.Errorf("normalizePath(%q) = %q, want %q", c.input, got, c.want)
		}
	}
}

// TestRouteWithoutLeadingSlash 验证无前导斜杠的路径注册后可被正常匹配：
// r.URL.Path 永远以 "/" 开头，若注册键不补前导斜杠则路由永不命中
func TestRouteWithoutLeadingSlash(t *testing.T) {
	router := NewRouter()
	router.GET("hello", hello)

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodGet, "/hello?name=world", nil)
	rec := httptest.NewRecorder()

	engine.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("route registered without leading slash never matches: status = %d, want 200", rec.Code)
	}
	var res helloRes
	decodeData(t, rec, &res)
	if res.Message != "Hello, world" {
		t.Fatalf("unexpected response message: %s", res.Message)
	}
}

// TestInvalidHandlerPanic 验证注册无效签名的 handler 时 panic
func TestInvalidHandlerPanic(t *testing.T) {
	cases := []struct {
		name    string
		handler any
	}{
		{"nil handler", nil},
		{"string handler", "not a func"},
		{"wrong args count", func() {}},
		{"wrong return count", func(ctx context.Context, req helloReq) helloRes { return helloRes{} }},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for handler %v, got none", c.name)
				}
			}()
			router := NewRouter()
			router.POST("/bad", c.handler)
		})
	}
}

// TestUseChainingRouter 验证 Router.Use 链式调用返回 *Router
func TestUseChainingRouter(t *testing.T) {
	mw := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}

	router := NewRouter()
	result := router.Use(mw).Use(mw)
	if result != router {
		t.Fatal("Use() should return the same *Router for chaining")
	}
}

// TestUseChainingGroup 验证 RouterGroup.Use 链式调用返回 *RouterGroup
func TestUseChainingGroup(t *testing.T) {
	mw := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}

	router := NewRouter()
	group := router.Group("/api")
	result := group.Use(mw).Use(mw)
	if result != group {
		t.Fatal("RouterGroup.Use() should return the same *RouterGroup for chaining")
	}
}

// TestGroupUseOnlyAffectsSubsequentRoutes 验证 Group.Use 只对此后注册的路由生效
func TestGroupUseOnlyAffectsSubsequentRoutes(t *testing.T) {
	var order []string

	lateMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "late")
		return next(w, r)
	}

	router := NewRouter()
	api := router.Group("/api")

	// 先注册路由，再追加中间件
	api.POST("/before", func(ctx context.Context, req helloReq) (helloRes, error) {
		order = append(order, "handler-before")
		return helloRes{}, nil
	})
	api.Use(lateMW)
	api.POST("/after", func(ctx context.Context, req helloReq) (helloRes, error) {
		order = append(order, "handler-after")
		return helloRes{}, nil
	})

	engine := NewEngine()
	engine.Router = router

	// /api/before：注册时中间件链未含 lateMW
	order = nil
	body := strings.NewReader(`{"name":"x"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/before", body)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	for _, v := range order {
		if v == "late" {
			t.Fatal("/api/before should NOT have lateMW")
		}
	}

	// /api/after：注册时中间件链已含 lateMW
	order = nil
	body = strings.NewReader(`{"name":"x"}`)
	req = httptest.NewRequest(http.MethodPost, "/api/after", body)
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	foundLate := false
	for _, v := range order {
		if v == "late" {
			foundLate = true
		}
	}
	if !foundLate {
		t.Fatal("/api/after should have lateMW")
	}
}

// TestParentGroupLateMiddlewareAffectsLaterChildRoutes 验证子组创建后父组追加的中间件
// 会进入之后注册的子路由，但不会追溯修改此前已注册路由的中间件快照。
func TestParentGroupLateMiddlewareAffectsLaterChildRoutes(t *testing.T) {
	var order []string
	parentMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "parent")
		return next(w, r)
	}
	childMW := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		order = append(order, "child")
		return next(w, r)
	}
	handler := func(_ context.Context, _ helloReq) (helloRes, error) {
		order = append(order, "handler")
		return helloRes{}, nil
	}

	router := NewRouter()
	parent := router.Group("/api")
	child := parent.Group("/v1", childMW)
	child.GET("/before", handler)
	parent.Use(parentMW)
	child.GET("/after", handler)

	order = nil
	before := serveRequest(t, router, http.MethodGet, "/api/v1/before", "")
	if before.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/before expected 200, got %d", before.Code)
	}
	if got, want := strings.Join(order, ","), "child,handler"; got != want {
		t.Fatalf("before route order = %q, want %q", got, want)
	}

	order = nil
	after := serveRequest(t, router, http.MethodGet, "/api/v1/after", "")
	if after.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/after expected 200, got %d", after.Code)
	}
	if got, want := strings.Join(order, ","), "parent,child,handler"; got != want {
		t.Fatalf("after route order = %q, want %q", got, want)
	}
}

// recordingMiddleware 返回一个把 name-before / name-after 写入 order 的中间件，
// 供路由级中间件的顺序、隔离与快照类用例复用。
func recordingMiddleware(order *[]string, name string) MiddlewareHandler {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		*order = append(*order, name+"-before")
		err := next(w, r)
		*order = append(*order, name+"-after")
		return err
	}
}

// TestRouteMiddlewareChainOrder 验证路由级中间件位于全局与分组中间件之后（链的最内层）：
// 前置顺序为 全局 → 父组 → 子组 → 路由级 → handler，后置顺序完全相反。
func TestRouteMiddlewareChainOrder(t *testing.T) {
	var order []string
	router := NewRouter()
	router.Use(recordingMiddleware(&order, "global"))
	parent := router.Group("/api", recordingMiddleware(&order, "parent"))
	child := parent.Group("/v1", recordingMiddleware(&order, "child"))
	child.POST("/run", func(_ context.Context, _ helloReq) (helloRes, error) {
		order = append(order, "handler")
		return helloRes{}, nil
	}, recordingMiddleware(&order, "route"))

	rec := serveRequest(t, router, http.MethodPost, "/api/v1/run", `{"name":"x"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	want := []string{
		"global-before", "parent-before", "child-before", "route-before", "handler",
		"route-after", "child-after", "parent-after", "global-after",
	}
	if got := strings.Join(order, ","); got != strings.Join(want, ",") {
		t.Fatalf("route middleware chain order = %q, want %q", got, strings.Join(want, ","))
	}
}

// TestRouteMiddlewareScopeIsolation 验证路由级中间件只作用于注册它的那条路由：
// 同组的其他路径、同路径的其他方法都不执行它。
func TestRouteMiddlewareScopeIsolation(t *testing.T) {
	var calls []string
	routeMW := func(_ context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		calls = append(calls, r.Method+" "+r.URL.Path)
		return next(w, r)
	}

	router := NewRouter()
	api := router.Group("/api")
	api.GET("/with", hello, routeMW)
	api.GET("/without", hello)
	api.POST("/with", hello)

	cases := []struct {
		method, target, body string
		wantMW               bool
	}{
		{http.MethodGet, "/api/with?name=x", "", true},
		{http.MethodGet, "/api/without?name=x", "", false},
		{http.MethodPost, "/api/with", `{"name":"x"}`, false},
	}
	for _, tc := range cases {
		calls = nil
		rec := serveRequest(t, router, tc.method, tc.target, tc.body)
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s expected 200, got %d", tc.method, tc.target, rec.Code)
			continue
		}
		if got := len(calls) == 1; got != tc.wantMW {
			t.Errorf("%s %s: route middleware executed = %t, want %t; calls=%v", tc.method, tc.target, got, tc.wantMW, calls)
		}
	}
}

// TestRouteMiddlewareSnapshotAfterRegistration 验证路由级中间件在注册时快照：
// 注册后修改调用方切片、向 Router 追加全局中间件，都不会改变已注册路由的链。
func TestRouteMiddlewareSnapshotAfterRegistration(t *testing.T) {
	var order []string
	router := NewRouter()
	middlewares := []MiddlewareHandler{recordingMiddleware(&order, "route-a")}
	router.GET("/snap", hello, middlewares...)
	middlewares[0] = recordingMiddleware(&order, "route-b")
	router.Use(recordingMiddleware(&order, "late-global"))

	rec := serveRequest(t, router, http.MethodGet, "/snap?name=x", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d, body=%s", rec.Code, rec.Body.String())
	}
	if got, want := strings.Join(order, ","), "route-a-before,route-a-after"; got != want {
		t.Fatalf("registered route chain = %q, want %q (slice mutation and late Use must not affect it)", got, want)
	}
}

// TestRouteMiddlewareAny 验证 Any 注册的路由级中间件对全部 9 个方法生效，且每个请求只执行一次。
func TestRouteMiddlewareAny(t *testing.T) {
	calls := 0
	mw := func(_ context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		calls++
		return next(w, r)
	}

	cases := []struct {
		name     string
		target   string
		register func(*Router)
	}{
		{"Router", "/any-mw", func(r *Router) { r.Any("/any-mw", hello, mw) }},
		{"RouterGroup", "/api/any-mw", func(r *Router) { r.Group("/api").Any("/any-mw", hello, mw) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := NewRouter()
			tc.register(router)
			for _, method := range allHTTPMethods {
				t.Run(method, func(t *testing.T) {
					calls = 0
					target := tc.target
					var body string
					if method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete {
						target += "?name=x"
					} else {
						body = `{"name":"x"}`
					}
					rec := serveRequest(t, router, method, target, body)
					if rec.Code != http.StatusOK {
						t.Fatalf("%s %s expected 200, got %d", method, target, rec.Code)
					}
					if calls != 1 {
						t.Fatalf("%s %s route middleware executed %d times, want 1", method, target, calls)
					}
				})
			}
		})
	}
}

// TestRouteMiddlewareShortCircuit 验证路由级中间件不调用 next 时可短路：
// handler 不执行，响应由该中间件写出。
func TestRouteMiddlewareShortCircuit(t *testing.T) {
	handlerCalls := 0
	router := NewRouter()
	router.GET("/short", func(_ context.Context, _ helloReq) (helloRes, error) {
		handlerCalls++
		return helloRes{}, nil
	}, func(_ context.Context, w http.ResponseWriter, _ *http.Request, _ NextFunc) error {
		w.WriteHeader(http.StatusUnauthorized)
		return nil
	})

	rec := serveRequest(t, router, http.MethodGet, "/short", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 written by route middleware, got %d", rec.Code)
	}
	if handlerCalls != 0 {
		t.Fatalf("handler executed %d times, want 0 (route middleware short-circuited)", handlerCalls)
	}
}

// TestRouteMiddlewareEquivalentToEmptyPrefixGroup 验证路由级中间件与"空前缀分组中间件"等价：
// 两种注册方式产生相同的执行序列与响应，说明路由级中间件位于与分组中间件相同的位置。
func TestRouteMiddlewareEquivalentToEmptyPrefixGroup(t *testing.T) {
	run := func(register func(*Router, MiddlewareHandler)) []string {
		var order []string
		router := NewRouter()
		register(router, recordingMiddleware(&order, "mw"))
		rec := serveRequest(t, router, http.MethodGet, "/same?name=x", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		return order
	}

	routeLevel := run(func(r *Router, mw MiddlewareHandler) {
		r.GET("/same", hello, mw)
	})
	groupLevel := run(func(r *Router, mw MiddlewareHandler) {
		r.Group("").GET("/same", hello, mw)
	})
	if !reflect.DeepEqual(routeLevel, groupLevel) {
		t.Fatalf("route-level chain = %v, empty-prefix group chain = %v; want identical", routeLevel, groupLevel)
	}
	if got, want := strings.Join(routeLevel, ","), "mw-before,mw-after"; got != want {
		t.Fatalf("execution order = %q, want %q", got, want)
	}
}

// TestRouterGroupAllHTTPMethods 验证 RouterGroup 的所有 HTTP 方法快捷注册
func TestRouterGroupAllHTTPMethods(t *testing.T) {
	router := NewRouter()
	api := router.Group("/api")
	api.GET("/m", hello)
	api.POST("/m", hello)
	api.PUT("/m", hello)
	api.DELETE("/m", hello)
	api.PATCH("/m", hello)
	api.HEAD("/m", hello)
	api.OPTIONS("/m", hello)
	api.CONNECT("/m", hello)
	api.TRACE("/m", hello)

	engine := NewEngine()
	engine.Router = router

	methods := []string{
		http.MethodGet, http.MethodPost, http.MethodPut,
		http.MethodDelete, http.MethodPatch, http.MethodHead,
		http.MethodOptions, http.MethodConnect, http.MethodTrace,
	}

	for _, method := range methods {
		var req *http.Request
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete {
			req = httptest.NewRequest(method, "/api/m?name=test", nil)
		} else {
			req = httptest.NewRequest(method, "/api/m", strings.NewReader(`{"name":"test"}`))
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("RouterGroup %s /api/m expected 200, got %d", method, rec.Code)
		}
	}
}

// TestMiddlewareNextCalledTwice 验证中间件重复调用 next(w, r) 时下游链与 handler 只执行一次：
// 若无保护，handler 会被重复执行，写库等业务副作用重复触发且完全静默
func TestMiddlewareNextCalledTwice(t *testing.T) {
	var handlerCalls int
	var secondErr error

	mw := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		if err := next(w, r); err != nil {
			return err
		}
		// 模拟误写：重复调用 next(w, r)
		secondErr = next(w, r)
		return nil
	}

	router := NewRouter()
	router.Use(mw)
	router.POST("/twice", func(ctx context.Context, req helloReq) (helloRes, error) {
		handlerCalls++
		return helloRes{Message: "ok"}, nil
	})

	engine := NewEngine()
	engine.Router = router

	req := httptest.NewRequest(http.MethodPost, "/twice", strings.NewReader(`{"name":"x"}`))
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	if handlerCalls != 1 {
		t.Fatalf("handler executed %d times, want 1 (duplicate next(w, r) re-runs downstream chain)", handlerCalls)
	}
	if secondErr == nil {
		t.Fatal("second next(w, r) call should return error instead of silently re-running downstream")
	}
}

// ======== 路由参数：注册期校验 ========

// TestParamRouteInvalidSyntaxPanic 验证参数路由路径语法非法时注册 panic
func TestParamRouteInvalidSyntaxPanic(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		errPart string
	}{
		{"digit-leading name", "/p/{1id}", "invalid parameter name"},
		{"empty name", "/p/{}", "invalid parameter name"},
		{"param mixed with literal", "/p/abc{id}", "invalid parameter segment"},
		{"optional syntax unsupported", "/p/{post_id?}", "optional parameter syntax"},
		{"duplicate name", "/p/{post_id}/{post_id}", "duplicate parameter name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expectPanicContains(t, []string{"invalid route path", c.errPart}, func() {
				router := NewRouter()
				router.GET(c.path, paramEcho)
			})
		})
	}
}

// TestParamRouteNoFieldPanic 验证参数名在 Req 中无对应字段时注册 panic
func TestParamRouteNoFieldPanic(t *testing.T) {
	expectPanicContains(t, []string{"{nope}", "no corresponding field", "helloReq"}, func() {
		router := NewRouter()
		router.GET("/p/{nope}", hello)
	})
}

// TestCatchAllRouteNoFieldPanic 验证通配尾段与普通路径参数同样受字段强约束：
// {nope...} 在 Req 中无对应字段时注册 panic，消息含参数名、路由模板与 Req 类型名
func TestCatchAllRouteNoFieldPanic(t *testing.T) {
	expectPanicContains(t, []string{"{nope}", "/p/{nope...}", "no corresponding field", "helloReq"}, func() {
		router := NewRouter()
		router.GET("/p/{nope...}", hello)
	})
}

// TestKeepRawBodyFileFieldPanic 验证 Req 嵌入 KeepRawBody 同时声明上传文件字段
// （*multipart.FileHeader 及其切片）时注册 panic：文件只能来自 multipart 请求体，与不读取请求体的声明矛盾
func TestKeepRawBodyFileFieldPanic(t *testing.T) {
	type rawFileReq struct {
		KeepRawBody
		File *multipart.FileHeader `json:"file"`
	}
	type rawFilesReq struct {
		KeepRawBody
		Files []*multipart.FileHeader `json:"files"`
	}
	type rawRes struct{}
	expectPanicContains(t, []string{"KeepRawBody", "rawFileReq", `upload file field "File"`}, func() {
		router := NewRouter()
		router.POST("/raw", func(_ context.Context, _ rawFileReq) (rawRes, error) { return rawRes{}, nil })
	})
	expectPanicContains(t, []string{"KeepRawBody", "rawFilesReq", `upload file field "Files"`}, func() {
		router := NewRouter()
		router.POST("/raw", func(_ context.Context, _ rawFilesReq) (rawRes, error) { return rawRes{}, nil })
	})
}

// TestMultiSlashRoutePanic 验证显式注册多斜杠路径时注册 panic：
// 基数树按 "/" 逐段切分，空段无法表达（//a、/a//b 均含空段）。
// 请求侧多斜杠（注册 /a/b、请求 /a//b）不受影响，仍 404；参数段对空段的处理见 TestParamRouteEmptySegmentNotFound。
func TestMultiSlashRoutePanic(t *testing.T) {
	cases := []string{"//a", "/a//b"}
	for _, p := range cases {
		expectPanicContains(t, []string{"invalid route path", "empty path segment"}, func() {
			router := NewRouter()
			router.GET(p, hello)
		})
	}
}

// TestMatch_UnknownMethod 覆盖 trees 中无对应 method 时直接返回 nil 的分支
func TestMatch_UnknownMethod(t *testing.T) {
	router := NewRouter()
	entry, vals := router.match("FOO", "/a/b")
	if entry != nil || vals != nil {
		t.Fatalf("expected nil for unknown method, got %v %v", entry, vals)
	}
	// 未初始化 trees 的 Router（root 为 nil）同样安全返回 nil
	bare := &Router{}
	entry, vals = bare.match(http.MethodGet, "/a/b")
	if entry != nil || vals != nil {
		t.Fatalf("expected nil for bare router, got %v %v", entry, vals)
	}
	// 根路径 "/" 归一化为空串且无终点路由时应未命中
	entry, vals = router.match(http.MethodGet, "/")
	if entry != nil || vals != nil {
		t.Fatalf("expected nil for root path, got %v %v", entry, vals)
	}
}

// TestParamRouteOptionalSyntaxPanic 锁死可选参数语法不再支持：注册期 panic 并提示
// 显式注册短路由与 {name} 路由，而不是继续提供隐式零段匹配。
func TestParamRouteOptionalSyntaxPanic(t *testing.T) {
	type optReq struct {
		ID string `json:"id"`
	}
	type optRes struct{}
	h := func(_ context.Context, req optReq) (optRes, error) {
		return optRes{}, nil
	}
	expectPanicContains(t, []string{"invalid route path", "optional parameter syntax", "{id?}", "register the shorter route"}, func() {
		router := NewRouter()
		router.GET("/opt/{id?}", h)
	})
}

// TestParamRouteFileFieldPanic 验证参数绑定目标为文件字段时注册 panic
func TestParamRouteFileFieldPanic(t *testing.T) {
	type fileParamReq struct {
		File *multipart.FileHeader `json:"file"`
	}
	type fileParamRes struct{}
	handler := func(_ context.Context, req fileParamReq) (fileParamRes, error) {
		return fileParamRes{}, nil
	}
	expectPanicContains(t, []string{"{file}", "cannot bind to file field"}, func() {
		router := NewRouter()
		router.GET("/p/{file}", handler)
	})
}

// TestParamRouteEmptySegmentNotFound 端到端锁死参数段不匹配空段：注册 /c7/{x}/b（x 标注 nonzero）后，
// 请求 /c7//b 返回 404 而非命中路由后以 x="" 进入校验返回 400；非空段 /c7/v/b 正常命中并绑定。
func TestParamRouteEmptySegmentNotFound(t *testing.T) {
	type emptySegReq struct {
		X string `json:"x" nonzero:"true"`
	}
	type emptySegRes struct {
		X string `json:"x"`
	}
	router := NewRouter()
	router.GET("/c7/{x}/b", func(_ context.Context, req emptySegReq) (emptySegRes, error) {
		return emptySegRes{X: req.X}, nil
	})
	if rec := serveRequest(t, router, http.MethodGet, "/c7//b", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /c7//b status = %d, want 404, body = %s", rec.Code, rec.Body.String())
	}
	rec := serveRequest(t, router, http.MethodGet, "/c7/v/b", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"x":"v"`) {
		t.Fatalf("GET /c7/v/b status = %d, body = %s, want 200 with x=v", rec.Code, rec.Body.String())
	}
}

// ======== splitPathSegments / parseRoutePath 单元测试 ========

func TestSplitPathSegments(t *testing.T) {
	cases := []struct {
		input string
		want  []string
	}{
		{"/", nil},
		{"/a", []string{"a"}},
		{"/a/b", []string{"a", "b"}},
		{"/posts/{post_id}", []string{"posts", "{post_id}"}},
	}
	for _, c := range cases {
		got := splitPathSegments(c.input)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("splitPathSegments(%q) = %v, want %v", c.input, got, c.want)
		}
	}
}

func TestParseRoutePathValid(t *testing.T) {
	segments, err := parseRoutePath("/posts/{post_id}/comments/{comment_id}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []routeSegment{
		{literal: "posts"},
		{name: "post_id", isParam: true},
		{literal: "comments"},
		{name: "comment_id", isParam: true},
	}
	if !reflect.DeepEqual(segments, want) {
		t.Fatalf("segments = %+v, want %+v", segments, want)
	}
}

func TestParseRoutePathInvalid(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		errPart string
	}{
		{"invalid name starts with digit", "/p/{1id}", "invalid parameter name"},
		{"empty name", "/p/{}", "invalid parameter name"},
		{"invalid char in name", "/p/{a-b}", "invalid parameter name"},
		{"param not whole segment prefix", "/p/abc{id}", "invalid parameter segment"},
		{"param not whole segment suffix", "/p/{id}x", "invalid parameter segment"},
		{"unbalanced braces", "/p/{id", "invalid parameter segment"},
		{"optional syntax", "/p/{a?}", "optional parameter syntax"},
		{"optional after required", "/p/{a}/{b?}", "optional parameter syntax"},
		{"duplicate param name", "/p/{a}/{a}", "duplicate parameter name"},
		{"empty segment", "/p//{a}", "empty path segment"},
		{"param after catch-all", "/p/{rest...}/{b}", "not allowed after catch-all"},
		{"static after catch-all", "/p/{rest...}/x", "not allowed after catch-all"},
		{"optional then catch-all suffix", "/p/{a?...}", `invalid parameter name "a?"`},
		{"catch-all then optional suffix", "/p/{a...?}", "optional parameter syntax"},
		{"catch-all without name", "/p/{...}", `invalid parameter name ""`},
		{"catch-all not whole segment", "/p/x{a...}", "{name...}"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := parseRoutePath(c.path)
			if err == nil {
				t.Fatalf("expected error containing %q for path %q, got nil", c.errPart, c.path)
			}
			if !strings.Contains(err.Error(), c.errPart) {
				t.Fatalf("error should contain %q, got: %v", c.errPart, err)
			}
		})
	}
}

// TestParseRoutePathCatchAllValid 验证通配尾段 {name...} 解析为 isParam=true、catchAll=true；
// 覆盖单独使用、跟在必选参数后、根路径三种合法位置
func TestParseRoutePathCatchAllValid(t *testing.T) {
	cases := []struct {
		name string
		path string
		want []routeSegment
	}{
		{"alone after static", "/dify/{rest...}", []routeSegment{
			{literal: "dify"},
			{name: "rest", isParam: true, catchAll: true},
		}},
		{"after required param", "/a/{x}/{rest...}", []routeSegment{
			{literal: "a"},
			{name: "x", isParam: true},
			{name: "rest", isParam: true, catchAll: true},
		}},
		{"root", "/{rest...}", []routeSegment{
			{name: "rest", isParam: true, catchAll: true},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			segments, err := parseRoutePath(c.path)
			if err != nil {
				t.Fatalf("parseRoutePath(%q) unexpected error: %v", c.path, err)
			}
			if !reflect.DeepEqual(segments, c.want) {
				t.Fatalf("segments = %+v, want %+v", segments, c.want)
			}
		})
	}
}

// TestJoinGroupPath 以判定表锁定分组路径拼接：空前缀（根分组）在 path 为 "/" 时返回 "/"、
// 否则返回路径本身；非空前缀与路径拼接，且前缀自身先归一化（前导 "/"、去尾 "/"）。
func TestJoinGroupPath(t *testing.T) {
	cases := []struct {
		prefix, path, want string
	}{
		{"", "/", "/"},
		{"/", "/", "/"},
		{"/api", "/", "/api"},
		{"", "/users", "/users"},
		{"/api", "/users", "/api/users"},
		{"/api/", "users", "/api/users"},
	}
	for _, tc := range cases {
		t.Run(tc.prefix+"+"+tc.path, func(t *testing.T) {
			if got := joinGroupPath(tc.prefix, tc.path); got != tc.want {
				t.Errorf("joinGroupPath(%q,%q)=%q want %q", tc.prefix, tc.path, got, tc.want)
			}
		})
	}
}
