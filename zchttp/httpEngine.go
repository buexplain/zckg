package zchttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
)

// Response 统一的 JSON 响应结构
type Response struct {
	Data    any    `json:"data"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// maxBodyDrainBytes 请求处理结束后为复用 keep-alive 连接而排空剩余请求体的字节上限；
// 超出则不再排空（连接由 net/http 关闭而非复用），防止超大未读请求体拖慢服务端 IO
const maxBodyDrainBytes = 2 << 10 // 2 KB

// defaultMaxBodyBytes NewEngine 默认的请求体大小上限（32 MB，与 MultipartFormMaxMemory 对齐）；
// 需要更大请求体的场景（如文件服务）由调用方显式调大或置 0（不限制）
const defaultMaxBodyBytes int64 = 32 << 20 // 32 MB

// maxPooledJSONBufCap JSON 编码器归还池前允许的缓冲容量上限（1 MB）；
// 单次超大响应抬升的缓冲超过该值时不再入池（交由 GC 回收），防止大缓冲长期驻留池内固化内存峰值
const maxPooledJSONBufCap = 1 << 20 // 1 MB

// jsonBufEncoder 将编码器与其专属缓冲绑定一同池化（json.Encoder 不支持重定向
// 目标 Writer，故先写入缓冲再拷到响应），避免每响应新建编码器。
// API 响应无需嵌入 HTML，关闭 HTML 转义（< > & 不再转义为 \uXXXX）以降低编码开销
type jsonBufEncoder struct {
	buf bytes.Buffer
	enc *json.Encoder
}

var jsonEncoderPool = sync.Pool{
	New: func() any {
		jb := &jsonBufEncoder{}
		jb.enc = json.NewEncoder(&jb.buf)
		jb.enc.SetEscapeHTML(false)
		return jb
	},
}

// errJSONEncode 标记 encodeJSON 在编码阶段失败（此时尚未向 w 写入任何字节），
// 与编码成功后的写入失败区分
var errJSONEncode = errors.New("json encode failed")

// encodeJSON 从池中取出编码器将 v 编码为 JSON 写入 w，用完归还。
// 先完整编码到缓冲区、成功后才写入 w：编码失败返回包装 errJSONEncode 的错误且不写入任何字节。
// 归还前检查缓冲容量：单次超大响应抬升的缓冲超过 maxPooledJSONBufCap 时不入池
// （交 GC 回收），避免大缓冲长期驻留池内固化内存峰值
func encodeJSON(w io.Writer, v any) error {
	jb := jsonEncoderPool.Get().(*jsonBufEncoder)
	err := jb.enc.Encode(v)
	if err == nil {
		_, err = w.Write(jb.buf.Bytes())
	} else {
		err = fmt.Errorf("%w: %w", errJSONEncode, err)
	}
	jb.buf.Reset()
	if jb.buf.Cap() > maxPooledJSONBufCap {
		return err
	}
	jsonEncoderPool.Put(jb)
	return err
}

// ResponseHandler 自定义成功响应的写入逻辑，res 为 handler 的第一个返回值
type ResponseHandler func(w http.ResponseWriter, r *http.Request, res any)

// ErrorHandler 自定义错误响应的写入逻辑，err 为中间件链或 handler 产生的错误
type ErrorHandler func(w http.ResponseWriter, r *http.Request, err error)

// PanicHandler 自定义 panic 恢复的处理逻辑，recovered 为 recover() 捕获的值。
// http.ErrAbortHandler 不会到达这里：框架原样重新 panic，交由 net/http 中止请求。
type PanicHandler func(w http.ResponseWriter, r *http.Request, recovered any)

type HttpEngine struct {
	Router            *Router
	OnNotFound        func(w http.ResponseWriter, r *http.Request) // 未命中路由回调，默认 DefaultNotFoundHandler
	OnResponse        ResponseHandler                              // 成功响应回调，默认 DefaultResponseHandler
	OnError           ErrorHandler                                 // 错误响应回调，默认 DefaultErrorHandler
	OnValidationError ErrorHandler                                 // 参数校验失败回调，默认 DefaultValidationErrorHandler
	OnPanic           PanicHandler                                 // panic 恢复回调，默认 DefaultPanicHandler
	// MaxBodyBytes 请求体整体大小上限（字节），绑定前用 http.MaxBytesReader 包装 r.Body，
	// 超限时绑定失败并映射为 400；0 表示框架不额外限制（urlencoded 表单仍受 ParseForm 固有的 10 MB 上限）。
	// 对 JSON/表单/multipart 等所有请求体统一生效，
	// 防止超大请求体造成的内存/磁盘 DoS。NewEngine 默认 32 MB（defaultMaxBodyBytes），
	// 需要更大请求体的场景（如文件服务）由调用方显式调大或置 0
	MaxBodyBytes int64
	// MultipartFormMaxMemory multipart/form-data 解析的内存缓冲上限（字节），
	// 超出部分写入临时文件；默认 32 MB。
	MultipartFormMaxMemory int64
}

// NewEngine 创建带有全部默认回调的 HttpEngine：OnNotFound/OnResponse/OnError/
// OnValidationError/OnPanic 分别指向对应的 Default* 处理器；
// MaxBodyBytes 默认 32 MB（defaultMaxBodyBytes），MultipartFormMaxMemory 默认 32 MB。
func NewEngine() *HttpEngine {
	return &HttpEngine{
		Router:            NewRouter(),
		OnNotFound:        DefaultNotFoundHandler,
		OnResponse:        DefaultResponseHandler,
		OnError:           DefaultErrorHandler,
		OnValidationError: DefaultValidationErrorHandler,
		OnPanic:           DefaultPanicHandler,
		// 默认请求体上限 32 MB：防止默认配置下超大 JSON/表单请求体造成内存耗尽型 DoS
		MaxBodyBytes:           defaultMaxBodyBytes,
		MultipartFormMaxMemory: 32 << 20, // 32 MB
	}
}

// WantHtml 判断请求头 Accept 是否包含 text/html 或 text/plain，
// 包含则返回 true（倾向于 HTML/纯文本响应），否则返回 false
func WantHtml(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html") || strings.Contains(accept, "text/plain")
}

// DefaultResponseHandler 默认成功响应：若 handler 已写入响应（如文件下载、调用过 Write/Flush 等）
// 则跳过；仅设置响应头不会跳过，自定义 Content-Type 会被默认回调覆盖。否则以统一 JSON 结构返回 res。
// res 无法编码为 JSON（如含 func/chan 字段）时不写出任何 JSON 片段，改为 500 +
// text/plain 正文 "internal server error"；编码成功后写入失败（如客户端断开）仅记录日志。
func DefaultResponseHandler(w http.ResponseWriter, r *http.Request, res any) {
	if IsResponseWritten(w) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	err := encodeJSON(w, Response{Data: res, Code: 0, Message: "success"})
	if err == nil {
		return
	}
	slog.Error("json encode failed in DefaultResponseHandler", "zckg", "zchttp", "error", err, "path", r.URL.Path)
	if errors.Is(err, errJSONEncode) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("internal server error"))
	}
}

// DefaultErrorHandler 默认错误响应：若响应已写入则跳过（避免重复写头）；
// 否则根据 WantHtml 决定返回 HTML 或统一 JSON 结构，状态码统一为 500。
// 客户端仅收到通用 "internal server error" 消息，错误详情只写入服务端日志，
// 防止泄露业务内部信息（与 DefaultPanicHandler 对齐）。
func DefaultErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if IsResponseWritten(w) {
		return
	}
	slog.Error("request failed with internal error", "zckg", "zchttp", "error", err, "method", r.Method, "path", r.URL.Path)
	if WantHtml(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("<h1>500 Internal Server Error</h1><p>internal server error</p>"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	if encErr := encodeJSON(w, Response{Data: nil, Code: http.StatusInternalServerError, Message: "internal server error"}); encErr != nil {
		slog.Error("json encode failed in DefaultErrorHandler", "zckg", "zchttp", "error", encErr, "path", r.URL.Path)
	}
}

// DefaultValidationErrorHandler 默认参数校验失败响应：若响应已写入则跳过；
// 否则根据 WantHtml 决定返回 HTML 或统一 JSON 结构，状态码统一为 400。
// 与 DefaultErrorHandler 的隐藏策略不同：校验/绑定错误属客户端可修正错误，
// 错误详情（err.Error()）直接透出给客户端
func DefaultValidationErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if IsResponseWritten(w) {
		return
	}
	if WantHtml(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("<h1>400 Bad Request</h1><p>" + html.EscapeString(err.Error()) + "</p>"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if encErr := encodeJSON(w, Response{Data: nil, Code: http.StatusBadRequest, Message: err.Error()}); encErr != nil {
		slog.Error("json encode failed in DefaultValidationErrorHandler", "zckg", "zchttp", "error", encErr, "path", r.URL.Path)
	}
}

// DefaultPanicHandler 默认 panic 恢复处理：用 slog 将 panic 信息与堆栈输出到日志，向客户端返回 500 错误响应。
// 响应体仅包含 "internal server error" 通用消息，不向客户端暴露完整堆栈，防止泄露服务端内部结构。
func DefaultPanicHandler(w http.ResponseWriter, r *http.Request, recovered any) {
	stack := debug.Stack()
	slog.Error("panic recovered",
		"zckg", "zchttp",
		"method", r.Method,
		"path", r.URL.Path,
		"error", recovered,
		"stack", string(stack),
	)
	if IsResponseWritten(w) {
		return
	}
	if WantHtml(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("<h1>500 Internal Server Error</h1><p>internal server error</p>"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	if encErr := encodeJSON(w, Response{Data: nil, Code: http.StatusInternalServerError, Message: "internal server error"}); encErr != nil {
		slog.Error("json encode failed in DefaultPanicHandler", "zckg", "zchttp", "error", encErr, "path", r.URL.Path)
	}
}

// DefaultNotFoundHandler 默认未命中路由响应：根据 WantHtml 决定返回 HTML 或统一 JSON 结构，
// 状态码统一为 404
func DefaultNotFoundHandler(w http.ResponseWriter, r *http.Request) {
	if IsResponseWritten(w) {
		return
	}
	if WantHtml(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<h1>404 Not Found</h1><p>" + html.EscapeString(r.URL.Path) + "</p>"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	if encErr := encodeJSON(w, Response{Data: nil, Code: http.StatusNotFound, Message: "not found"}); encErr != nil {
		slog.Error("json encode failed in DefaultNotFoundHandler", "zckg", "zchttp", "error", encErr, "path", r.URL.Path)
	}
}

func invokePanicHandler(handler PanicHandler, w http.ResponseWriter, r *http.Request, recovered any) {
	defer func() {
		if handlerPanic := recover(); handlerPanic != nil {
			slog.Error("panic handler panicked",
				"zckg", "zchttp",
				"method", r.Method,
				"path", r.URL.Path,
				"error", handlerPanic,
				"stack", string(debug.Stack()),
			)
			if !IsResponseWritten(w) {
				w.WriteHeader(http.StatusInternalServerError)
			}
		}
	}()
	handler(w, r, recovered)
}

// ServeHTTP 实现 http.Handler，是请求处理的总入口：
//  1. MaxBodyBytes > 0 时以 http.MaxBytesReader 包裹请求体（超限绑定失败映射为 400）；
//  2. 路由查找：基数树匹配，静态段 > 参数段 > 通配尾段，前者分支失败依次回溯（末尾斜杠归一化）；
//  3. 构造 Req 并绑定 query/body/路径参数与请求阶段默认值（Req 嵌入 KeepRawBody 时不绑定 body；
//     绑定失败不提前返回，错误随中间件链穿透到 core 层）；
//  4. 执行洋葱模型中间件链；*BindingError/*ValidationError 路由到 OnValidationError
//     （默认 400），其余错误路由到 OnError（默认 500）；panic 由 recover 捕获后交 OnPanic
//     （http.ErrAbortHandler 除外，原样重新 panic 交 net/http 中止请求）。
func (e *HttpEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 整体请求体大小限制（MaxBodyBytes > 0 时生效）：超限请求在绑定阶段收到
	// *http.MaxBytesError 并映射为 400，防止超大请求体造成内存/磁盘 DoS
	if e.MaxBodyBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, e.MaxBodyBytes)
	}

	// 从池中取出 ResponseWriter 包装器以跟踪响应是否已被写入（提前获取，以便 panic 恢复时也能使用）
	rw := acquireResponseWriter(w)
	defer releaseResponseWriter(rw)

	// 所有请求（包括 404）都在结束时限量排空并关闭入口请求体。
	if r.Body != nil {
		body := r.Body
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(body, maxBodyDrainBytes))
			_ = body.Close()
		}()
	}

	var st *requestState
	// panic 捕获使用中间件链最后一次 next(w, r) 提交的当前对象；自定义 OnPanic
	// 若再次 panic，则记录日志并在尚未写响应时兜底返回 500，不再向 net/http 传播。
	// http.ErrAbortHandler 例外：原样重新 panic，保留 net/http「中止请求且不记录 panic」的语义。
	defer func() {
		if recovered := recover(); recovered != nil {
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			currentW, currentR := http.ResponseWriter(rw), r
			if st != nil {
				currentW, currentR = st.w, st.req
			}
			invokePanicHandler(e.OnPanic, currentW, currentR, recovered)
		}
	}()

	// 1. 查找路由：在基数树上匹配（静态段 > 参数段 > 通配尾段，前者分支失败依次回溯；
	//    末尾斜杠归一化，使 /hello 与 /hello/ 等价）
	normalizedPath := normalizePath(r.URL.Path)
	entry, paramValues := e.Router.match(r.Method, normalizedPath)
	if entry == nil {
		e.OnNotFound(rw, r)
		return
	}

	ctx := r.Context()
	// 将请求作用域的全部状态（*HttpEngine、*http.Request、包装后的 ResponseWriter）
	// 合并为单个 requestState 一次性注入 ctx（仅一次 context.WithValue），
	// 供 handler 通过 EngineFromContext / RequestFromContext / ResponseWriterFromContext 获取
	st = &requestState{engine: e, req: r, w: rw}
	ctx = context.WithValue(ctx, stateKey, st)

	// 2. 命中路由后立即构造 Req 并绑定请求数据（不做参数校验），
	//    使中间件可通过 BoundReqFromContext 提前检查请求数据
	//    使用注册阶段预计算的 reqElemType 与 reqMeta，始终创建指向结构体的指针用于参数绑定
	var reqPtr reflect.Value
	reqPtr = reflect.New(entry.reqElemType)
	reqPtr.Elem().Set(entry.defaultReq)
	if entry.needsDeepCopy {
		// 模板中存在非 nil 引用类型字段（指针/切片/map），
		// 深拷贝以断开共享，确保并发请求间不共享底层内存
		deepCopyDefaults(reqPtr.Elem())
	}

	if err := bindRequestData(r, reqPtr, entry.reqMeta, e.MultipartFormMaxMemory, entry.keepRawBody); err != nil {
		// 绑定失败不提前返回，将错误存入状态，随中间件链穿透到 core 层再处理
		st.bindingErr = NewBindingError(err)
	} else if len(entry.pathParams) > 0 {
		// 路由路径参数在 query/body 之后绑定，覆盖同名参数；转换失败同样走 BindingError 通道（400）
		if err := bindPathParams(reqPtr, entry.pathParams, paramValues); err != nil {
			st.bindingErr = NewBindingError(err)
		}
	}

	// 请求阶段重新应用默认值：补填 JSON/表单绑定后动态创建的子元素（切片/数组/map/nested struct ptr）中的默认值。
	// requestPhase=true：仅填充 nil 指针字段，值类型（int/string/bool）跳过以避免覆盖用户显式传入的零值。
	// 仅当注册阶段预计算存在带 default 的指针字段时才执行，避免无意义的递归遍历。
	if entry.needsRequestPhaseDefaults {
		applyDefaults(reqPtr, entry.reqMeta, true)
	}

	// 3. 将解析后的 Req 存入状态，供中间件与 core 层通过 BoundReqFromContext 获取
	//    （即使绑定失败也存入，中间件可通过 BoundReqFromContext 拿到错误）
	st.boundReq = reqPtr.Interface()

	// 4. 洋葱模型核心层：参数校验 + 反射调用 handler
	//    直接使用闭包捕获的 reqPtr（绑定阶段产物），避免再从 ctx 取值并重复反射
	//    ctx 为链上最近一次 next 传入的 request 对应的上下文（中间件 r.WithContext 注入的值对 handler 可见）
	core := func(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
		// 绑定阶段失败时不提前返回，错误随中间件链穿透到 core 层再统一处理
		if st.bindingErr != nil {
			return st.bindingErr
		}
		// 校验 Req（required 字段 + 自定义 Validator）
		// 使用注册阶段预计算的 reqMeta，避免请求阶段重复反射解析；
		// needsNonzeroValidation 为传递性标记：类型树任意深度存在 nonzero 字段才执行遍历
		if err := validateRequest(reqPtr, entry.reqMeta, entry.needsNonzeroValidation); err != nil {
			return err
		}

		// 根据 Req 声明类型决定传入指针还是值（使用注册阶段预计算的结果）
		var reqArg reflect.Value
		if entry.reqIsPtr {
			reqArg = reqPtr
		} else {
			reqArg = reqPtr.Elem()
		}

		// 反射调用 handler: func(ctx context.Context, req Req) (Res, error)
		results := entry.handlerVal.Call([]reflect.Value{
			reflect.ValueOf(ctx),
			reqArg,
		})

		// 处理返回值：成功交由响应回调，失败则返回 error 交由上层处理
		// typed-nil 归一化（见 isNilError）：handler 返回 (*MyErr)(nil) 等 typed-nil 错误时视为成功
		if errVal, _ := results[1].Interface().(error); !isNilError(errVal) {
			return errVal
		}

		// 成功：将 Res 写入共享状态，再交由响应回调处理（默认 JSON，可自定义为文件等）
		// Interface() 仅装箱一次复用，避免重复装箱分配
		res := results[0].Interface()
		st.res = res
		e.OnResponse(w, r, res)
		return nil
	}

	// 5. 构建洋葱模型中间件链并执行，错误传播到最外层时交由错误回调处理；
	// 绑定错误（*BindingError）与参数校验错误（*ValidationError）路由到 OnValidationError，
	// 其余错误路由到 OnError
	if err := runChain(entry.middlewares, ctx, rw, r, core); err != nil {
		var ve *ValidationError
		var be *BindingError
		if errors.As(err, &ve) || errors.As(err, &be) {
			e.OnValidationError(st.w, st.req, err)
		} else {
			e.OnError(st.w, st.req, err)
		}
	}
}

// Run 将引擎设置为 server 的 Handler 并调用 ListenAndServe 启动监听。
// 不包含优雅关闭逻辑；需要时由调用方自行管理所传入的 *http.Server（如 Shutdown）。
func (e *HttpEngine) Run(server *http.Server) error {
	server.Handler = e
	return server.ListenAndServe()
}
