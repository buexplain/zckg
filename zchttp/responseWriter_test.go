package zchttp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ========== IsResponseWritten 测试 ==========

// TestIsResponseWritten 验证 IsResponseWritten 对写入状态的判定
func TestIsResponseWritten(t *testing.T) {
	// 未包装的 ResponseWriter 无 Written() 能力 → 恒为 false
	rec := httptest.NewRecorder()
	if IsResponseWritten(rec) {
		t.Fatal("plain recorder should report not written")
	}

	// 新包装未写入 → false
	rw := acquireResponseWriter(rec)
	if IsResponseWritten(rw) {
		t.Fatal("fresh responseWriter should report not written")
	}
	releaseResponseWriter(rw)

	// Write 后 → true
	rw2 := acquireResponseWriter(httptest.NewRecorder())
	_, _ = rw2.Write([]byte("x"))
	if !IsResponseWritten(rw2) {
		t.Fatal("responseWriter should report written after Write")
	}
	releaseResponseWriter(rw2)

	// 仅 WriteHeader 也视为已写入
	rw3 := acquireResponseWriter(httptest.NewRecorder())
	rw3.WriteHeader(http.StatusTeapot)
	if !IsResponseWritten(rw3) {
		t.Fatal("responseWriter should report written after WriteHeader")
	}
	releaseResponseWriter(rw3)
}

// TestResponseWriterPoolReuse 验证池化的 responseWriter 归还后状态被正确重置，
// 下一次取出时不复用上一请求的 written 标记与底层 writer
func TestResponseWriterPoolReuse(t *testing.T) {
	w1 := httptest.NewRecorder()
	rw := acquireResponseWriter(w1)
	rw.WriteHeader(http.StatusOK)
	if !IsResponseWritten(rw) {
		t.Fatal("expected written=true after WriteHeader")
	}
	releaseResponseWriter(rw)

	w2 := httptest.NewRecorder()
	rw2 := acquireResponseWriter(w2)
	if IsResponseWritten(rw2) {
		t.Fatal("pooled responseWriter must reset written=false")
	}
	// 池化的基础包装器必须绑定新的底层 writer：写入后能到达 w2 即证明绑定正确
	_, _ = rw2.Write([]byte("probe"))
	if w2.Body.String() != "probe" {
		t.Fatal("pooled responseWriter must bind the new underlying writer")
	}
	releaseResponseWriter(rw2)
}

// statusRecordingWriter 记录底层实际收到的 WriteHeader 状态码序列，
// 用于断言包装层是否真的把重复调用挡在了底层之外（而非仅看最终状态码）。
type statusRecordingWriter struct {
	header http.Header
	codes  []int
	body   []byte
}

func (s *statusRecordingWriter) Header() http.Header {
	if s.header == nil {
		s.header = http.Header{}
	}
	return s.header
}

func (s *statusRecordingWriter) Write(b []byte) (int, error) {
	s.body = append(s.body, b...)
	return len(b), nil
}

func (s *statusRecordingWriter) WriteHeader(code int) {
	s.codes = append(s.codes, code)
}

// TestResponseWriter_WriteHeaderIdempotent 锁死 WriteHeader 的幂等语义：
// 按 net/http 规定多次调用仅首次生效，包装层须把重复调用挡在底层之外
// （否则 httptest.ResponseRecorder / net/http 会打印 superfluous WriteHeader 警告）。
func TestResponseWriter_WriteHeaderIdempotent(t *testing.T) {
	sw := &statusRecordingWriter{}
	rw := acquireResponseWriter(sw)
	defer releaseResponseWriter(rw)

	rw.WriteHeader(http.StatusCreated)
	rw.WriteHeader(http.StatusInternalServerError)

	if len(sw.codes) != 1 || sw.codes[0] != http.StatusCreated {
		t.Fatalf("重复 WriteHeader 只应透传首次调用，底层收到: %v", sw.codes)
	}
	if !IsResponseWritten(rw) {
		t.Fatal("WriteHeader 后 written 应为 true")
	}
}

// TestResponseWriter_WriteHeaderInformationalNotFinal 验证 1xx 信息性响应
// （如 103 Early Hints）不代表最终响应已写出：不标记 written，且不阻断随后的最终状态码，
// 保持 net/http 允许的「1xx 之后再写最终状态码」语义。
func TestResponseWriter_WriteHeaderInformationalNotFinal(t *testing.T) {
	sw := &statusRecordingWriter{}
	rw := acquireResponseWriter(sw)
	defer releaseResponseWriter(rw)

	rw.WriteHeader(http.StatusEarlyHints)
	if IsResponseWritten(rw) {
		t.Fatal("1xx 信息性响应不应标记 written")
	}
	rw.WriteHeader(http.StatusOK)
	if !IsResponseWritten(rw) {
		t.Fatal("最终状态码写出后 written 应为 true")
	}
	if len(sw.codes) != 2 || sw.codes[0] != http.StatusEarlyHints || sw.codes[1] != http.StatusOK {
		t.Fatalf("1xx 与最终状态码都应透传底层，底层收到: %v", sw.codes)
	}
}

// TestResponseWriter_WriteHeader101IsFinal 锁死 101 Switching Protocols 与 net/http 一致视为最终响应：
// 写出后标记 written，随后的 WriteHeader(500) 不再透传底层；经引擎执行时 handler 写 101 后返回 error，
// 默认错误回调因 IsResponseWritten 跳过，底层只收到 101、不追加任何错误正文
func TestResponseWriter_WriteHeader101IsFinal(t *testing.T) {
	sw := &statusRecordingWriter{}
	rw := acquireResponseWriter(sw)
	rw.WriteHeader(http.StatusSwitchingProtocols)
	if !IsResponseWritten(rw) {
		t.Fatal("101 应标记 written")
	}
	rw.WriteHeader(http.StatusInternalServerError)
	if len(sw.codes) != 1 || sw.codes[0] != http.StatusSwitchingProtocols {
		t.Fatalf("101 之后的状态码不应透传，底层收到: %v", sw.codes)
	}
	releaseResponseWriter(rw)

	router := NewRouter()
	router.GET("/upgrade", func(ctx context.Context, _ struct{}) (struct{}, error) {
		w, _ := ResponseWriterFromContext(ctx)
		w.WriteHeader(http.StatusSwitchingProtocols)
		return struct{}{}, errors.New("after upgrade")
	})
	engine := NewEngine()
	engine.Router = router
	esw := &statusRecordingWriter{}
	engine.ServeHTTP(esw, httptest.NewRequest(http.MethodGet, "/upgrade", nil))
	if len(esw.codes) != 1 || esw.codes[0] != http.StatusSwitchingProtocols || len(esw.body) != 0 {
		t.Fatalf("engine after 101: codes=%v body=%q, want only 101 and empty body", esw.codes, esw.body)
	}
}

// TestResponseWriter_UnwrapForResponseController 验证包装器实现 Unwrap：
// 真实 net/http 连接上 http.ResponseController 的 SetWriteDeadline/EnableFullDuplex 可穿透到底层并成功，
// Unwrap 返回的正是底层 writer；经包装器 Flush 仍标记 written
func TestResponseWriter_UnwrapForResponseController(t *testing.T) {
	type result struct {
		deadlineErr, duplexErr, flushErr error
		unwrapOK, written                bool
	}
	ch := make(chan result, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := acquireResponseWriter(w)
		defer releaseResponseWriter(rw)
		var res result
		u, ok := rw.(interface{ Unwrap() http.ResponseWriter })
		res.unwrapOK = ok && u.Unwrap() == w
		rc := http.NewResponseController(rw)
		res.deadlineErr = rc.SetWriteDeadline(time.Now().Add(time.Minute))
		res.duplexErr = rc.EnableFullDuplex()
		res.flushErr = rc.Flush()
		res.written = IsResponseWritten(rw)
		ch <- res
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}
	res := <-ch
	if !res.unwrapOK {
		t.Fatal("wrapper must implement Unwrap returning the underlying writer")
	}
	if res.deadlineErr != nil || res.duplexErr != nil || res.flushErr != nil {
		t.Fatalf("ResponseController errors: deadline=%v duplex=%v flush=%v, want all nil",
			res.deadlineErr, res.duplexErr, res.flushErr)
	}
	if !res.written {
		t.Fatal("Flush via ResponseController must hit the wrapper and mark written")
	}
}

// ========== 能力组合包装（m2）测试 ==========

// plainWriter 仅实现 http.ResponseWriter，不提供 Flusher/Hijacker/Pusher/ReaderFrom，
// 用于验证包装层不会误报能力
type plainWriter struct {
	header     http.Header
	statusCode int
	body       []byte
}

func (p *plainWriter) Header() http.Header {
	if p.header == nil {
		p.header = http.Header{}
	}
	return p.header
}

func (p *plainWriter) Write(b []byte) (int, error) {
	p.body = append(p.body, b...)
	return len(b), nil
}

func (p *plainWriter) WriteHeader(code int) {
	p.statusCode = code
}

// TestResponseWriter_NoCapabilityMisreport 验证 m2 修复：底层不支持的能力，
// 包装层接口断言必须失败（Flusher/Hijacker/Pusher 均不得误报）
func TestResponseWriter_NoCapabilityMisreport(t *testing.T) {
	pw := &plainWriter{}
	rw := acquireResponseWriter(pw)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Flusher); ok {
		t.Fatal("wrapper must not implement http.Flusher when underlying writer does not")
	}
	if _, ok := rw.(http.Hijacker); ok {
		t.Fatal("wrapper must not implement http.Hijacker when underlying writer does not")
	}
	if _, ok := rw.(http.Pusher); ok {
		t.Fatal("wrapper must not implement http.Pusher when underlying writer does not")
	}

	// 基础功能不受影响
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write([]byte("hello"))
	if !IsResponseWritten(rw) {
		t.Fatal("written should be marked after Write/WriteHeader")
	}
	if pw.statusCode != http.StatusOK || string(pw.body) != "hello" {
		t.Fatalf("write not delegated: code=%d body=%q", pw.statusCode, pw.body)
	}
}

// TestResponseWriter_FlusherPassThrough 验证底层支持 Flusher 时包装层透传：
// SSE 等流式场景依赖 w.(http.Flusher) 断言，包装后不应丢失底层能力
func TestResponseWriter_FlusherPassThrough(t *testing.T) {
	rec := httptest.NewRecorder() // ResponseRecorder 实现了 http.Flusher
	rw := acquireResponseWriter(rec)
	defer releaseResponseWriter(rw)

	f, ok := rw.(http.Flusher)
	if !ok {
		t.Fatal("wrapper must pass through http.Flusher when underlying supports it")
	}
	f.Flush()
	if !rec.Flushed {
		t.Fatal("Flush not delegated to underlying ResponseWriter")
	}
	if !IsResponseWritten(rw) {
		t.Fatal("Flush should mark responseWriter as written")
	}
}

// TestResponseWriter_HijackerNotSupported 验证底层不支持 Hijack 时包装层不实现该接口
func TestResponseWriter_HijackerNotSupported(t *testing.T) {
	rec := httptest.NewRecorder() // ResponseRecorder 未实现 http.Hijacker
	rw := acquireResponseWriter(rec)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Hijacker); ok {
		t.Fatal("wrapper must not implement http.Hijacker when underlying writer does not")
	}
}

// fakeHijacker 为 ResponseRecorder 补充 Hijack 能力，模拟支持 WebSocket 升级的底层 writer
type fakeHijacker struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (f *fakeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacked = true
	return nil, nil, nil
}

// TestResponseWriter_HijackPassThrough 验证底层支持 Hijack 时透传调用并标记已写入
func TestResponseWriter_HijackPassThrough(t *testing.T) {
	fh := &fakeHijacker{ResponseRecorder: httptest.NewRecorder()}
	rw := acquireResponseWriter(fh)
	defer releaseResponseWriter(rw)

	// fakeHijacker 嵌入 ResponseRecorder（含 Flusher），组合变体应为 Flusher+Hijacker
	if _, ok := rw.(http.Flusher); !ok {
		t.Fatal("Flusher+Hijacker combination should still expose Flusher")
	}
	h, ok := rw.(http.Hijacker)
	if !ok {
		t.Fatal("wrapper must pass through http.Hijacker when underlying supports it")
	}
	if _, _, err := h.Hijack(); err != nil {
		t.Fatalf("Hijack should delegate to underlying Hijacker, got error: %v", err)
	}
	if !fh.hijacked {
		t.Fatal("Hijack not delegated to underlying writer")
	}
	if !IsResponseWritten(rw) {
		t.Fatal("Hijack should mark responseWriter as written")
	}
}

// TestResponseWriter_PushNotSupported 验证底层不支持 HTTP/2 Push 时包装层不实现该接口
func TestResponseWriter_PushNotSupported(t *testing.T) {
	rec := httptest.NewRecorder() // ResponseRecorder 未实现 http.Pusher
	rw := acquireResponseWriter(rec)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Pusher); ok {
		t.Fatal("wrapper must not implement http.Pusher when underlying writer does not")
	}
}

// fakePusher 为 ResponseRecorder 补充 Push 能力，模拟支持 HTTP/2 推送的底层 writer
type fakePusher struct {
	*httptest.ResponseRecorder
	pushedTarget string
}

func (f *fakePusher) Push(target string, _ *http.PushOptions) error {
	f.pushedTarget = target
	return nil
}

// TestResponseWriter_PushPassThrough 验证底层支持 Push 时透传调用且不影响 written 状态
func TestResponseWriter_PushPassThrough(t *testing.T) {
	fp := &fakePusher{ResponseRecorder: httptest.NewRecorder()}
	rw := acquireResponseWriter(fp)
	defer releaseResponseWriter(rw)

	p, ok := rw.(http.Pusher)
	if !ok {
		t.Fatal("wrapper must pass through http.Pusher when underlying supports it")
	}
	if err := p.Push("/app.js", nil); err != nil {
		t.Fatalf("Push should delegate to underlying Pusher, got error: %v", err)
	}
	if fp.pushedTarget != "/app.js" {
		t.Fatalf("Push target = %q, want '/app.js'", fp.pushedTarget)
	}
	// Push 推送的是独立流，不影响本响应的 written 状态
	if IsResponseWritten(rw) {
		t.Fatal("Push must not mark the response as written")
	}
}

// fakeHijackPusher 同时提供 Hijack 与 Push，配合 ResponseRecorder 的 Flusher 构成全能力底层
type fakeHijackPusher struct {
	*fakeHijacker
	pushedTarget string
}

func (f *fakeHijackPusher) Push(target string, _ *http.PushOptions) error {
	f.pushedTarget = target
	return nil
}

// TestResponseWriter_FullCapabilityCombo 验证 Flusher+Hijacker+Pusher 全组合变体
// 三个能力接口断言均成功
func TestResponseWriter_FullCapabilityCombo(t *testing.T) {
	fhp := &fakeHijackPusher{fakeHijacker: &fakeHijacker{ResponseRecorder: httptest.NewRecorder()}}
	rw := acquireResponseWriter(fhp)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Flusher); !ok {
		t.Fatal("full combo must expose Flusher")
	}
	if _, ok := rw.(http.Hijacker); !ok {
		t.Fatal("full combo must expose Hijacker")
	}
	if _, ok := rw.(http.Pusher); !ok {
		t.Fatal("full combo must expose Pusher")
	}
	if _, _, err := rw.(http.Hijacker).Hijack(); err != nil || !fhp.hijacked {
		t.Fatal("full combo Hijack not delegated")
	}
	if err := rw.(http.Pusher).Push("/x.js", nil); err != nil || fhp.pushedTarget != "/x.js" {
		t.Fatalf("full combo Push not delegated: err=%v target=%q", err, fhp.pushedTarget)
	}
	rw.(http.Flusher).Flush()
	if !fhp.ResponseRecorder.Flushed {
		t.Fatal("full combo Flush not delegated")
	}
}

// ========== ReadFrom（n7）测试 ==========

// readerFromWriter 实现 io.ReaderFrom 的底层 writer，用于验证零拷贝路径透传
type readerFromWriter struct {
	plainWriter
	readFromCalled bool
}

func (r *readerFromWriter) ReadFrom(src io.Reader) (int64, error) {
	r.readFromCalled = true
	return io.Copy(&r.plainWriter, src)
}

// TestResponseWriter_ReadFromPassThrough 验证底层支持 io.ReaderFrom 时透传（sendfile 优化保留）
func TestResponseWriter_ReadFromPassThrough(t *testing.T) {
	rf := &readerFromWriter{}
	rw := acquireResponseWriter(rf)
	defer releaseResponseWriter(rw)

	n, err := rw.(io.ReaderFrom).ReadFrom(strings.NewReader("sendfile-data"))
	if err != nil {
		t.Fatalf("ReadFrom error: %v", err)
	}
	if n != int64(len("sendfile-data")) {
		t.Fatalf("ReadFrom n = %d, want %d", n, len("sendfile-data"))
	}
	if !rf.readFromCalled {
		t.Fatal("ReadFrom must delegate to underlying io.ReaderFrom")
	}
	if !IsResponseWritten(rw) {
		t.Fatal("ReadFrom should mark responseWriter as written")
	}
}

// TestResponseWriter_ReadFromFallback 验证底层不支持 io.ReaderFrom 时回退通用拷贝
func TestResponseWriter_ReadFromFallback(t *testing.T) {
	pw := &plainWriter{}
	rw := acquireResponseWriter(pw)
	defer releaseResponseWriter(rw)

	rf, ok := rw.(io.ReaderFrom)
	if !ok {
		t.Fatal("wrapper must always implement io.ReaderFrom")
	}
	n, err := rf.ReadFrom(strings.NewReader("fallback-data"))
	if err != nil {
		t.Fatalf("ReadFrom error: %v", err)
	}
	if n != int64(len("fallback-data")) || string(pw.body) != "fallback-data" {
		t.Fatalf("fallback copy failed: n=%d body=%q", n, pw.body)
	}
	if !IsResponseWritten(rw) {
		t.Fatal("ReadFrom fallback should mark responseWriter as written")
	}
}

// ========== 不含 Flusher 的能力组合变体（H / P / HP）测试 ==========
// 现有用例的底层 fake writer 均嵌入 httptest.ResponseRecorder（总实现 Flusher），
// 只能命中含 Flusher 的组合；此处用仅实现 Hijacker / Pusher 的底层 writer 覆盖
// H、P、HP 三种不含 Flusher 的包装变体及其 baseResponseWriter/Hijack/Push 透传。

// hijackOnlyWriter 仅实现 http.ResponseWriter 与 http.Hijacker（不含 Flusher/Pusher）
type hijackOnlyWriter struct {
	plainWriter
	hijacked bool
}

func (h *hijackOnlyWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, nil
}

// pushOnlyWriter 仅实现 http.ResponseWriter 与 http.Pusher（不含 Flusher/Hijacker）
type pushOnlyWriter struct {
	plainWriter
	pushed string
}

func (p *pushOnlyWriter) Push(target string, _ *http.PushOptions) error {
	p.pushed = target
	return nil
}

// hijackPushWriter 实现 http.ResponseWriter + Hijacker + Pusher（不含 Flusher）
type hijackPushWriter struct {
	hijackOnlyWriter
	pushed string
}

func (h *hijackPushWriter) Push(target string, _ *http.PushOptions) error {
	h.pushed = target
	return nil
}

// TestResponseWriter_HijackOnlyCombo 验证底层仅支持 Hijacker 时返回 H 变体并透传 Hijack。
func TestResponseWriter_HijackOnlyCombo(t *testing.T) {
	hw := &hijackOnlyWriter{}
	rw := acquireResponseWriter(hw)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Flusher); ok {
		t.Fatal("H-only wrapper must not implement Flusher")
	}
	h, ok := rw.(http.Hijacker)
	if !ok {
		t.Fatal("wrapper must expose Hijacker")
	}
	if _, _, err := h.Hijack(); err != nil || !hw.hijacked {
		t.Fatal("Hijack not delegated to underlying writer")
	}
}

// TestResponseWriter_PushOnlyCombo 验证底层仅支持 Pusher 时返回 P 变体并透传 Push。
func TestResponseWriter_PushOnlyCombo(t *testing.T) {
	pw := &pushOnlyWriter{}
	rw := acquireResponseWriter(pw)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Flusher); ok {
		t.Fatal("P-only wrapper must not implement Flusher")
	}
	p, ok := rw.(http.Pusher)
	if !ok {
		t.Fatal("wrapper must expose Pusher")
	}
	if err := p.Push("/x.js", nil); err != nil || pw.pushed != "/x.js" {
		t.Fatalf("Push not delegated: err=%v target=%q", err, pw.pushed)
	}
}

// TestResponseWriter_HijackPushCombo 验证底层支持 Hijacker+Pusher（不含 Flusher）时返回 HP 变体。
func TestResponseWriter_HijackPushCombo(t *testing.T) {
	hp := &hijackPushWriter{}
	rw := acquireResponseWriter(hp)
	defer releaseResponseWriter(rw)

	if _, ok := rw.(http.Flusher); ok {
		t.Fatal("HP wrapper must not implement Flusher")
	}
	if _, ok := rw.(http.Hijacker); !ok {
		t.Fatal("HP wrapper must expose Hijacker")
	}
	if _, ok := rw.(http.Pusher); !ok {
		t.Fatal("HP wrapper must expose Pusher")
	}
	if _, _, err := rw.(http.Hijacker).Hijack(); err != nil || !hp.hijacked {
		t.Fatal("HP Hijack not delegated")
	}
	if err := rw.(http.Pusher).Push("/y.js", nil); err != nil || hp.pushed != "/y.js" {
		t.Fatalf("HP Push not delegated: err=%v target=%q", err, hp.pushed)
	}
}

// TestResponseWriter_ReleaseNonWrapperNoop 验证 releaseResponseWriter 对非包装类型为 no-op（防御分支）：
// 既不 panic，也不破坏原 ResponseWriter——释放后仍可正常写状态码与响应体。
func TestResponseWriter_ReleaseNonWrapperNoop(t *testing.T) {
	rec := httptest.NewRecorder()
	releaseResponseWriter(rec)

	rec.WriteHeader(http.StatusTeapot)
	if _, err := rec.Write([]byte("ok")); err != nil {
		t.Fatalf("recorder must stay usable after release, write err: %v", err)
	}
	if rec.Code != http.StatusTeapot {
		t.Fatalf("recorder code = %d, want %d", rec.Code, http.StatusTeapot)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("recorder body = %q, want %q", rec.Body.String(), "ok")
	}
}
