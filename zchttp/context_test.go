package zchttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ========== 测试辅助类型 ==========

type currentObjectWriter struct {
	http.ResponseWriter
}

// ========== context 存取测试 ==========

// TestRequestResponseFromContext 验证 handler 可从 ctx 获取 *http.Request 与 ResponseWriter
func TestRequestResponseFromContext(t *testing.T) {
	router := NewRouter()
	router.GET("/ctx", func(ctx context.Context, req engineReq) (engineRes, error) {
		r, ok := RequestFromContext(ctx)
		if !ok || r == nil {
			t.Fatalf("request not found in ctx")
		}
		w, ok := ResponseWriterFromContext(ctx)
		if !ok || w == nil {
			t.Fatalf("response writer not found in ctx")
		}
		// 直接通过 ctx 中的 ResponseWriter 写文件内容
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("path=" + r.URL.Path))
		return engineRes{Message: "ignored"}, nil
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ctx", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	// handler 已写入响应，默认回调应跳过 JSON
	if body := rec.Body.String(); body != "path=/ctx" {
		t.Fatalf("expected body written via ctx writer, got %q", body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Fatalf("content-type should stay text/plain, got %q", ct)
	}
}

// TestMiddlewareReplacementUpdatesContextAndCallbacks 验证中间件通过 next(w, r) 替换对象后，
// 下游 Context 访问器以及成功、普通错误、校验错误和 panic 回调均收到同一组当前对象。
func TestMiddlewareReplacementUpdatesContextAndCallbacks(t *testing.T) {
	cases := []struct {
		name       string
		wantStatus int
	}{
		{name: "response", wantStatus: http.StatusOK},
		{name: "error", wantStatus: http.StatusInternalServerError},
		{name: "validation", wantStatus: http.StatusBadRequest},
		{name: "panic", wantStatus: http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var replacementReq *http.Request
			var replacementW *currentObjectWriter
			contextChecked := false
			callbackChecked := false

			router := NewRouter()
			router.Use(
				func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
					replacementReq = r.Clone(r.Context())
					replacementReq.URL.Path = "/replacement"
					replacementW = &currentObjectWriter{ResponseWriter: w}
					return next(replacementW, replacementReq)
				},
				func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
					ctxReq, reqOK := RequestFromContext(ctx)
					ctxW, wOK := ResponseWriterFromContext(ctx)
					if !reqOK || !wOK || ctxReq != r || ctxW != w {
						t.Fatalf("context objects do not match current chain objects")
					}
					contextChecked = true
					return next(w, r)
				},
			)

			switch tc.name {
			case "response":
				router.GET("/test", func(context.Context, engineReq) (engineRes, error) {
					return engineRes{Message: "ok"}, nil
				})
			case "error":
				router.GET("/test", func(context.Context, engineReq) (engineRes, error) {
					return engineRes{}, errors.New("boom")
				})
			case "validation":
				type requiredReq struct {
					Name string `json:"name" nonzero:"true"`
				}
				router.GET("/test", func(context.Context, requiredReq) (engineRes, error) {
					return engineRes{}, nil
				})
			case "panic":
				router.GET("/test", func(context.Context, engineReq) (engineRes, error) {
					panic("boom")
				})
			}

			assertCallbackObjects := func(w http.ResponseWriter, r *http.Request) {
				if w != replacementW || r != replacementReq {
					t.Fatalf("callback objects do not match current chain objects")
				}
				callbackChecked = true
			}
			engine := NewEngine()
			engine.Router = router
			switch tc.name {
			case "response":
				engine.OnResponse = func(w http.ResponseWriter, r *http.Request, res any) {
					assertCallbackObjects(w, r)
					DefaultResponseHandler(w, r, res)
				}
			case "error":
				engine.OnError = func(w http.ResponseWriter, r *http.Request, err error) {
					assertCallbackObjects(w, r)
					DefaultErrorHandler(w, r, err)
				}
			case "validation":
				engine.OnValidationError = func(w http.ResponseWriter, r *http.Request, err error) {
					assertCallbackObjects(w, r)
					DefaultValidationErrorHandler(w, r, err)
				}
			case "panic":
				engine.OnPanic = func(w http.ResponseWriter, r *http.Request, recovered any) {
					assertCallbackObjects(w, r)
					DefaultPanicHandler(w, r, recovered)
				}
			}

			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if !contextChecked || !callbackChecked {
				t.Fatalf("contextChecked=%v callbackChecked=%v", contextChecked, callbackChecked)
			}
		})
	}
}

// TestEngineFromContext 验证中间件/handler 可从 ctx 获取 *HttpEngine
func TestEngineFromContext(t *testing.T) {
	var gotEngine *HttpEngine

	router := NewRouter()
	router.GET("/eng", func(ctx context.Context, _ engineReq) (engineRes, error) {
		e, ok := EngineFromContext(ctx)
		if !ok {
			t.Fatalf("EngineFromContext returned false")
		}
		gotEngine = e
		return engineRes{}, nil
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/eng", nil))

	if gotEngine != engine {
		t.Fatal("EngineFromContext should return the same engine instance")
	}
}

// TestBoundResFromContext 验证后置中间件可从 ctx 获取 handler 的 Res
func TestBoundResFromContext(t *testing.T) {
	var capturedMsg string

	router := NewRouter()
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		err := next(w, r)
		// 后置阶段获取 Res
		res, resErr := BoundResFromContext[engineRes](ctx)
		if resErr != nil {
			t.Fatalf("BoundResFromContext failed: %v", resErr)
		}
		capturedMsg = res.Message
		return err
	})
	router.GET("/res", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "from handler"}, nil
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/res", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if capturedMsg != "from handler" {
		t.Fatalf("capturedMsg = %q, want 'from handler'", capturedMsg)
	}
}

// TestBoundResFromContext_NotFound 验证 handler 未执行时 BoundResFromContext 返回错误
func TestBoundResFromContext_NotFound(t *testing.T) {
	var resErr error

	router := NewRouter()
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		// 不调用 next，handler 不执行，Res 为空
		_, resErr = BoundResFromContext[engineRes](ctx)
		return nil
	})
	router.GET("/no-res", func(_ context.Context, _ engineReq) (engineRes, error) {
		return engineRes{Message: "never"}, nil
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/no-res", nil))

	if resErr == nil {
		t.Fatal("BoundResFromContext should return error when Res not set")
	}
	// 必须校验错误身份：退化成返回 ErrBoundReqNotFound 或 *BindingError 时，
	// 仅判 resErr == nil 仍会通过。
	if !errors.Is(resErr, ErrBoundResNotFound) {
		t.Fatalf("expected ErrBoundResNotFound, got: %v", resErr)
	}
}

// TestBoundReqFromContext_ValueAndPointer 验证 BoundReqFromContext 同时支持指针和值类型调用
func TestBoundReqFromContext_ValueAndPointer(t *testing.T) {
	var (
		ptrReq *engineReq
		valReq engineReq
		ptrErr error
		valErr error
	)

	router := NewRouter()
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		// 用指针类型获取
		ptrReq, ptrErr = BoundReqFromContext[*engineReq](ctx)
		// 用值类型获取（内部自动解引用）
		valReq, valErr = BoundReqFromContext[engineReq](ctx)
		return next(w, r)
	})
	router.GET("/bound-req", func(_ context.Context, req engineReq) (engineRes, error) {
		return engineRes{Message: req.Name}, nil
	})

	engine := NewEngine()
	engine.Router = router

	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/bound-req?name=alice", nil))

	if ptrErr != nil {
		t.Fatalf("BoundReqFromContext[*engineReq] failed: %v", ptrErr)
	}
	if ptrReq == nil || ptrReq.Name != "alice" {
		t.Fatalf("pointer req: got %+v, want Name=alice", ptrReq)
	}

	if valErr != nil {
		t.Fatalf("BoundReqFromContext[engineReq] failed: %v", valErr)
	}
	if valReq.Name != "alice" {
		t.Fatalf("value req: got Name=%q, want alice", valReq.Name)
	}
}

// ======== BoundReq/BoundRes 边界分支补测 ========

type ctxMismatchReq struct{ X int }

// TestBoundReqFromContext_NotInjected 覆盖未注入时返回 ErrBoundReqNotFound 的分支
func TestBoundReqFromContext_NotInjected(t *testing.T) {
	_, err := BoundReqFromContext[*engineReq](context.Background())
	if !errors.Is(err, ErrBoundReqNotFound) {
		t.Fatalf("expected ErrBoundReqNotFound, got: %v", err)
	}
}

// TestBoundReqFromContext_PointerWithBindingErr 覆盖指针断言命中且存在绑定错误的分支
func TestBoundReqFromContext_PointerWithBindingErr(t *testing.T) {
	st := &requestState{boundReq: &engineReq{Name: "bob"}, bindingErr: NewBindingError(errors.New("boom"))}
	ctx := context.WithValue(context.Background(), stateKey, st)
	req, err := BoundReqFromContext[*engineReq](ctx)
	if err == nil {
		t.Fatal("expected binding error")
	}
	if req == nil || req.Name != "bob" {
		t.Fatalf("req should still be returned, got: %+v", req)
	}
}

// TestBoundReqFromContext_DerefWithBindingErr 覆盖值类型解引用命中且存在绑定错误的分支
func TestBoundReqFromContext_DerefWithBindingErr(t *testing.T) {
	st := &requestState{boundReq: &engineReq{Name: "carol"}, bindingErr: NewBindingError(errors.New("boom"))}
	ctx := context.WithValue(context.Background(), stateKey, st)
	req, err := BoundReqFromContext[engineReq](ctx)
	if err == nil {
		t.Fatal("expected binding error")
	}
	if req.Name != "carol" {
		t.Fatalf("req.Name = %q, want carol", req.Name)
	}
}

// TestBoundReqFromContext_NilPointerStored 覆盖存储 nil 指针时解引用跳过的分支
func TestBoundReqFromContext_NilPointerStored(t *testing.T) {
	st := &requestState{boundReq: (*engineReq)(nil)}
	ctx := context.WithValue(context.Background(), stateKey, st)
	_, err := BoundReqFromContext[engineReq](ctx)
	if !errors.Is(err, ErrBoundReqNotFound) {
		t.Fatalf("expected ErrBoundReqNotFound, got: %v", err)
	}
}

// TestBoundReqFromContext_ValueStoredWithPointerT 覆盖存储值类型但以指针类型请求的分支
func TestBoundReqFromContext_ValueStoredWithPointerT(t *testing.T) {
	st := &requestState{boundReq: engineReq{Name: "dave"}}
	ctx := context.WithValue(context.Background(), stateKey, st)
	_, err := BoundReqFromContext[*engineReq](ctx)
	if !errors.Is(err, ErrBoundReqNotFound) {
		t.Fatalf("expected ErrBoundReqNotFound, got: %v", err)
	}
}

// TestBoundResFromContext_NotInjected 覆盖 Res 容器未注入的分支
func TestBoundResFromContext_NotInjected(t *testing.T) {
	_, err := BoundResFromContext[engineRes](context.Background())
	if !errors.Is(err, ErrBoundResNotFound) {
		t.Fatalf("expected ErrBoundResNotFound, got: %v", err)
	}
}

// TestBoundResFromContext_WrongResType 覆盖 state 中 Res 值与期望类型不匹配的分支
func TestBoundResFromContext_WrongResType(t *testing.T) {
	st := &requestState{res: "junk"}
	ctx := context.WithValue(context.Background(), stateKey, st)
	_, err := BoundResFromContext[engineRes](ctx)
	if !errors.Is(err, ErrBoundResNotFound) {
		t.Fatalf("expected ErrBoundResNotFound, got: %v", err)
	}
}

// TestBoundResFromContext_ResNil 覆盖 state 中 Res 尚未写入的分支
func TestBoundResFromContext_ResNil(t *testing.T) {
	st := &requestState{}
	ctx := context.WithValue(context.Background(), stateKey, st)
	_, err := BoundResFromContext[engineRes](ctx)
	if !errors.Is(err, ErrBoundResNotFound) {
		t.Fatalf("expected ErrBoundResNotFound, got: %v", err)
	}
}

// TestBoundResFromContext_TypeMismatch 覆盖 Res 类型断言失败的分支
func TestBoundResFromContext_TypeMismatch(t *testing.T) {
	st := &requestState{res: engineRes{Message: "ok"}}
	ctx := context.WithValue(context.Background(), stateKey, st)
	_, err := BoundResFromContext[ctxMismatchReq](ctx)
	if !errors.Is(err, ErrBoundResNotFound) {
		t.Fatalf("expected ErrBoundResNotFound, got: %v", err)
	}
}

// TestContextAccessors_NoState 覆盖 ctx 中无 requestState 时各访问器的"不存在"分支
func TestContextAccessors_NoState(t *testing.T) {
	ctx := context.Background()
	if _, ok := EngineFromContext(ctx); ok {
		t.Fatal("EngineFromContext should return false without state")
	}
	if _, ok := RequestFromContext(ctx); ok {
		t.Fatal("RequestFromContext should return false without state")
	}
	if _, ok := ResponseWriterFromContext(ctx); ok {
		t.Fatal("ResponseWriterFromContext should return false without state")
	}
}

type ctxSharedReq struct {
	Name string `form:"name" nonzero:"true"`
}

type ctxSharedRes struct {
	Name string `json:"name"`
}

// TestBoundReqFromContext_TypeMismatchAndSharedPointer 锁死 BoundReqFromContext 在真实中间件链中的两条语义：
// 以错误的 Req 类型（值或指针）读取时与“未注入”返回同一哨兵 ErrBoundReqNotFound；以 *Req 取得的是 handler
// 即将使用的共享实例，前置中间件在 next 前修改字段会改变 handler 实参，且修改先于 nonzero 校验
// （请求缺省 name 时由中间件补值即可通过校验）；以值类型取得的是副本，修改不影响 handler。
func TestBoundReqFromContext_TypeMismatchAndSharedPointer(t *testing.T) {
	var valErr, ptrErr error
	router := NewRouter()
	router.Use(func(ctx context.Context, w http.ResponseWriter, r *http.Request, next NextFunc) error {
		_, valErr = BoundReqFromContext[ctxMismatchReq](ctx)
		_, ptrErr = BoundReqFromContext[*ctxMismatchReq](ctx)
		copied, err := BoundReqFromContext[ctxSharedReq](ctx)
		if err != nil {
			return err
		}
		copied.Name = "copy-mutated"
		shared, err := BoundReqFromContext[*ctxSharedReq](ctx)
		if err != nil {
			return err
		}
		if r.URL.Query().Get("mutate") == "1" {
			shared.Name = "mutated"
		}
		return next(w, r)
	})
	router.GET("/shared", func(_ context.Context, req ctxSharedReq) (ctxSharedRes, error) {
		return ctxSharedRes{Name: req.Name}, nil
	})
	engine := NewEngine()
	engine.Router = router

	rec := serveJSONOn(t, engine, http.MethodGet, "/shared?name=orig", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"orig"`) {
		t.Fatalf("未修改指针: status = %d, body = %s, want 200 with name=orig（值类型副本修改不应生效）", rec.Code, rec.Body.String())
	}
	if !errors.Is(valErr, ErrBoundReqNotFound) || !errors.Is(ptrErr, ErrBoundReqNotFound) {
		t.Fatalf("类型不符应返回 ErrBoundReqNotFound, got value=%v pointer=%v", valErr, ptrErr)
	}

	rec = serveJSONOn(t, engine, http.MethodGet, "/shared?name=orig&mutate=1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"mutated"`) {
		t.Fatalf("修改指针: status = %d, body = %s, want 200 with name=mutated", rec.Code, rec.Body.String())
	}

	rec = serveJSONOn(t, engine, http.MethodGet, "/shared?mutate=1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"mutated"`) {
		t.Fatalf("缺省 name 由中间件补值: status = %d, body = %s, want 200 with name=mutated（修改先于 nonzero 校验）", rec.Code, rec.Body.String())
	}
}
