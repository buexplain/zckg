package zchttp

import (
	"bytes"
	"context"
	"log/slog"
	"mime/multipart"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ========== 测试辅助类型 ==========

type testRes struct {
	Message string `json:"message"`
}

// ========== 错误场景测试 ==========

func TestBuildEntry_NilHandler(t *testing.T) {
	_, err := buildEntry(nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for nil handler")
	}
	if !strings.Contains(err.Error(), "must not be nil") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_NonFuncHandler 验证 handler 不是函数时 buildEntry 返回含 "must be a function" 的错误。
func TestBuildEntry_NonFuncHandler(t *testing.T) {
	_, err := buildEntry("not a function", nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for non-function handler")
	}
	if !strings.Contains(err.Error(), "must be a function") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_WrongNumIn_Zero 验证 handler 入参为 0 个时返回含 "exactly two arguments" 的错误。
func TestBuildEntry_WrongNumIn_Zero(t *testing.T) {
	fn := func() (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with 0 inputs")
	}
	if !strings.Contains(err.Error(), "exactly two arguments") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_WrongNumIn_One 验证 handler 入参为 1 个时返回含 "exactly two arguments" 的错误。
func TestBuildEntry_WrongNumIn_One(t *testing.T) {
	fn := func(ctx context.Context) (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with 1 input")
	}
	if !strings.Contains(err.Error(), "exactly two arguments") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_WrongNumIn_Three 验证 handler 入参为 3 个时返回含 "exactly two arguments" 的错误。
func TestBuildEntry_WrongNumIn_Three(t *testing.T) {
	fn := func(ctx context.Context, req testReq, extra int) (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with 3 inputs")
	}
	if !strings.Contains(err.Error(), "exactly two arguments") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_FirstArgNotContext 验证 handler 首参不是 context.Context 时返回含 "first argument" 的错误。
func TestBuildEntry_FirstArgNotContext(t *testing.T) {
	fn := func(s string, req testReq) (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with non-context first arg")
	}
	if !strings.Contains(err.Error(), "first argument") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_SecondArgNotStruct_String 验证 handler 次参为 string（非结构体）时返回含 "second argument" 的错误。
func TestBuildEntry_SecondArgNotStruct_String(t *testing.T) {
	fn := func(ctx context.Context, name string) (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with non-struct second arg")
	}
	if !strings.Contains(err.Error(), "second argument") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_SecondArgNotStruct_Int 验证 handler 次参为 int（非结构体）时返回含 "second argument" 的错误。
func TestBuildEntry_SecondArgNotStruct_Int(t *testing.T) {
	fn := func(ctx context.Context, n int) (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with int second arg")
	}
	if !strings.Contains(err.Error(), "second argument") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_SecondArgNotStruct_Map 验证 handler 次参为 map（非结构体）时返回含 "second argument" 的错误。
func TestBuildEntry_SecondArgNotStruct_Map(t *testing.T) {
	fn := func(ctx context.Context, m map[string]any) (testRes, error) { return testRes{}, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with map second arg")
	}
	if !strings.Contains(err.Error(), "second argument") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_WrongNumOut_Zero 验证 handler 返回 0 个值时返回含 "exactly two return values" 的错误。
func TestBuildEntry_WrongNumOut_Zero(t *testing.T) {
	fn := func(ctx context.Context, req testReq) {}
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with 0 returns")
	}
	if !strings.Contains(err.Error(), "exactly two return values") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_WrongNumOut_One 验证 handler 返回 1 个值时返回含 "exactly two return values" 的错误。
func TestBuildEntry_WrongNumOut_One(t *testing.T) {
	fn := func(ctx context.Context, req testReq) error { return nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with 1 return")
	}
	if !strings.Contains(err.Error(), "exactly two return values") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_WrongNumOut_Three 验证 handler 返回 3 个值时返回含 "exactly two return values" 的错误。
func TestBuildEntry_WrongNumOut_Three(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error, int) { return testRes{}, nil, 0 }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with 3 returns")
	}
	if !strings.Contains(err.Error(), "exactly two return values") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_FirstReturnNotStruct_String 验证首返回值不是结构体或其指针时返回含 "first return value" 的错误（string）。
func TestBuildEntry_FirstReturnNotStruct_String(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (string, error) { return "", nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with non-struct first return")
	}
	if !strings.Contains(err.Error(), "first return value") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_FirstReturnNotStruct_Int 验证首返回值为 int 时返回含 "first return value" 的错误。
func TestBuildEntry_FirstReturnNotStruct_Int(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (int, error) { return 0, nil }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with int first return")
	}
	if !strings.Contains(err.Error(), "first return value") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_SecondReturnNotError 验证第二个返回值未实现 error 接口时返回含 "second return value" 的错误。
func TestBuildEntry_SecondReturnNotError(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, string) { return testRes{}, "" }
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for handler with non-error second return")
	}
	if !strings.Contains(err.Error(), "second return value") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestBuildEntry_CustomErrorType 验证自定义类型指针未实现 error 接口时同样返回 "second return value" 错误。
func TestBuildEntry_CustomErrorType(t *testing.T) {
	// 返回未实现 error 接口的自定义类型，*myErr 没有 Error() 方法
	type myErr struct{}
	fn := func(ctx context.Context, req testReq) (testRes, *myErr) {
		return testRes{}, nil
	}
	_, err := buildEntry(fn, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error for custom type not implementing error")
	}
	// 与兄弟用例保持一致：必须锁定错误文案，避免退化成其它阶段错误时仍通过
	if !strings.Contains(err.Error(), "second return value") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ========== 成功场景测试 ==========

func TestBuildEntry_ValueStructParams(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{Message: req.Name}, nil
	}
	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.handler == nil {
		t.Fatal("handler should not be nil")
	}

	if entry.reqType != reflect.TypeOf(testReq{}) {
		t.Fatalf("reqType mismatch: got %v, want %v", entry.reqType, reflect.TypeOf(testReq{}))
	}
	if entry.resType != reflect.TypeOf(testRes{}) {
		t.Fatalf("resType mismatch: got %v, want %v", entry.resType, reflect.TypeOf(testRes{}))
	}
	if entry.reqIsPtr {
		t.Fatal("reqIsPtr should be false for value type")
	}
	if entry.resIsPtr {
		t.Fatal("resIsPtr should be false for value type")
	}
	if entry.reqElemType != reflect.TypeOf(testReq{}) {
		t.Fatalf("reqElemType mismatch")
	}

	if !entry.handlerVal.IsValid() {
		t.Fatal("handlerVal should be valid")
	}

	if entry.handlerName == "" || entry.handlerName == "unknown" {
		t.Fatal("handlerName should be populated for a real function")
	}
	if entry.handlerFile == "" || entry.handlerFile == "unknown" {
		t.Fatal("handlerFile should be populated")
	}
	if entry.handlerLine == 0 {
		t.Fatal("handlerLine should be populated")
	}

	if len(entry.middlewares) != 0 {
		t.Fatalf("middlewares should be empty, got %d", len(entry.middlewares))
	}
}

// TestBuildEntry_PointerStructParams 验证 Req/Res 均为结构体指针时 reqIsPtr/resIsPtr 为 true 且记录元素类型。
func TestBuildEntry_PointerStructParams(t *testing.T) {
	fn := func(ctx context.Context, req *testReq) (*testRes, error) {
		return &testRes{Message: req.Name}, nil
	}
	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !entry.reqIsPtr {
		t.Fatal("reqIsPtr should be true for pointer type")
	}
	if !entry.resIsPtr {
		t.Fatal("resIsPtr should be true for pointer type")
	}
	if entry.reqElemType != reflect.TypeOf(testReq{}) {
		t.Fatalf("reqElemType should be the struct type, got %v", entry.reqElemType)
	}
	if entry.reqType != reflect.TypeOf((*testReq)(nil)) {
		t.Fatalf("reqType should be *testReq, got %v", entry.reqType)
	}
}

// TestBuildEntry_MixedParams_ValueReqPointerRes 验证值类型 Req 与指针类型 Res 混合时仅 resIsPtr 为 true。
func TestBuildEntry_MixedParams_ValueReqPointerRes(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (*testRes, error) {
		return &testRes{Message: req.Name}, nil
	}
	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.reqIsPtr {
		t.Fatal("reqIsPtr should be false")
	}
	if !entry.resIsPtr {
		t.Fatal("resIsPtr should be true")
	}
}

// TestBuildEntry_MixedParams_PointerReqValueRes 验证指针类型 Req 与值类型 Res 混合时仅 reqIsPtr 为 true。
func TestBuildEntry_MixedParams_PointerReqValueRes(t *testing.T) {
	fn := func(ctx context.Context, req *testReq) (testRes, error) {
		return testRes{Message: req.Name}, nil
	}
	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !entry.reqIsPtr {
		t.Fatal("reqIsPtr should be true")
	}
	if entry.resIsPtr {
		t.Fatal("resIsPtr should be false")
	}
}

// TestBuildEntry_MiddlewareSnapshot 验证中间件快照顺序为 global → group → route，route 级位于最内层。
func TestBuildEntry_MiddlewareSnapshot(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{}, nil
	}

	mw1 := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}
	mw2 := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}
	mw3 := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}
	mw4 := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}

	global := []MiddlewareHandler{mw1, mw2}
	group := []MiddlewareHandler{mw3}
	route := []MiddlewareHandler{mw4}

	entry, err := buildEntry(fn, global, group, route)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entry.middlewares) != 4 {
		t.Fatalf("expected 4 middlewares, got %d", len(entry.middlewares))
	}

	p1 := reflect.ValueOf(entry.middlewares[0]).Pointer()
	p2 := reflect.ValueOf(entry.middlewares[1]).Pointer()
	p3 := reflect.ValueOf(entry.middlewares[2]).Pointer()
	p4 := reflect.ValueOf(entry.middlewares[3]).Pointer()

	if p1 != reflect.ValueOf(mw1).Pointer() {
		t.Fatal("first middleware should be mw1")
	}
	if p2 != reflect.ValueOf(mw2).Pointer() {
		t.Fatal("second middleware should be mw2")
	}
	if p3 != reflect.ValueOf(mw3).Pointer() {
		t.Fatal("third middleware should be mw3")
	}
	if p4 != reflect.ValueOf(mw4).Pointer() {
		t.Fatal("fourth middleware should be mw4 (route-level, innermost)")
	}
}

// TestBuildEntry_MiddlewareSnapshot_IndependentCopy 验证 entry 的中间件切片是独立拷贝，外部改动不生效。
func TestBuildEntry_MiddlewareSnapshot_IndependentCopy(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{}, nil
	}

	mw1 := func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		return next(w, r)
	}

	global := []MiddlewareHandler{mw1}
	route := []MiddlewareHandler{mw1}

	entry, err := buildEntry(fn, global, nil, route)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 修改原始 global / route 切片，不应影响 entry 的快照
	global[0] = nil
	route[0] = nil
	if entry.middlewares[0] == nil {
		t.Fatal("entry global middleware should not be affected by external modification")
	}
	if entry.middlewares[1] == nil {
		t.Fatal("entry route middleware should not be affected by external modification")
	}
}

// TestBuildEntry_EmptyMiddlewares 验证未配置任何中间件时 entry.middlewares 长度为 0。
func TestBuildEntry_EmptyMiddlewares(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entry.middlewares) != 0 {
		t.Fatalf("expected 0 middlewares, got %d", len(entry.middlewares))
	}
}

// TestBuildEntry_HandlerLocation 验证 handlerName/handlerFile/handlerLine 记录真实函数位置。
func TestBuildEntry_HandlerLocation(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.Contains(entry.handlerName, "zchttp") {
		t.Fatalf("handlerName should contain package path, got %q", entry.handlerName)
	}

	if !strings.Contains(entry.handlerFile, "buildEntry_test.go") {
		t.Fatalf("handlerFile should contain test file name, got %q", entry.handlerFile)
	}

	if entry.handlerLine <= 0 {
		t.Fatalf("handlerLine should be positive, got %d", entry.handlerLine)
	}
}

// TestBuildEntry_HandlerEquality 验证 entry.handler 与传入 handler 是同一函数指针。
func TestBuildEntry_HandlerEquality(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if reflect.ValueOf(entry.handler).Pointer() != reflect.ValueOf(fn).Pointer() {
		t.Fatal("entry.handler should be the same function")
	}
}

// TestBuildEntry_NilGlobalMiddlewares 验证全局中间件为 nil 时 buildEntry 正常返回非 nil entry。
func TestBuildEntry_NilGlobalMiddlewares(t *testing.T) {
	fn := func(ctx context.Context, req testReq) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry == nil {
		t.Fatal("entry should not be nil")
	}
}

// TestBuildEntry_AnonymousStructReq 验证匿名结构体作为 Req 时 reqType 与 reqElemType 的 Kind 均为 struct。
func TestBuildEntry_AnonymousStructReq(t *testing.T) {
	fn := func(ctx context.Context, req struct {
		Name string `json:"name"`
	}) (testRes, error) {
		return testRes{Message: req.Name}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.reqType.Kind() != reflect.Struct {
		t.Fatal("reqType should be struct")
	}
	if entry.reqElemType.Kind() != reflect.Struct {
		t.Fatal("reqElemType should be struct")
	}
}

// TestBuildEntry_EmbeddedStructReq 验证带嵌入结构体的 Req 类型被正确记录为 reqType。
func TestBuildEntry_EmbeddedStructReq(t *testing.T) {
	type base struct {
		ID int `json:"id"`
	}
	type createReq struct {
		base
		Name string `json:"name"`
	}

	fn := func(ctx context.Context, req createReq) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.reqType != reflect.TypeOf(createReq{}) {
		t.Fatalf("reqType mismatch")
	}
}

// rawDeepBase 自身嵌入 KeepRawBody，用于验证深层嵌入不被识别
type rawDeepBase struct {
	KeepRawBody
	ID int `json:"id"`
}

// rawFileBase 携带上传文件字段，用于验证经嵌入展开的文件字段同样与 KeepRawBody 冲突
type rawFileBase struct {
	Avatar *multipart.FileHeader `json:"avatar"`
}

// TestBuildEntryKeepRawBody 验证 KeepRawBody 的识别范围与文件字段冲突检测：
// 仅 Req 顶层值嵌入置 keepRawBody=true；指针嵌入、深层嵌入、具名字段均不识别；
// 与 *multipart.FileHeader / []*multipart.FileHeader（含经嵌入展开的）共存时 buildEntry 返回错误，
// 错误消息包含 KeepRawBody、Req 类型名与冲突字段名。
func TestBuildEntryKeepRawBody(t *testing.T) {
	type rawTopReq struct {
		KeepRawBody
		Name string `json:"name"`
	}
	type rawPtrReq struct {
		*KeepRawBody
		Name string `json:"name"`
	}
	type rawDeepReq struct {
		rawDeepBase
		Name string `json:"name"`
	}
	type rawNamedReq struct {
		Raw  KeepRawBody `json:"raw"`
		Name string      `json:"name"`
	}
	type rawFileReq struct {
		KeepRawBody
		File *multipart.FileHeader `json:"file"`
	}
	type rawFilesReq struct {
		KeepRawBody
		Files []*multipart.FileHeader `json:"files"`
	}
	type rawEmbedFileReq struct {
		KeepRawBody
		rawFileBase
	}

	cases := []struct {
		name    string
		handler any
		want    bool
		errPart []string
	}{
		{"顶层值嵌入", func(context.Context, rawTopReq) (testRes, error) { return testRes{}, nil }, true, nil},
		{"未嵌入", func(context.Context, testReq) (testRes, error) { return testRes{}, nil }, false, nil},
		{"指针嵌入不识别", func(context.Context, rawPtrReq) (testRes, error) { return testRes{}, nil }, false, nil},
		{"深层嵌入不识别", func(context.Context, rawDeepReq) (testRes, error) { return testRes{}, nil }, false, nil},
		{"具名字段不识别", func(context.Context, rawNamedReq) (testRes, error) { return testRes{}, nil }, false, nil},
		{"单文件字段冲突", func(context.Context, rawFileReq) (testRes, error) { return testRes{}, nil }, false,
			[]string{"KeepRawBody", "rawFileReq", `upload file field "File"`}},
		{"多文件字段冲突", func(context.Context, rawFilesReq) (testRes, error) { return testRes{}, nil }, false,
			[]string{"KeepRawBody", "rawFilesReq", `upload file field "Files"`}},
		{"嵌入展开的文件字段冲突", func(context.Context, rawEmbedFileReq) (testRes, error) { return testRes{}, nil }, false,
			[]string{"KeepRawBody", "rawEmbedFileReq", `upload file field "Avatar"`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entry, err := buildEntry(c.handler, nil, nil, nil)
			if c.errPart != nil {
				if err == nil {
					t.Fatalf("expected error containing %v, got nil", c.errPart)
				}
				for _, part := range c.errPart {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("error should contain %q, got: %v", part, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if entry.keepRawBody != c.want {
				t.Fatalf("keepRawBody = %v, want %v", entry.keepRawBody, c.want)
			}
		})
	}
}

// ========== reqMeta 相关测试 ==========

func TestBuildEntry_ReqMeta_Fields(t *testing.T) {
	type reqWithTags struct {
		Name  string `json:"name"`
		Age   int    `json:"age" default:"18"`
		Email string `json:"email" nonzero:"true"`
	}

	fn := func(ctx context.Context, req reqWithTags) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entry.reqMeta.fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(entry.reqMeta.fields))
	}

	// 验证字段绑定名
	expectedNames := map[string]bool{"name": true, "age": true, "email": true}
	for _, fm := range entry.reqMeta.fields {
		if !expectedNames[fm.name] {
			t.Fatalf("unexpected field name: %q", fm.name)
		}
	}
}

// TestBuildEntry_NeedsNonzeroValidation_TopLevel 验证顶层字段带 nonzero:"true" 时 needsNonzeroValidation 为 true。
func TestBuildEntry_NeedsNonzeroValidation_TopLevel(t *testing.T) {
	type reqWithRequired struct {
		Name string `json:"name" nonzero:"true"`
	}

	fn := func(ctx context.Context, req reqWithRequired) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !entry.needsNonzeroValidation {
		t.Fatal("needsNonzeroValidation should be true (top-level nonzero field)")
	}
}

// TestBuildEntry_NeedsNonzeroValidation_NestedOnly 顶层无 nonzero 但嵌套层有时，
// 传递性标记必须为 true（若仅看顶层会误跳过导致漏校验）
func TestBuildEntry_NeedsNonzeroValidation_NestedOnly(t *testing.T) {
	type nestedInner struct {
		Code string `json:"code" nonzero:"true"`
	}
	type reqNestedOnly struct {
		Inner nestedInner `json:"inner"` // 顶层未标注
	}

	fn := func(ctx context.Context, req reqNestedOnly) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !entry.needsNonzeroValidation {
		t.Fatal("needsNonzeroValidation should be true (nested nonzero field)")
	}
}

// TestBuildEntry_NeedsNonzeroValidation_None 全树无 nonzero 字段时标记为 false，
// 请求阶段整体跳过 validateNonzero
func TestBuildEntry_NeedsNonzeroValidation_None(t *testing.T) {
	type reqNoNonzero struct {
		Name string `json:"name"`
		Age  int    `json:"age"`
	}

	fn := func(ctx context.Context, req reqNoNonzero) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.needsNonzeroValidation {
		t.Fatal("needsNonzeroValidation should be false (no nonzero anywhere)")
	}
}

// TestBuildEntry_ReqMeta_HasDefault 验证字符串 default 字段（值类型）不触发 needsDeepCopy。
func TestBuildEntry_ReqMeta_HasDefault(t *testing.T) {
	type reqWithDefault struct {
		Name string `json:"name" default:"hello"`
	}

	fn := func(ctx context.Context, req reqWithDefault) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.needsDeepCopy {
		t.Fatal("needsDeepCopy should be false for string defaults")
	}
}

// TestBuildEntry_ReqMeta_NoDefault 验证无 default 字段时 needsDeepCopy 为 false。
func TestBuildEntry_ReqMeta_NoDefault(t *testing.T) {
	type reqNoDefault struct {
		Name string `json:"name"`
	}

	fn := func(ctx context.Context, req reqNoDefault) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if entry.needsDeepCopy {
		t.Fatal("needsDeepCopy should be false")
	}
}

// buildEntryReqWithValidator 以指针接收者实现 Validator，用于注册期接口识别测试；
// 方法必须定义在包级类型上，函数内局部类型无法声明方法。
type buildEntryReqWithValidator struct {
	Name string `json:"name"`
}

func (*buildEntryReqWithValidator) Validate() error { return nil }

// buildEntryReqWithoutValidator 作为未实现 Validator 的对照类型。
type buildEntryReqWithoutValidator struct {
	Name string `json:"name"`
}

// TestBuildEntry_ReqMeta_ImplementsValidator 验证 buildEntry 保存的 structMeta
// 正确识别指针接收者实现的 Validator，并排除未实现接口的对照类型。
func TestBuildEntry_ReqMeta_ImplementsValidator(t *testing.T) {
	fn := func(ctx context.Context, req *buildEntryReqWithValidator) (testRes, error) {
		return testRes{}, nil
	}
	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !entry.reqMeta.implementsValidator {
		t.Fatal("buildEntry 应识别 *buildEntryReqWithValidator 实现 Validator")
	}
	if len(entry.reqMeta.fields) != 1 {
		t.Fatalf("expected 1 field, got %d", len(entry.reqMeta.fields))
	}

	plainFn := func(ctx context.Context, req *buildEntryReqWithoutValidator) (testRes, error) {
		return testRes{}, nil
	}
	plainEntry, err := buildEntry(plainFn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plainEntry.reqMeta.implementsValidator {
		t.Fatal("未实现 Validator 的对照类型不应被标记")
	}
}

// TestBuildEntry_ReqMeta_PointerReq 验证指针 Req 的字段元数据、nonzero 标记与字段名正确解析。
func TestBuildEntry_ReqMeta_PointerReq(t *testing.T) {
	type reqWithTag struct {
		Title string `json:"title" nonzero:"true"`
	}

	fn := func(ctx context.Context, req *reqWithTag) (*testRes, error) {
		return &testRes{Message: req.Title}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entry.reqMeta.fields) != 1 {
		t.Fatalf("expected 1 field, got %d", len(entry.reqMeta.fields))
	}
	if !entry.needsNonzeroValidation {
		t.Fatal("needsNonzeroValidation should be true")
	}
	if entry.reqMeta.fields[0].name != "title" {
		t.Fatalf("expected field name 'title', got %q", entry.reqMeta.fields[0].name)
	}
}

// ========== buildOperationMeta 测试 ==========

func TestBuildOperationMeta_WithMeta(t *testing.T) {
	type reqWithMeta struct {
		OpenAPIMeta `tags:"User/Account" summary:"创建用户" description:"创建一个新用户"`
		Name        string `json:"name"`
	}

	meta := buildOperationMeta(reflect.TypeOf(reqWithMeta{}))

	if len(meta.tags) != 2 || meta.tags[0] != "User" || meta.tags[1] != "Account" {
		t.Fatalf("tags mismatch: %v", meta.tags)
	}
	if meta.summary != "创建用户" {
		t.Fatalf("summary: got %q, want '创建用户'", meta.summary)
	}
	if meta.description != "创建一个新用户" {
		t.Fatalf("description: got %q", meta.description)
	}
}

// TestBuildOperationMeta_NoMeta 验证无 OpenAPIMeta 的 Req 返回零值操作元数据。
func TestBuildOperationMeta_NoMeta(t *testing.T) {
	type reqNoMeta struct {
		Name string `json:"name"`
	}

	meta := buildOperationMeta(reflect.TypeOf(reqNoMeta{}))

	if len(meta.tags) != 0 || meta.summary != "" || meta.description != "" {
		t.Fatalf("expected zero-value meta without OpenAPIMeta, got tags=%v summary=%q", meta.tags, meta.summary)
	}
}

// TestBuildOperationMeta_TagsTrimSpace 验证 tags 标签按 / 拆分并裁剪各段两端空白。
func TestBuildOperationMeta_TagsTrimSpace(t *testing.T) {
	type reqSpaced struct {
		OpenAPIMeta `tags:" User / Account / Admin " summary:"test"`
		Name        string `json:"name"`
	}

	meta := buildOperationMeta(reflect.TypeOf(reqSpaced{}))

	if len(meta.tags) != 3 {
		t.Fatalf("expected 3 tags, got %d: %v", len(meta.tags), meta.tags)
	}
	if meta.tags[0] != "User" || meta.tags[1] != "Account" || meta.tags[2] != "Admin" {
		t.Fatalf("tags should be trimmed: %v", meta.tags)
	}
}

// TestBuildOperationMeta_EmptyTagsField 验证未写 tags 标签时 tags 为空且 summary 仍被读取。
func TestBuildOperationMeta_EmptyTagsField(t *testing.T) {
	type reqOnlySummary struct {
		OpenAPIMeta `summary:"only summary"`
		Name        string `json:"name"`
	}

	meta := buildOperationMeta(reflect.TypeOf(reqOnlySummary{}))

	if len(meta.tags) != 0 {
		t.Fatalf("expected 0 tags, got %d", len(meta.tags))
	}
	if meta.summary != "only summary" {
		t.Fatalf("summary: got %q", meta.summary)
	}
}

// TestBuildOperationMeta_NonStruct 验证非结构体类型输入返回零值操作元数据且不 panic。
func TestBuildOperationMeta_NonStruct(t *testing.T) {
	meta := buildOperationMeta(reflect.TypeOf(0))
	if len(meta.tags) != 0 || meta.summary != "" {
		t.Fatal("non-struct input should return zero-value meta")
	}
}

// ========== needsDeepCopy / defaultReq 测试 ==========

func TestBuildEntry_NeedsDeepCopy_True(t *testing.T) {
	type reqPtrDefault struct {
		Status *string `json:"status" default:"active"`
	}

	fn := func(ctx context.Context, req reqPtrDefault) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// default "active" 填充 *string → 非 nil 指针 → needsDeepCopy 应为 true
	if !entry.needsDeepCopy {
		t.Fatal("needsDeepCopy should be true when default fills a pointer field")
	}
}

// TestBuildEntry_NeedsDeepCopy_SliceDefault 验证 slice default 写入模板后需要深拷贝，
// 且模板中保存完整的逐元素默认值。
func TestBuildEntry_NeedsDeepCopy_SliceDefault(t *testing.T) {
	type reqSliceDefault struct {
		Tags []string `json:"tags" default:"a,b"`
	}

	fn := func(ctx context.Context, req reqSliceDefault) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !entry.needsDeepCopy {
		t.Fatal("needsDeepCopy should be true for slice default")
	}
	tags := entry.defaultReq.FieldByName("Tags")
	if tags.Len() != 2 || tags.Index(0).String() != "a" || tags.Index(1).String() != "b" {
		t.Fatalf("defaultReq.Tags = %v, want [a b]", tags.Interface())
	}
}

// TestBuildEntry_DefaultReq_Template 验证 defaultReq 模板预填充字符串与整型默认值。
func TestBuildEntry_DefaultReq_Template(t *testing.T) {
	type reqDefaults struct {
		Name string `json:"name" default:"world"`
		Page int    `json:"page" default:"1"`
	}

	fn := func(ctx context.Context, req reqDefaults) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 验证 defaultReq 模板已预填充默认值
	if entry.defaultReq.Kind() != reflect.Struct {
		t.Fatal("defaultReq should be a struct value")
	}
	nameVal := entry.defaultReq.FieldByName("Name").String()
	if nameVal != "world" {
		t.Fatalf("defaultReq.Name should be 'world', got %q", nameVal)
	}
	pageVal := entry.defaultReq.FieldByName("Page").Int()
	if pageVal != 1 {
		t.Fatalf("defaultReq.Page should be 1, got %d", pageVal)
	}
}

// TestBuildEntry_OpMeta_Computed 验证 buildEntry 从 Req 的 OpenAPIMeta 标签计算 tags/summary/description。
func TestBuildEntry_OpMeta_Computed(t *testing.T) {
	type reqOp struct {
		OpenAPIMeta `tags:"Order/Payment" summary:"支付订单" description:"发起支付"`
		Amount      int `json:"amount"`
	}

	fn := func(ctx context.Context, req reqOp) (testRes, error) {
		return testRes{}, nil
	}

	entry, err := buildEntry(fn, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(entry.opMeta.tags) != 2 || entry.opMeta.tags[0] != "Order" || entry.opMeta.tags[1] != "Payment" {
		t.Fatalf("opMeta.tags mismatch: %v", entry.opMeta.tags)
	}
	if entry.opMeta.summary != "支付订单" {
		t.Fatalf("opMeta.summary: got %q", entry.opMeta.summary)
	}
	if entry.opMeta.description != "发起支付" {
		t.Fatalf("opMeta.description: got %q", entry.opMeta.description)
	}
}

// TestBuildEntry_NeedsRequestPhaseDefaults 验证 buildEntry 正确预计算 needsRequestPhaseDefaults
func TestBuildEntry_NeedsRequestPhaseDefaults(t *testing.T) {
	// 仅值类型 default → 不需要请求阶段默认值填充
	type reqValDefault struct {
		Name string `json:"name" default:"hello"`
		Age  int    `json:"age" default:"18"`
	}
	fn1 := func(ctx context.Context, req reqValDefault) (testRes, error) {
		return testRes{}, nil
	}
	entry1, err := buildEntry(fn1, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if entry1.needsRequestPhaseDefaults {
		t.Fatal("needsRequestPhaseDefaults should be false for value-only defaults")
	}

	// 指针字段带 default → 需要请求阶段默认值填充
	type reqPtrDefault struct {
		Name *string `json:"name" default:"hello"`
	}
	fn2 := func(ctx context.Context, req reqPtrDefault) (testRes, error) {
		return testRes{}, nil
	}
	entry2, err := buildEntry(fn2, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !entry2.needsRequestPhaseDefaults {
		t.Fatal("needsRequestPhaseDefaults should be true for pointer field with default")
	}

	// 无任何 default → 不需要
	type reqNoDefault struct {
		Name string `json:"name"`
	}
	fn3 := func(ctx context.Context, req reqNoDefault) (testRes, error) {
		return testRes{}, nil
	}
	entry3, err := buildEntry(fn3, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if entry3.needsRequestPhaseDefaults {
		t.Fatal("needsRequestPhaseDefaults should be false when no defaults exist")
	}

	// 嵌套值结构体含指针 default → 需要
	type reqNestedPtrDefault struct {
		Inner struct {
			Tag *string `json:"tag" default:"v1"`
		} `json:"inner"`
	}
	fn4 := func(ctx context.Context, req reqNestedPtrDefault) (testRes, error) {
		return testRes{}, nil
	}
	entry4, err := buildEntry(fn4, nil, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !entry4.needsRequestPhaseDefaults {
		t.Fatal("needsRequestPhaseDefaults should be true for nested value struct with ptr default")
	}
}

type pathParamTypeReq struct {
	S    []string       `json:"s"`
	M    map[string]int `json:"m"`
	St   testReq        `json:"st"`
	PS   *[]string      `json:"ps"`
	Ch   chan int       `json:"ch"`
	Data []byte         `json:"data"`
	I    *int           `json:"i"`
	PP   **uint8        `json:"pp"`
	T    time.Time      `json:"t"`
	PT   *time.Time     `json:"pt"`
	F    float32        `json:"f"`
	B    bool           `json:"b"`
	Str  string         `json:"str"`
}

type pathParamTypeRes struct{}

func pathParamTypeHandler(_ context.Context, _ pathParamTypeReq) (pathParamTypeRes, error) {
	return pathParamTypeRes{}, nil
}

// TestAttachPathParamBindings_RejectsNonScalarTarget 锁死路径参数目标字段类型的注册期校验：
// slice（含 []byte）、map、结构体、指向 slice 的指针、chan 等 setScalar 不支持的类型注册即 panic，
// 消息含参数名、字段名与字段类型；标量、多级指针标量、time.Time 及其指针正常注册。
func TestAttachPathParamBindings_RejectsNonScalarTarget(t *testing.T) {
	rejected := []struct{ param, field, typ string }{
		{"s", `"S"`, "[]string"},
		{"m", `"M"`, "map[string]int"},
		{"st", `"St"`, "zchttp.testReq"},
		{"ps", `"PS"`, "*[]string"},
		{"ch", `"Ch"`, "chan int"},
		{"data", `"Data"`, "[]uint8"},
	}
	for _, c := range rejected {
		t.Run("reject_"+c.param, func(t *testing.T) {
			expectPanicContains(t, []string{"{" + c.param + "}", c.field, "unsupported type " + c.typ}, func() {
				NewRouter().GET("/pt/{"+c.param+"}", pathParamTypeHandler)
			})
		})
	}
	for _, p := range []string{"i", "pp", "t", "pt", "f", "b", "str"} {
		t.Run("accept_"+p, func(t *testing.T) {
			var got pathParamTypeReq
			captured := false
			echo := func(_ context.Context, req pathParamTypeReq) (pathParamTypeRes, error) {
				got = req
				captured = true
				return pathParamTypeRes{}, nil
			}
			router := NewRouter()
			router.GET("/pt/{"+p+"}", echo)

			value := map[string]string{
				"i": "42", "pp": "7", "t": "2026-01-02", "pt": "2026-01-02",
				"f": "1.5", "b": "true", "str": "alice",
			}[p]
			rec := serveRequest(t, router, http.MethodGet, "/pt/"+value, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("accept_%s: expected 200, got %d, body: %s", p, rec.Code, rec.Body.String())
			}
			if !captured {
				t.Fatalf("accept_%s: handler not invoked — route not registered", p)
			}
			// 注册不 panic 只是最低要求：必须确认路径参数真的绑定到了目标字段
			switch p {
			case "i":
				if got.I == nil || *got.I != 42 {
					t.Fatalf("accept_i: I = %v, want 42", got.I)
				}
			case "pp":
				if got.PP == nil || *got.PP == nil || **got.PP != 7 {
					t.Fatalf("accept_pp: PP = %v, want 7", got.PP)
				}
			case "t":
				if got.T.Format("2006-01-02") != "2026-01-02" {
					t.Fatalf("accept_t: T = %v, want 2026-01-02", got.T)
				}
			case "pt":
				if got.PT == nil || got.PT.Format("2006-01-02") != "2026-01-02" {
					t.Fatalf("accept_pt: PT = %v, want 2026-01-02", got.PT)
				}
			case "f":
				if got.F != 1.5 {
					t.Fatalf("accept_f: F = %v, want 1.5", got.F)
				}
			case "b":
				if !got.B {
					t.Fatalf("accept_b: B = %v, want true", got.B)
				}
			case "str":
				if got.Str != "alice" {
					t.Fatalf("accept_str: Str = %q, want %q", got.Str, "alice")
				}
			}
		})
	}
}

// TestBuildEntry_WarnsOnInertEmbeddedInRes 锁死注册期告警：Res 顶层嵌入只对 Req 生效的声明性结构体
// （zchttp.OpenAPIMeta 操作级元信息 / zchttp.KeepRawBody 保留请求体）属静默失效的配置错误，
// 必须告警提示；普通 Res 不产生该告警，且告警不中断注册。
func TestBuildEntry_WarnsOnInertEmbeddedInRes(t *testing.T) {
	type resWithMeta struct {
		OpenAPIMeta
		OK bool `json:"ok"`
	}
	type resWithRaw struct {
		KeepRawBody
		OK bool `json:"ok"`
	}
	type plainRes struct {
		OK bool `json:"ok"`
	}

	const warnText = "embedded declaration only takes effect on Req"
	cases := []struct {
		name     string
		handler  any
		wantWarn bool
	}{
		{"Res 嵌入 OpenAPIMeta", func(context.Context, testReq) (resWithMeta, error) { return resWithMeta{}, nil }, true},
		{"Res 嵌入 KeepRawBody", func(context.Context, testReq) (resWithRaw, error) { return resWithRaw{}, nil }, true},
		{"普通 Res", func(context.Context, testReq) (plainRes, error) { return plainRes{}, nil }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(old)

			if _, err := buildEntry(tc.handler, nil, nil, nil); err != nil {
				t.Fatalf("buildEntry 不应因无效嵌入而失败: %v", err)
			}
			if got := strings.Contains(buf.String(), warnText); got != tc.wantWarn {
				t.Fatalf("告警 = %v, want %v；日志: %s", got, tc.wantWarn, buf.String())
			}
		})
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
