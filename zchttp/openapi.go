package zchttp

import (
	"encoding"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// emptyField 供无字段上下文（如切片元素）复用，Tag 为空不会附加任何装饰信息
var emptyField reflect.StructField

var (
	jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerType = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
)

// isJSONByteSlice 判断 t 是否为“默认按 encoding/json 字节切片规则处理”的类型：
// 底层是 []byte，且没有自定义 JSON/Text 序列化方法。
// 请求侧仍用整数数组描述；响应侧（默认 JSON）才用 base64 字符串描述。
// json.RawMessage 等自定义 Marshaler 类型不在此列，文档中声明为不精确映射。
func isJSONByteSlice(t reflect.Type) bool {
	if t.Kind() != reflect.Slice || t.Elem().Kind() != reflect.Uint8 {
		return false
	}
	if t.Implements(jsonMarshalerType) || reflect.PointerTo(t).Implements(jsonMarshalerType) {
		return false
	}
	if t.Implements(textMarshalerType) || reflect.PointerTo(t).Implements(textMarshalerType) {
		return false
	}
	return true
}

// OpenAPIServer 描述一个服务端点
type OpenAPIServer struct {
	URL         string
	Description string
}

// OpenAPIInfo 文档元信息，由调用方在生成时提供
type OpenAPIInfo struct {
	Title           string
	Description     string
	Version         string
	Servers         []OpenAPIServer
	ResponseWrapper any // 自定义响应包装结构体样例；必须恰有一个带 json 名的 interface data 占位字段，非法配置 panic
}

// openAPIGenerator 承载一次生成过程中的可复用状态
type openAPIGenerator struct {
	schemas           map[string]any            // components/schemas
	typeNames         map[schemaKey]string      // 已注册的类型/角色/命名规则 → schema 名，避免重复与循环递归
	nameToType        map[string]schemaKey      // schema 名 → 注册键，用于命名去重
	reachedViaValue   map[reflect.Type]bool     // struct 类型是否被"值嵌套"路径到达（含顶层；仅请求侧）
	reachedByDefaults map[reflect.Type]bool     // struct 类型是否可被 applyDefaults 递归到达（仅请求侧）
	currentType       reflect.Type              // 当前正在生成 schema 的 struct 类型（decorate 据此判断上下文）
	responseWrapper   any                       // 自定义响应包装结构体样例
	wrapperData       map[string]map[string]any // 包装 schema 名 → 其 data schema，用于值/指针 Res 的包装判重
	// jsonWire 表示当前 schema 描述的是 encoding/json 的线上形态（JSON 请求体、响应）：
	// 此时 time_format 不生效（时间恒为 date-time）；[]byte 的请求/响应差异由 schemaRole 处理
	// （请求恒为字节数组，响应在默认 JSON 下为 base64 字符串）。
	// 为 false 时描述 query/form/multipart 绑定形态（时间标签生效）。
	jsonWire bool
	// suppressDefault 为 true 时 decorate 不输出 default（必选 path 参数的默认值永远不会生效）。
	suppressDefault bool
}

// schemaRole 区分同一 struct 类型参与的两种 schema 角色：
// 请求侧读取 default/nonzero，且仅在表单绑定形态（jsonWire=false）读取 time_format；
// JSON 请求体不读 time_format，[]byte 请求恒为字节数组；响应侧只描述实际序列化产物，
// 不读请求侧约束标签（响应无默认值填充、无校验，时间恒按 RFC3339 输出，[]byte 为 base64）。
type schemaRole uint8

const (
	roleRequest schemaRole = iota
	roleResponse
)

// responseSchemaSuffix 是响应角色 schema 名的固定后缀，
// 使同一类型同时用作 Req 与 Res 时，文档中两份 schema 可以被明确区分。
const responseSchemaSuffix = "Response"

// unvalidatedSchemaSuffix 标记仅通过多层容器到达、运行时不会执行 nonzero 校验的请求 schema。
// 该类变体不输出 required，避免文档比运行时更严；单层/值嵌套路径仍使用无后缀 schema。
const unvalidatedSchemaSuffix = "Unvalidated"

// schemaKey 区分同一类型的请求/响应角色、JSON 命名（encoding/json 规则）/ form 绑定名，
// 以及请求侧是否会被运行时 nonzero 校验到达（仅影响 required 推断）。
type schemaKey struct {
	t              reflect.Type
	form           bool
	role           schemaRole
	requireNonzero bool
}

// GenerateOpenAPI 遍历路由表，通过反射生成 OpenAPI 3.0 文档（map 形式，可序列化为 JSON）。
// ResponseWrapper 非 nil 时必须是结构体或结构体指针，所有参与输出的导出字段必须有显式 json 名，
// 且必须恰有一个 interface 字段作为业务响应 data 占位符；配置非法时 panic。
func GenerateOpenAPI(r *Router, info OpenAPIInfo) map[string]any {
	validateResponseWrapper(info.ResponseWrapper)
	g := &openAPIGenerator{
		schemas:           map[string]any{},
		typeNames:         map[schemaKey]string{},
		nameToType:        map[string]schemaKey{},
		reachedViaValue:   map[reflect.Type]bool{},
		reachedByDefaults: map[reflect.Type]bool{},
		responseWrapper:   info.ResponseWrapper,
		wrapperData:       map[string]map[string]any{},
	}

	// Pass 1：收集请求侧所有 struct 类型的嵌套上下文（值嵌套 vs 指针嵌套）。
	// 值嵌套（顶层 + 值类型 struct 字段）→ 注册阶段 fill 所有类型；
	// 指针嵌套（*Struct）→ 注册阶段无法到达，仅请求阶段 fill nil 指针。
	// 此信息在 decorate 中判断值类型字段的 default 是否应展示（default 只在请求侧 schema 出现）。
	g.collectTypeUsages(r)

	// Pass 1b：收集请求侧所有 struct 类型是否可被 applyDefaults 递归到达。
	// 指针字段的 default 仅在所属 struct 可被 defaults 到达时才展示。
	g.collectDefaultsReachability(r)

	infoMap := map[string]any{
		"title":   info.Title,
		"version": info.Version,
	}
	if info.Description != "" {
		infoMap["description"] = info.Description
	}

	doc := map[string]any{
		"openapi": "3.0.3",
		"info":    infoMap,
		"paths":   g.buildPaths(r),
	}
	if len(info.Servers) > 0 {
		servers := make([]any, 0, len(info.Servers))
		for _, s := range info.Servers {
			sv := map[string]any{"url": s.URL}
			if s.Description != "" {
				sv["description"] = s.Description
			}
			servers = append(servers, sv)
		}
		doc["servers"] = servers
	}
	if len(g.schemas) > 0 {
		doc["components"] = map[string]any{"schemas": g.schemas}
	}
	return doc
}

func (g *openAPIGenerator) buildPaths(r *Router) map[string]any {
	paths := map[string]any{}
	// 记录归一化 path+method 对应的原始模板：不同模板映射到同一 OpenAPI operation 时
	// 无法无损表达，必须显式报错而不是静默覆盖。
	type operationKey struct {
		path   string
		method string
	}
	operationOwners := make(map[operationKey]string, len(r.routes))
	// 排序 method 与 path 保证输出确定性（不同包同名类型的 schema 序号稳定，快照/增量 diff 友好）
	sortedRoutes := make([]routeRecord, len(r.routes))
	copy(sortedRoutes, r.routes)
	sort.Slice(sortedRoutes, func(i, j int) bool {
		if sortedRoutes[i].method != sortedRoutes[j].method {
			return sortedRoutes[i].method < sortedRoutes[j].method
		}
		return sortedRoutes[i].path < sortedRoutes[j].path
	})
	for _, rec := range sortedRoutes {
		// 参数路由的 {name}/{name...} 段声明为 path 参数并从 query 排除；
		// 静态路由无参数段，paramNames/pathParamNotes 为空集。
		// OpenAPI 无 {name...} 语法，转换为 {name} 形式；
		// OpenAPI 3.0 要求 path 参数必须 required:true，运行时通配语义写入 description。
		segments, perr := parseRoutePath(rec.path)
		if perr != nil {
			// 防御性跳过：Router 注册阶段已校验路径合法性，公开 API 无法构造非法 rec.path
			continue
		}
		paramNames := make(map[string]bool)
		pathParamNotes := make(map[string]string)
		pathParamDefaultable := make(map[string]bool)
		for _, seg := range segments {
			if !seg.isParam {
				continue
			}
			paramNames[seg.name] = true
			// 通配尾段零段命中不会写入字段，default 仍会生效；
			// 必选 {name} 的路径值必然覆盖 default，需要抑制展示。
			if seg.catchAll {
				pathParamDefaultable[seg.name] = true
				pathParamNotes[seg.name] = "运行时为通配尾段：捕获剩余路径（可为空）；OpenAPI 3.0 要求 path 参数必须声明为 required。"
			}
		}
		op := g.buildOperation(rec.method, rec.entry, paramNames, pathParamNotes, pathParamDefaultable)
		if op == nil {
			continue
		}
		// 路径模板转换为 OpenAPI 规范形式：{name...} → {name}（参数名不含 "."，替换无误伤）
		openapiPath := strings.ReplaceAll(rec.path, "...}", "}")
		method := strings.ToLower(rec.method)
		key := operationKey{path: openapiPath, method: method}
		if prev, ok := operationOwners[key]; ok && prev != rec.path {
			panic(fmt.Sprintf(
				"OpenAPI path conflict: %s %s and %s %s both map to %s %s; OpenAPI 3.0 cannot represent both templates in one operation",
				rec.method, prev, rec.method, rec.path, rec.method, openapiPath,
			))
		}
		operationOwners[key] = rec.path
		item, ok := paths[openapiPath].(map[string]any)
		if !ok {
			item = map[string]any{}
			paths[openapiPath] = item
		}
		item[method] = op
	}
	return paths
}

// collectTypeUsages 第一遍遍历：收集请求侧所有 struct 类型是否被"值嵌套"路径到达。
// 值嵌套（含顶层 Req 和值类型 struct 字段）→ 注册阶段 fill 所有类型；
// 指针嵌套（*Struct）或切片/map 元素 → 注册阶段无法到达，仅请求阶段 fill 指针类型。
// 此信息在 decorate 中判断值类型字段 default 是否应展示。
// 只遍历 Req：default 仅在请求角色 schema 中展示，响应不读该标签（见 schemaRole）。
func (g *openAPIGenerator) collectTypeUsages(r *Router) {
	for _, rec := range r.routes {
		entry := rec.entry
		if entry.reqType != nil {
			g.walkTypeUsage(derefType(entry.reqType), true, map[reflect.Type]bool{})
		}
	}
}

// walkTypeUsage 递归遍历类型树，标记 struct 类型的嵌套上下文。
// viaValue=true 表示从顶层到当前类型路径上所有 struct 均为值类型嵌套。
// visiting 用于检测自引用循环，防止无限递归。
func (g *openAPIGenerator) walkTypeUsage(t reflect.Type, viaValue bool, visiting map[reflect.Type]bool) {
	t = derefType(t)
	if t.Kind() != reflect.Struct {
		return
	}
	if viaValue {
		g.reachedViaValue[t] = true
	}
	// 自引用循环检测：当前类型已在递归栈中，跳过
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)

	for _, et := range taggedEmbeddedStructs(t) {
		g.walkTypeUsage(et, viaValue, visiting)
	}
	meta := buildStructMeta(t)
	for _, fm := range meta.fields {
		f := fm.field
		ft := f.Type
		switch ft.Kind() {
		case reflect.Ptr:
			// *Struct：子结构体无法被注册阶段到达，传递 viaValue=false
			g.walkTypeUsage(ft.Elem(), false, visiting)
		case reflect.Struct:
			// 值类型嵌套 struct：继承父级上下文
			g.walkTypeUsage(ft, viaValue, visiting)
		case reflect.Slice, reflect.Array:
			// 切片/数组元素是动态创建的，注册阶段无法预填
			elem := ft.Elem()
			if elem.Kind() == reflect.Ptr {
				elem = elem.Elem()
			}
			g.walkTypeUsage(elem, false, visiting)
		case reflect.Map:
			// map value 是动态创建的，注册阶段无法预填
			elem := ft.Elem()
			switch elem.Kind() {
			case reflect.Ptr:
				elem = elem.Elem()
			case reflect.Slice, reflect.Array:
				// map 值类型为切片/数组：穿透到元素类型
				elem = elem.Elem()
				if elem.Kind() == reflect.Ptr {
					elem = elem.Elem()
				}
			}
			g.walkTypeUsage(elem, false, visiting)
		default:
			// Interface / Func / Chan / UnsafePointer 等无法反射出 struct，无需处理
		}
	}
}

// collectDefaultsReachability 收集请求侧所有 struct 类型是否可被 applyDefaults 递归到达。
// 与 collectTypeUsages 的区别：
//   - collectTypeUsages 追踪"值嵌套"可达性（viaValue），仅值类型 default 展示依赖它
//   - collectDefaultsReachability 追踪"默认值填充"可达性（viaDefaults），指针字段 default 展示依赖它
//
// 可达性规则（与 applyDefaultsWithVisiting 一致）：
//   - 顶层 Req：可达
//   - 值类型 struct 字段：继承父级可达性
//   - 指针字段（*Struct）：继承父级可达性（applyDefaults 可跟随非 nil 指针）
//   - 指针包裹容器（*[]Struct / *[N]Struct / *map[K]Struct）：按解包后的容器处理
//   - 切片/数组元素：继承父级可达性（applyDefaults 可遍历切片元素）
//   - map 值类型为 Struct 或 *Struct：继承父级可达性
//   - map 值类型为 Slice/Array：不可达（applyDefaults 无法穿透此类多层容器）
//
// 只遍历 Req：default 只在请求角色 schema 中展示（Res 不执行默认值填充，也不读该标签）。
func (g *openAPIGenerator) collectDefaultsReachability(r *Router) {
	for _, rec := range r.routes {
		entry := rec.entry
		if entry.reqType != nil {
			g.walkDefaultsReachability(derefType(entry.reqType), true, map[reflect.Type]bool{})
		}
	}
}

// walkDefaultsReachability 递归遍历类型树，标记 struct 类型是否可被 applyDefaults 到达。
// viaDefaults 表示从顶层到当前类型路径上是否所有边都可通过 applyDefaults 穿透。
// visiting 用于检测自引用循环，防止无限递归。
func (g *openAPIGenerator) walkDefaultsReachability(t reflect.Type, viaDefaults bool, visiting map[reflect.Type]bool) {
	t = derefType(t)
	if t.Kind() != reflect.Struct {
		return
	}
	if viaDefaults {
		g.reachedByDefaults[t] = true
	}
	// 自引用循环检测
	if visiting[t] {
		return
	}
	visiting[t] = true
	defer delete(visiting, t)

	for _, et := range taggedEmbeddedStructs(t) {
		g.walkDefaultsReachability(et, viaDefaults, visiting)
	}
	meta := buildStructMeta(t)
	for _, fm := range meta.fields {
		f := fm.field
		ft := f.Type
		// 指针包裹容器需先解包，否则只接受 struct 的递归入口会漏掉容器元素。
		if ft.Kind() == reflect.Ptr {
			switch ft.Elem().Kind() {
			case reflect.Slice, reflect.Array, reflect.Map:
				ft = ft.Elem()
			}
		}
		switch ft.Kind() {
		case reflect.Ptr:
			// *Struct：applyDefaults 可跟随非 nil 指针，viaDefaults 不变
			g.walkDefaultsReachability(ft.Elem(), viaDefaults, visiting)
		case reflect.Struct:
			// 值类型嵌套 struct：继承父级上下文
			g.walkDefaultsReachability(ft, viaDefaults, visiting)
		case reflect.Slice, reflect.Array:
			// 切片/数组元素：applyDefaults 可遍历，viaDefaults 不变
			elem := ft.Elem()
			if elem.Kind() == reflect.Ptr {
				elem = elem.Elem()
			}
			g.walkDefaultsReachability(elem, viaDefaults, visiting)
		case reflect.Map:
			// map 值类型为 Struct 或 *Struct：applyDefaults 可穿透，viaDefaults 不变
			// map 值类型为 Slice/Array：applyDefaults 无法穿透，viaDefaults=false
			elem := ft.Elem()
			elemReachable := viaDefaults
			switch elem.Kind() {
			case reflect.Ptr:
				elem = elem.Elem()
			case reflect.Slice, reflect.Array:
				elemReachable = false
				elem = elem.Elem()
				if elem.Kind() == reflect.Ptr {
					elem = elem.Elem()
				}
			}
			g.walkDefaultsReachability(elem, elemReachable, visiting)
		default:
			// Interface / Func / Chan / UnsafePointer 等无法反射出 struct，无需处理
		}
	}
}

// buildOperation 构造单个操作对象（parameters/requestBody/responses/tags/summary/deprecated）。
// paramNames 为路径模板中的 {name}/{name...} 参数名集合（无参数段的路由为空集）：所有方法均声明
// path 参数（含被 ignore 的字段——path 声明受规范强制，见 buildPathParams），
// GET/DELETE/HEAD 不再重复展示为 query；pathParamNotes 为通配尾段的运行时语义说明。
// Req 嵌入 KeepRawBody 时与 GET 同样只绑定 query：其余方法的非路径字段输出为 query 参数，
// requestBody 输出通用声明 {"content": {"*/*": {"schema": {}}}}（接受任意请求体、原样处理，不从字段推导）。
// pathParamDefaultable 标记哪些 path 参数在零段命中时仍会保留 default：
// 通配尾段 {name...} 为 true，必选 {name} 为 false（路径值必然覆盖 default）。
// 只有为 true 时才在 schema 展示 default。
func (g *openAPIGenerator) buildOperation(method string, entry *routeEntry, paramNames map[string]bool, pathParamNotes map[string]string, pathParamDefaultable map[string]bool) map[string]any {
	// 使用注册阶段预计算的类型信息，避免重复反射
	if entry.reqType == nil || entry.resType == nil {
		return nil
	}
	reqType := derefType(entry.reqType)

	opMeta := entry.opMeta

	op := map[string]any{}
	if len(opMeta.tags) > 0 {
		tags := make([]any, len(opMeta.tags))
		for i, t := range opMeta.tags {
			tags[i] = t
		}
		op["tags"] = tags
	}
	if opMeta.summary != "" {
		op["summary"] = opMeta.summary
	} else {
		op["summary"] = shortFuncName(entry.handlerName)
	}
	if opMeta.description != "" {
		op["description"] = opMeta.description
	}
	if opMeta.deprecated {
		op["deprecated"] = true
	}

	var params []any
	if len(paramNames) > 0 {
		params = append(params, g.buildPathParams(reqType, entry.reqMeta, paramNames, pathParamNotes, pathParamDefaultable)...)
	}
	switch method {
	case http.MethodGet, http.MethodDelete, http.MethodHead:
		params = append(params, g.buildQueryParams(reqType, entry.reqMeta, paramNames)...)
	default:
		if entry.keepRawBody {
			params = append(params, g.buildQueryParams(reqType, entry.reqMeta, paramNames)...)
			op["requestBody"] = map[string]any{
				"content": map[string]any{"*/*": map[string]any{"schema": map[string]any{}}},
			}
		} else if body := g.buildRequestBody(reqType, entry.reqMeta, requestBodyRequired(entry, paramNames)); body != nil {
			op["requestBody"] = body
		}
	}
	if len(params) > 0 {
		op["parameters"] = params
	}

	op["responses"] = g.buildResponses(entry.resType)
	return op
}

// buildQueryParams 为 GET/DELETE/HEAD 生成 query 参数列表。
// meta 为注册阶段预计算的 structMeta，直接使用其字段名和 requiredByNonzero 判定，避免重复反射遍历。
// paramNames 为路径参数名集合：绑定到路径参数的字段不作为 query 参数展示。
// 仅保留 query 绑定实际可写入的类型（标量、标量指针与标量切片），跳过数组、map、
// 嵌套结构体、多层容器与指针包裹的容器；展示无法绑定的参数会误导 API 使用者；
// 文件字段一并跳过（GET 无 multipart）。
// 带 deprecated:"true" 的字段在 Parameter Object 顶层输出 deprecated: true。
func (g *openAPIGenerator) buildQueryParams(reqType reflect.Type, meta structMeta, paramNames map[string]bool) []any {
	if reqType.Kind() != reflect.Struct {
		return nil
	}
	// 设置当前类型上下文（与 registerStructSchema 一致），
	// 否则 decorate 无法判定顶层 Req 的值类型字段 default 是否应展示
	prevType := g.currentType
	g.currentType = reqType
	defer func() { g.currentType = prevType }()
	// query 参数描述的是表单绑定形态：time_format 生效，[]byte 为整数数组
	prevJSON := g.jsonWire
	g.jsonWire = false
	defer func() { g.jsonWire = prevJSON }()
	var params []any
	for _, fm := range meta.fields {
		if fm.name == "" || fm.name == "-" {
			continue
		}
		if paramNames[fm.name] {
			continue // 绑定到路径参数的字段，声明为 path 参数而非 query
		}
		f := fm.field
		if isIgnored(f) {
			continue
		}
		if fm.isFile || fm.isFileSlice {
			continue // 文件字段无法经 query 绑定（GET 无 multipart）
		}
		if !isQueryBindableType(f.Type) {
			continue // 仅标量与标量切片可绑定；数组/容器/嵌套结构体展示会误导调用方
		}
		param := map[string]any{
			"name":     fm.name,
			"in":       "query",
			"required": fm.requiredByNonzero(),
			"schema":   g.typeToSchema(f.Type, f, 0, roleRequest, true, 0),
		}
		if isDeprecated(f) {
			param["deprecated"] = true
		}
		params = append(params, param)
	}
	return params
}

// buildPathParams 为所有方法的参数路由 {name}/{name...} 段声明 path 参数。
// path 声明受 OpenAPI 规范强制（每个模板表达式都必须有对应参数），因此**不受 ignore 影响**：
// 被 ignore 的路径字段仍声明为 path 参数，只是不再出现在 body schema 与 query 中，
// 从而避免生成"占位符无对应声明"的非法文档。
// meta 为注册阶段预计算的 structMeta；paramNames 为路径模板中的参数名集合；
// pathParamNotes 为通配尾段（{name...}）的运行时语义说明；
// pathParamDefaultable 标记参数在零段命中时是否会保留 default；必选 {name} 不展示无效的 default。
// OpenAPI 3.0 强制 path 参数 required:true，因此所有 path 参数一律输出 required:true，
// 通配语义只能通过 description 表达（生成文档仍可被规范校验器接受）。
// 带 deprecated:"true" 的字段在 Parameter Object 顶层输出 deprecated: true。
func (g *openAPIGenerator) buildPathParams(reqType reflect.Type, meta structMeta, paramNames map[string]bool, pathParamNotes map[string]string, pathParamDefaultable map[string]bool) []any {
	if reqType.Kind() != reflect.Struct {
		return nil
	}
	// 设置当前类型上下文（与 registerStructSchema 一致），保证 decorate 判定正确
	prevType := g.currentType
	g.currentType = reqType
	defer func() { g.currentType = prevType }()
	// path 参数描述的是路径段绑定形态：time_format 生效，[]byte 不适用于路径参数
	prevJSON := g.jsonWire
	g.jsonWire = false
	defer func() { g.jsonWire = prevJSON }()
	var params []any
	for _, fm := range meta.fields {
		if !paramNames[fm.name] {
			continue
		}
		f := fm.field
		prevSuppress := g.suppressDefault
		g.suppressDefault = !pathParamDefaultable[fm.name]
		schema := g.typeToSchema(f.Type, f, 0, roleRequest, true, 0)
		g.suppressDefault = prevSuppress
		param := map[string]any{
			"name":     fm.name,
			"in":       "path",
			"required": true,
			"schema":   schema,
		}
		if note := pathParamNotes[fm.name]; note != "" {
			param["description"] = note
		}
		if isDeprecated(f) {
			param["deprecated"] = true
		}
		params = append(params, param)
	}
	return params
}

// requestBodyRequired 判断省略 body 且没有 query 值时，默认 Req 模板能否通过内建 nonzero 校验。
// 路径参数由路由匹配单独提供，不构成 body 必填依据；自定义 Validator 属任意业务代码，不静态推导。
func requestBodyRequired(entry *routeEntry, paramNames map[string]bool) bool {
	if !entry.needsNonzeroValidation {
		return false
	}
	meta := entry.reqMeta
	if len(paramNames) > 0 {
		fields := make([]fieldMeta, 0, len(meta.fields))
		for _, fm := range meta.fields {
			if !paramNames[fm.name] {
				fields = append(fields, fm)
			}
		}
		meta.fields = fields
	}
	reqPtr := reflect.New(entry.reqElemType)
	reqPtr.Elem().Set(entry.defaultReq)
	return validateNonzero(reqPtr, meta) != nil
}

// buildRequestBody 为携带请求体的方法生成 requestBody；含文件字段时使用 multipart/form-data。
// application/json 的 schema 按 encoding/json 字段规则命名（与运行时 JSON 解码一致），
// 此时 time_format 不生效、[]byte 仍按请求字节数组描述；multipart/form-data 的顶层 schema
// 按 form 优先绑定名命名，仅保留表单绑定实际可写入的扁平字段。
// required 表示省略 body 时默认 Req 模板无法通过内建 nonzero 校验。
func (g *openAPIGenerator) buildRequestBody(reqType reflect.Type, meta structMeta, required bool) map[string]any {
	if reqType.Kind() != reflect.Struct {
		return nil
	}
	contentType := "application/json"
	form := hasFileField(meta)
	if form {
		contentType = "multipart/form-data"
	}
	prevJSON := g.jsonWire
	g.jsonWire = !form
	defer func() { g.jsonWire = prevJSON }()
	return map[string]any{
		"required": required,
		"content": map[string]any{
			contentType: map[string]any{
				"schema": g.registerRequestSchema(reqType, meta, form, true),
			},
		},
	}
}

// buildResponses 生成响应对象：成功统一返回 200（与 HttpEngine 默认响应行为一致）；响应体统一包装为 Response 结构。
func (g *openAPIGenerator) buildResponses(resType reflect.Type) map[string]any {
	prevJSON := g.jsonWire
	g.jsonWire = true // 响应由 encoding/json 序列化
	defer func() { g.jsonWire = prevJSON }()
	return map[string]any{
		"200": map[string]any{
			"description": "成功",
			"content": map[string]any{
				"application/json": map[string]any{
					"schema": g.wrapResponseSchema(resType),
				},
			},
		},
	}
}

// wrapResponseSchema 将 Res 结构体包装进统一的响应结构。
// 若设置了 responseWrapper，则通过反射推导自定义包装 schema；否则使用默认 Response{data,code,message}。
// Res 以响应角色注册：只描述序列化产物，不读取 default/nonzero/time_format 等请求侧标签。
// 顶层 *Res 保留指针语义：handler 返回 nil 时 data 序列化为 null，故 data schema 外层加 nullable
// （$ref 不能有兄弟键，用 allOf 承载）。值类型 Res 不可能为 null，不加。
func (g *openAPIGenerator) wrapResponseSchema(resType reflect.Type) map[string]any {
	rt := derefType(resType)
	dataSchema := g.registerResponseSchema(rt)
	resName := g.typeNames[schemaKey{t: rt, role: roleResponse}]
	if resName == "" {
		resName = "AnonymousStruct"
	}
	if resType.Kind() == reflect.Ptr {
		dataSchema = map[string]any{"nullable": true, "allOf": []any{dataSchema}}
	}
	// 包装层沿用文档约定的 Response_<Type>：从响应数据 schema 名去掉固定的角色后缀
	base := "Response_" + strings.TrimSuffix(resName, responseSchemaSuffix)
	// 同一 Res 类型可能同时以值与指针形式返回，两者的 data 可空性不同，
	// 不能共用一份包装 schema：按已登记的 data schema 判重，冲突时追加序号。
	name := base
	for i := 2; ; i++ {
		prev, used := g.wrapperData[name]
		if !used {
			g.wrapperData[name] = dataSchema
			g.schemas[name] = g.buildWrapperProperties(dataSchema)
			break
		}
		if reflect.DeepEqual(prev, dataSchema) {
			break
		}
		name = base + strconv.Itoa(i)
	}
	return refSchema(name)
}

func validateResponseWrapper(wrapper any) reflect.Type {
	if wrapper == nil {
		return nil
	}
	wt := derefType(reflect.TypeOf(wrapper))
	if wt.Kind() != reflect.Struct {
		panic(fmt.Sprintf("zchttp: OpenAPI ResponseWrapper must be a struct or pointer to struct, got %T", wrapper))
	}
	placeholders := 0
	for i := 0; i < wt.NumField(); i++ {
		f := wt.Field(i)
		if f.PkgPath != "" {
			continue
		}
		jsonTag := f.Tag.Get("json")
		if isJSONTagOmitted(jsonTag) {
			continue
		}
		jsonName := parseJSONName(jsonTag)
		if jsonName == "" {
			panic(fmt.Sprintf("zchttp: OpenAPI ResponseWrapper field %s.%s must declare a non-empty json name or json:\"-\"", wt.Name(), f.Name))
		}
		if f.Type.Kind() == reflect.Interface {
			placeholders++
		}
	}
	if placeholders != 1 {
		panic(fmt.Sprintf("zchttp: OpenAPI ResponseWrapper %s must contain exactly one exported interface data placeholder with a valid json name, got %d", wt.String(), placeholders))
	}
	return wt
}

// buildWrapperProperties 根据 responseWrapper 构建响应包装的 schema properties。
// nil 使用默认 {data, code, message}；自定义结构体已通过 validateResponseWrapper 校验。
func (g *openAPIGenerator) buildWrapperProperties(dataSchema map[string]any) map[string]any {
	if g.responseWrapper == nil {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"data":    dataSchema,
				"code":    map[string]any{"type": "integer"},
				"message": map[string]any{"type": "string"},
			},
		}
	}

	wt := validateResponseWrapper(g.responseWrapper)
	props := map[string]any{}
	for i := 0; i < wt.NumField(); i++ {
		f := wt.Field(i)
		if f.PkgPath != "" {
			continue
		}
		jsonTag := f.Tag.Get("json")
		if isJSONTagOmitted(jsonTag) {
			continue
		}
		jsonName := parseJSONName(jsonTag)
		if f.Type.Kind() == reflect.Interface {
			props[jsonName] = dataSchema
		} else {
			props[jsonName] = g.typeToSchema(f.Type, f, 0, roleResponse, false, 0)
		}
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
	}
}

// isJSONTagOmitted 判定 json 标签是否为精确的排除标记 "-"。
// encoding/json 中 json:"-," 不是排除，而是把字段命名为 "-"；这里必须区分两者。
func isJSONTagOmitted(tag string) bool {
	return tag == "-"
}

// parseJSONName 从 json 标签中提取字段名（去掉 omitempty 等选项）
// parseJSONName 从 json 标签中提取字段名（去掉选项）：解析结果与 encoding/json 一致，
// 无显式名或标签非法时返回空串。
func parseJSONName(tag string) string {
	name, ok := jsonMemberName(tag)
	if !ok {
		return ""
	}
	return name
}

// registerRequestSchema 以请求角色注册结构体 schema：属性名按 form（multipart 顶层请求体）
// 或 encoding/json 规则生成。form=true 时 default/nonzero/time_format 等表单约束标签生效；
// form=false（JSON 请求体）只读 default/nonzero，time_format 不参与；[]byte 在请求侧仍为字节数组。
// requireNonzero 表示该 struct 是否能被运行时 nonzero 校验到达；false 时生成 Unvalidated 变体且不输出 required。
func (g *openAPIGenerator) registerRequestSchema(t reflect.Type, meta structMeta, form bool, requireNonzero bool) map[string]any {
	return g.registerStructSchema(t, meta, form, roleRequest, requireNonzero)
}

// registerResponseSchema 以响应角色注册结构体 schema：只描述实际序列化产物，
// 键名按 encoding/json 规则，不读取 default/nonzero/time_format（响应无默认值填充、无校验、
// 时间恒由 encoding/json 按 RFC3339 输出），故不需要 structMeta。
func (g *openAPIGenerator) registerResponseSchema(t reflect.Type) map[string]any {
	return g.registerStructSchema(t, structMeta{}, false, roleResponse, false)
}

// hasRuntimeNonzero 判断 struct 在“运行时可校验路径”上是否存在会产生 required 的 nonzero 字段。
// 递归规则与 validateNonzeroWalk 一致：struct 字段可继续下探；容器只允许一层，
// 进入 struct 后容器层数清零；containerDepth>1 的容器子树不再计入。
// 用于判断 Unvalidated schema 是否真的与普通 schema 不同：没有运行时可达的 required 时可复用基础名称。
func hasRuntimeNonzero(t reflect.Type, containerDepth int, visiting map[reflect.Type]bool) bool {
	t = derefType(t)
	if visiting == nil {
		visiting = make(map[reflect.Type]bool)
	}
	if visiting[t] {
		return false
	}
	visiting[t] = true
	defer delete(visiting, t)

	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		if containerDepth >= 1 {
			return false
		}
		return hasRuntimeNonzero(t.Elem(), containerDepth+1, visiting)
	case reflect.Struct:
		for _, fm := range buildStructMeta(t).fields {
			if fm.requiredByNonzero() {
				return true
			}
			// 进入新 struct 字段后容器层数从 0 重新计算。
			if hasRuntimeNonzero(fm.field.Type, 0, visiting) {
				return true
			}
		}
	}
	return false
}

// schemaBaseName 返回类型在指定角色下的 schema 基础名：请求角色用类型名，
// 响应角色固定追加 "Response" 后缀；请求侧的 Unvalidated 变体追加对应后缀，
// 使单层/值嵌套路径与仅多层容器路径的两份 schema 可区分。
func schemaBaseName(t reflect.Type, role schemaRole, requireNonzero bool) string {
	base := t.Name()
	if base == "" {
		base = "AnonymousStruct"
	}
	if role == roleResponse {
		base += responseSchemaSuffix
	} else if !requireNonzero {
		base += unvalidatedSchemaSuffix
	}
	return base
}

// registerStructSchema 将结构体注册到 components/schemas 并返回 $ref 引用。
// form=false 时属性集合与名称按 encoding/json 规则（jsonFields）生成，用于 application/json 请求体、
// 响应与嵌套结构体；form=true 时按 meta 的 form 优先绑定名生成，仅用于 multipart/form-data 顶层请求体
// （form 与 roleResponse 不会同时出现）。
// meta 仅在请求角色下被读取（用于推断 required）：响应角色的调用方传空 structMeta。
// requireNonzero=false 表示该 struct 仅经多层容器到达，运行时不会校验其 nonzero 字段；
// 此时不输出 required，并使用 Unvalidated schema 名，避免文档严于运行时。
func (g *openAPIGenerator) registerStructSchema(t reflect.Type, meta structMeta, form bool, role schemaRole, requireNonzero bool) map[string]any {
	t = derefType(t)
	if t.Kind() != reflect.Struct {
		return map[string]any{"type": "object"}
	}
	// 没有任何运行时可达 nonzero 时，两份上下文生成的 schema 完全相同，可复用基础名称。
	keyRequireNonzero := requireNonzero
	if role == roleRequest && !requireNonzero && !hasRuntimeNonzero(t, 0, nil) {
		keyRequireNonzero = true
	}
	key := schemaKey{t: t, form: form, role: role, requireNonzero: keyRequireNonzero}
	if name, ok := g.typeNames[key]; ok {
		return refSchema(name)
	}
	name := g.uniqueName(key, schemaBaseName(t, role, keyRequireNonzero))
	g.typeNames[key] = name

	obj := map[string]any{"type": "object"}
	g.schemas[name] = obj // 先占位，防止循环递归

	// 设置当前类型上下文，decorate 据此判断值类型 default 是否应展示
	prevType := g.currentType
	g.currentType = t
	defer func() { g.currentType = prevType }()

	// required 仅请求角色、且该 struct 确实会被运行时 nonzero 校验到达时输出。
	// 仅经多层容器到达的类型使用 Unvalidated 变体，不输出 required。
	//
	// requiredEmbedPrefixes 记录“扁平化路径上存在无法由默认值满足的 nonzero 字段”的匿名嵌入
	// 索引前缀。带 json 名的匿名嵌入在 JSON schema 中是嵌套对象：客户端省略整个对象时，
	// 运行时的扁平校验仍会检查其子字段（匿名嵌入没有父字段判零环节），因此父级必须把
	// 该嵌入属性声明为 required，否则生成的文档允许省略、运行期却返回 400。
	requiredAt := map[string]bool{}
	requiredEmbedPrefixes := map[string]bool{}
	if role == roleRequest && requireNonzero {
		for _, fm := range meta.fields {
			if !fm.requiredByNonzero() {
				continue
			}
			requiredAt[fmt.Sprint(fm.indices)] = true
			for n := 1; n < len(fm.indices); n++ {
				requiredEmbedPrefixes[fmt.Sprint(fm.indices[:n])] = true
			}
		}
	}

	var props map[string]any
	var required []any
	if form {
		props, required = g.buildFormProperties(meta, role, requireNonzero, requiredAt)
	} else {
		props, required = g.buildJSONProperties(t, role, requireNonzero, requiredAt, requiredEmbedPrefixes)
	}
	obj["properties"] = props
	if len(required) > 0 {
		obj["required"] = required
	}
	return refSchema(name)
}

func (g *openAPIGenerator) buildFormProperties(meta structMeta, role schemaRole, requireNonzero bool, requiredAt map[string]bool) (map[string]any, []any) {
	props := map[string]any{}
	var required []any
	for _, fm := range meta.fields {
		if fm.name == "" || fm.name == "-" {
			continue
		}
		f := fm.field
		if isIgnored(f) {
			continue
		}
		// multipart 顶层只绑定扁平字段：命名 struct、map、数组、多层容器与
		// 指针包裹的容器都不能被 bindValues 写入，展示它们会误导调用方。
		if !isQueryBindableType(f.Type) && !fm.isFile && !fm.isFileSlice {
			continue
		}
		props[fm.name] = g.typeToSchema(f.Type, f, 0, role, requireNonzero, 0)
		if requiredAt[fmt.Sprint(fm.indices)] {
			required = append(required, fm.name)
		}
	}
	return props, required
}

func (g *openAPIGenerator) buildJSONProperties(t reflect.Type, role schemaRole, requireNonzero bool, requiredAt, requiredEmbedPrefixes map[string]bool) (map[string]any, []any) {
	props := map[string]any{}
	var required []any
	for _, jf := range jsonFields(t) {
		if isIgnored(jf.field) {
			continue
		}
		// 请求侧文件字段只能来自 multipart，JSON 解码后会被清零，
		// 展示它们会让调用方以为能用 JSON 传文件（响应侧照实描述序列化产物，不跳过）。
		if role == roleRequest && isFileType(jf.field.Type) {
			continue
		}
		props[jf.name] = g.typeToSchema(jf.field.Type, jf.field, 0, role, requireNonzero, 0)
		if requiredAt[fmt.Sprint(jf.index)] {
			required = append(required, jf.name)
		} else if jf.field.Anonymous && isStructLike(jf.field.Type) && requiredEmbedPrefixes[fmt.Sprint(jf.index)] {
			required = append(required, jf.name)
		}
	}
	return props, required
}

// jsonField 是 encoding/json 对结构体可见的一个字段
type jsonField struct {
	name   string
	tagged bool
	index  []int
	field  reflect.StructField
}

// jsonFields 按 encoding/json 的字段选择规则列出 t 的 JSON 字段：json 标签名优先（非法标签名回退字段名），
// json:"-" 排除、json:"-," 名为 "-"；无 json 名的匿名 struct 嵌入展开，带 json 名的嵌入作为普通字段；
// 同名字段取嵌入深度最浅者，同深度时带标签者胜出，仍并列则全部丢弃。
// 与 encoding/json 的差异：未导出的匿名指针嵌入不展开（其 nil 指针在解码时报错，框架元数据同样跳过），
// 框架的 OpenAPIMeta 嵌入不输出。
func jsonFields(t reflect.Type) []jsonField {
	type pending struct {
		typ   reflect.Type
		index []int
	}
	var fields []jsonField
	next := []pending{{typ: t}}
	var count, nextCount map[reflect.Type]int
	visited := map[reflect.Type]bool{}
	for len(next) > 0 {
		current := next
		next = nil
		count, nextCount = nextCount, map[reflect.Type]int{}
		for _, p := range current {
			if visited[p.typ] {
				continue
			}
			visited[p.typ] = true
			for i := 0; i < p.typ.NumField(); i++ {
				sf := p.typ.Field(i)
				if sf.Anonymous {
					if sf.Type == metaType {
						continue
					}
					et := sf.Type
					if et.Kind() == reflect.Ptr {
						if !sf.IsExported() {
							continue
						}
						et = et.Elem()
					}
					if !sf.IsExported() && et.Kind() != reflect.Struct {
						continue
					}
				} else if !sf.IsExported() {
					continue
				}
				tag := sf.Tag.Get("json")
				if isJSONTagOmitted(tag) {
					continue
				}
				name, ok := jsonMemberName(tag)
				if !ok {
					name = ""
				}
				index := make([]int, len(p.index)+1)
				copy(index, p.index)
				index[len(p.index)] = i
				ft := sf.Type
				if ft.Name() == "" && ft.Kind() == reflect.Ptr {
					ft = ft.Elem()
				}
				if name != "" || !sf.Anonymous || ft.Kind() != reflect.Struct {
					jf := jsonField{name: name, tagged: name != "", index: index, field: sf}
					if jf.name == "" {
						jf.name = sf.Name
					}
					fields = append(fields, jf)
					if count[p.typ] > 1 {
						// 同一嵌入类型在本层出现多次：追加副本，使下方的同名消解将其判为冲突
						fields = append(fields, jf)
					}
					continue
				}
				nextCount[ft]++
				if nextCount[ft] == 1 {
					next = append(next, pending{typ: ft, index: index})
				}
			}
		}
	}

	sort.Slice(fields, func(i, j int) bool {
		x := fields
		if x[i].name != x[j].name {
			return x[i].name < x[j].name
		}
		if len(x[i].index) != len(x[j].index) {
			return len(x[i].index) < len(x[j].index)
		}
		if x[i].tagged != x[j].tagged {
			return x[i].tagged
		}
		return indexLess(x[i].index, x[j].index)
	})
	out := fields[:0]
	for advance, i := 0, 0; i < len(fields); i += advance {
		for advance = 1; i+advance < len(fields); advance++ {
			if fields[i+advance].name != fields[i].name {
				break
			}
		}
		group := fields[i : i+advance]
		if len(group) > 1 && len(group[0].index) == len(group[1].index) && group[0].tagged == group[1].tagged {
			continue
		}
		out = append(out, group[0])
	}
	sort.Slice(out, func(i, j int) bool { return indexLess(out[i].index, out[j].index) })
	return out
}

// taggedEmbeddedStructs 返回 t 中带合法 json 名的匿名 struct 嵌入类型。encoding/json 把它们作为具名嵌套对象
// （schema 中为独立 $ref），框架元数据却把其字段扁平展开到父级并随父级填充默认值，故可达性与父级一致。
func taggedEmbeddedStructs(t reflect.Type) []reflect.Type {
	var out []reflect.Type
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.Anonymous || sf.Type == metaType || (!sf.IsExported() && sf.Type.Kind() == reflect.Ptr) {
			continue
		}
		tag := sf.Tag.Get("json")
		if isJSONTagOmitted(tag) {
			continue
		}
		if _, ok := jsonMemberName(tag); !ok {
			continue
		}
		if et := derefType(sf.Type); et.Kind() == reflect.Struct {
			out = append(out, et)
		}
	}
	return out
}

// indexLess 按字段索引路径的字典序比较，得到与结构体声明一致的顺序
func indexLess(a, b []int) bool {
	for k := 0; k < len(a) && k < len(b); k++ {
		if a[k] != b[k] {
			return a[k] < b[k]
		}
	}
	return len(a) < len(b)
}

// jsonMemberName 解析 json 标签里的成员名，规则对齐 Go 1.27 encoding/json（默认 jsonv2 实现）：
//   - 标签为空或以 "," 开头：没有显式名，回退字段名；
//   - 其余取第一个保留字符（逗号、反斜杠、单引号、双引号、反引号）之前的前缀作为候选名；
//   - 前缀之后是结尾或逗号时，前缀就是成员名（空格、制表符、非 ASCII 等几乎任意未转义字符都允许）；
//   - 前缀之后是其它保留字符时按 Go 标识符重新解析：以字母或下划线开头取连续字母/数字/下划线，
//     否则标签非法（如单引号串、以引号开头），回退字段名。
//
// 返回 ok=false 表示应回退字段名，与 encoding/json 保持一致。
func jsonMemberName(tag string) (string, bool) {
	if tag == "" || strings.HasPrefix(tag, ",") {
		return "", false
	}
	n := len(tag) - len(strings.TrimLeftFunc(tag, func(r rune) bool {
		return !strings.ContainsRune(",\\'\"`", r)
	}))
	name := tag[:n]
	if n == len(tag) || tag[n] == ',' {
		return normalizeJSONName(name), true
	}
	r, _ := utf8.DecodeRuneInString(tag)
	if r == '_' || unicode.IsLetter(r) {
		m := len(tag) - len(strings.TrimLeftFunc(tag, isJSONIdentRune))
		return normalizeJSONName(tag[:m]), true
	}
	return "", false
}

// normalizeJSONName 与 encoding/json 一致：把成员名中的非法 UTF-8 字节替换为 utf8.RuneError。
func normalizeJSONName(name string) string {
	if utf8.ValidString(name) {
		return name
	}
	return string([]rune(name))
}

// isJSONIdentRune 与 encoding/json 的标识符字符集一致：字母、数字（Unicode Number）与下划线。
func isJSONIdentRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// typeToSchema 将 Go 类型映射为 JSON Schema；field 提供 default/example/description/deprecated/time_format 等信息。
// role 决定标签生效范围：响应角色只读纯文档标签；请求角色在表单绑定形态读取约束标签，
// JSON 请求体（jsonWire=true）不读 time_format；[]byte 请求恒为字节数组、默认 JSON 响应为 base64。
// depth 为 Ptr/Slice/Map 链的累计嵌套深度：防自引用命名类型（type S []S / type P *P /
// type A *B 与 type B *A 等）在容器/指针分支无限递归，超限退化为空 schema（与
// default 分支一致）；上限复用 maxPtrDerefDepth，与 derefType/isDefaultSupportedDepth/
// setScalar 的防环哲学一致（修复 REC-04）。Struct 分支经 registerStructSchema
// 占位机制防环，不消耗 depth。
// parentValidated 表示当前路径上游 struct 是否会被运行时 nonzero 校验到达；
// containerDepth 表示当前类型之前连续经过的容器层数。运行时只校验 struct 字段直连的
// 单层容器元素；containerDepth>1 的 struct 使用不输出 required 的 Unvalidated schema。
func (g *openAPIGenerator) typeToSchema(t reflect.Type, field reflect.StructField, depth int, role schemaRole, parentValidated bool, containerDepth int) map[string]any {
	if depth > maxPtrDerefDepth {
		return map[string]any{}
	}
	if t.Kind() == reflect.Ptr {
		if t == fileHeaderPtrType {
			// 文件上传字段只用于 multipart 请求体，按 binary 描述；
			// 与普通指针不同，不附加 nullable（见 openapi.md 类型映射表）。
			return g.decorate(map[string]any{"type": "string", "format": "binary"}, field, role)
		}
		inner := stripFieldDecorations(g.typeToSchema(t.Elem(), field, depth+1, role, parentValidated, containerDepth))
		if _, isRef := inner["$ref"]; isRef {
			return g.decorate(map[string]any{"nullable": true, "allOf": []any{inner}}, field, role)
		}
		// 内层已是 allOf 包装（值嵌套 struct 带装饰）：合并而不是再套一层
		if allOf, ok := inner["allOf"].([]any); ok && len(inner) == 1 {
			return g.decorate(map[string]any{"nullable": true, "allOf": allOf}, field, role)
		}
		inner["nullable"] = true
		return g.decorate(inner, field, role)
	}

	if t == timeType {
		return g.timeSchema(field, role)
	}

	switch t.Kind() {
	case reflect.String:
		return g.decorate(map[string]any{"type": "string"}, field, role)
	case reflect.Bool:
		return g.decorate(map[string]any{"type": "boolean"}, field, role)
	case reflect.Int, reflect.Int64:
		return g.decorate(map[string]any{"type": "integer", "format": "int64"}, field, role)
	case reflect.Int8, reflect.Int16, reflect.Int32:
		return g.decorate(map[string]any{"type": "integer", "format": "int32"}, field, role)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return g.decorate(map[string]any{"type": "integer", "format": "int64", "minimum": 0}, field, role)
	case reflect.Float32:
		return g.decorate(map[string]any{"type": "number", "format": "float"}, field, role)
	case reflect.Float64:
		return g.decorate(map[string]any{"type": "number", "format": "double"}, field, role)
	case reflect.Slice, reflect.Array:
		if isJSONByteSlice(t) {
			// 请求侧（JSON 或表单）按字节数组描述：JSON 请求体传数字数组，
			// 表单/query/multipart 通过重复的十进制字节参数传递。
			// 响应侧由默认 encoding/json 序列化为 base64 字符串。
			if role == roleResponse {
				// nil []byte 经 encoding/json 序列化为 null（不是 ""），故可空
				return g.decorate(map[string]any{"type": "string", "format": "byte", "nullable": true}, field, role)
			}
			schema := map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "integer", "format": "int64", "minimum": 0, "maximum": 255,
				},
				"nullable": true,
			}
			return g.decorate(schema, field, role)
		}
		if t.Elem() == fileHeaderPtrType {
			// 文件切片同样只用于 multipart 请求体；不附加 nullable（见 openapi.md 类型映射表）。
			return g.decorate(map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string", "format": "binary"},
			}, field, role)
		}
		schema := map[string]any{
			"type":  "array",
			"items": g.containerElementSchema(t.Elem(), field, depth, role, parentValidated, containerDepth),
		}
		// nil slice 经 encoding/json 序列化为 null；固定数组没有 nil 形态，不加 nullable
		if t.Kind() == reflect.Slice {
			schema["nullable"] = true
		}
		return g.decorate(schema, field, role)
	case reflect.Struct:
		if role == roleResponse {
			return g.decorateRef(g.registerResponseSchema(t), field, role)
		}
		// 运行时 nonzero 仅穿透 struct 字段直连的单层容器；进入新 struct 后容器层数清零。
		requireNonzero := parentValidated && containerDepth <= 1
		return g.decorateRef(g.registerRequestSchema(t, buildStructMeta(t), false, requireNonzero), field, role)
	case reflect.Map:
		valueSchema := g.containerElementSchema(t.Elem(), field, depth, role, parentValidated, containerDepth)
		schema := map[string]any{
			"type":                 "object",
			"additionalProperties": valueSchema,
			// nil map 经 encoding/json 序列化为 null
			"nullable": true,
		}
		result := g.decorate(schema, field, role)
		// 非 string key 无法在标准 OpenAPI 3.0 中表达，追加到 description 中
		if t.Key().Kind() != reflect.String {
			keyNote := " (key type: " + t.Key().Kind().String() + ")"
			if d, ok := result["description"]; ok {
				result["description"] = d.(string) + keyNote
			} else {
				result["description"] = "key type: " + t.Key().Kind().String()
			}
		}
		return result
	default:
		return map[string]any{}
	}
}

// containerElementSchema 生成容器（切片/数组/map）元素的 schema。
// 表单绑定形态中的 time.Time 元素复用容器字段自身的 time_format 标签：绑定与默认值填充都按元素逐个解析，
// schema 必须与运行时一致；JSON 请求体/响应则恒为 date-time。
// 元素不带字段级装饰（description/example/default 等只作用于容器字段自身），
// 其余元素类型走常规递归。
func (g *openAPIGenerator) containerElementSchema(elem reflect.Type, field reflect.StructField, depth int, role schemaRole, parentValidated bool, containerDepth int) map[string]any {
	base := derefType(elem)
	if base == timeType {
		items := g.timeSchemaForTag(field.Tag.Get("time_format"), role)
		if elem.Kind() == reflect.Ptr {
			items["nullable"] = true
		}
		return items
	}
	return g.typeToSchema(elem, emptyField, depth+1, role, parentValidated, containerDepth+1)
}

// timeSchema 依据 time_format 标签决定 time.Time 在表单绑定形态中的 schema 表现
// （时间戳→integer，其余→date-time），并附加字段级装饰。
// JSON 请求体与响应恒为 date-time：两者都由 encoding/json 序列化，time_format 不参与。
func (g *openAPIGenerator) timeSchema(field reflect.StructField, role schemaRole) map[string]any {
	return g.decorate(g.timeSchemaForTag(field.Tag.Get("time_format"), role), field, role)
}

// timeSchemaForTag 按 time_format 标签值生成 time.Time 的 schema（不含字段级装饰）。
// 只有“表单绑定形态”（query/form/multipart/path，jsonWire=false）读取 time_format；
// JSON 请求体与响应由 encoding/json 处理，time_format 不参与，恒为 date-time。
func (g *openAPIGenerator) timeSchemaForTag(format string, role schemaRole) map[string]any {
	if role == roleRequest && !g.jsonWire {
		switch format {
		case "unix", "unixmilli", "unixmicro", "unixnano":
			return map[string]any{"type": "integer", "format": "int64"}
		}
	}
	return map[string]any{"type": "string", "format": "date-time"}
}

// fieldDecorationKeys 是 decorate 写入的字段级装饰键。
// $ref 不允许兄弟键（OpenAPI 3.0），因此这些键只能挂在 allOf 包装的外层。
var fieldDecorationKeys = []string{"default", "example", "description", "deprecated"}

// decorateRef 为 $ref schema 施加字段级装饰：有装饰时用 allOf 承载，
// 无装饰时保持裸 $ref。直接把 description/example/deprecated 写成 $ref 兄弟键
// 会让整份文档通不过 OpenAPI 3.0 校验（不是"工具忽略"那么轻）。
func (g *openAPIGenerator) decorateRef(ref map[string]any, field reflect.StructField, role schemaRole) map[string]any {
	decorated := g.decorate(map[string]any{"allOf": []any{ref}}, field, role)
	if len(decorated) == 1 {
		return ref
	}
	return decorated
}

// stripFieldDecorations 摘掉 schema 最外层的字段级装饰，使同一批标签只保留在
// 指针链的最外层一处（内层副本既冗余又容易与外层不一致）。返回同一个 map。
func stripFieldDecorations(schema map[string]any) map[string]any {
	for _, k := range fieldDecorationKeys {
		delete(schema, k)
	}
	return schema
}

// decorate 依据字段标签补充 default / example / description / deprecated（后三者为纯文档标签，两个角色都读）。
// default 只在请求角色展示（响应由服务端产出，不存在"缺省值"语义；applyDefaults 也仅作用于 Req），
// 且只有 parseDefaultValue 能解析的值才展示；suppressDefault 为 true（必选 path 参数）时跳过。
// 展示规则遵循两阶段填充语义：
//   - 注册阶段：模板预填所有零值字段，但仅限"值嵌套"路径（顶层 + 值类型 struct 字段）能到达的 struct
//   - 请求阶段（post-bind）：仅 nil 指针字段被填充，值类型跳过
//
// 因此：
//   - 指针类型（*int/*string 等）：仅当所属 struct 可被 applyDefaults 到达时展示 default
//     （reachedByDefaults 追踪，与 applyDefaultsWithVisiting 可达性一致）
//   - 值类型（int/string 等）：仅当所属 struct 被"值嵌套"到达时才展示 default（注册阶段可靠）
//
// deprecated 为纯文档标签，不查可达性，无条件写入字段自身生成的 schema 节点。
// 嵌套 struct 的 $ref 不能带兄弟键，装饰由 decorateRef 挂到 allOf 外层；
// 指针链上的内层副本由 stripFieldDecorations 摘除，同一批标签只出现在最外层一处。
func (g *openAPIGenerator) decorate(schema map[string]any, field reflect.StructField, role schemaRole) map[string]any {
	if field.Tag == "" {
		return schema
	}
	if role == roleRequest && !g.suppressDefault {
		if def, ok := field.Tag.Lookup("default"); ok && isDefaultSupported(field.Type) {
			// 值必须能被运行时解析才展示；非法值（如 int 的 "abc"、float 的 "NaN"）
			// 在注册期已告警并按未设置处理，schema 不能宣称一个永远不会填充的 default。
			if _, ok := parseDefaultValue(field.Type, def); ok {
				// 指针类型：请求阶段 fill nil 指针 → 仅当所属 struct 可被 defaults 到达时展示
				// 值类型：仅当所属 struct 被值嵌套到达（注册阶段 fill）才展示
				showDefault := false
				if field.Type.Kind() == reflect.Ptr {
					showDefault = g.reachedByDefaults[g.currentType]
				} else {
					showDefault = g.reachedViaValue[g.currentType]
				}
				if showDefault {
					schema["default"] = coerceExample(schema, strings.TrimSpace(def))
				}
			}
		}
	}
	if ex := field.Tag.Get("example"); ex != "" {
		if v, ok := exampleForSchema(schema, ex); ok {
			schema["example"] = v
		} else {
			slog.Default().Warn("example tag is not a JSON object for an object schema, skipped",
				"zckg", "zchttp",
				"field", field.Name,
				"example", ex,
			)
		}
	}
	if d := field.Tag.Get("description"); d != "" {
		schema["description"] = d
	}
	if isDeprecated(field) {
		schema["deprecated"] = true
	}
	return schema
}

// exampleForSchema 把 example 标签值转换为 schema 允许的 JSON 形态。
// 对象形态（struct 的 allOf 包装、map）的 example 必须是 JSON 对象：
// 字符串示例会让 OpenAPI 校验以 "value must be an object" 拒绝整份文档，
// 因此解析不出对象时返回 false，由调用方跳过并告警，而不是产出非法文档。
func exampleForSchema(schema map[string]any, raw string) (any, bool) {
	if isObjectSchema(schema) {
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
			return nil, false
		}
		return obj, true
	}
	return coerceExample(schema, raw), true
}

// isObjectSchema 判定 schema 是否描述 JSON 对象：map 的显式 object，或 struct 的 allOf 包装
// （裸 $ref 不会进入 decorate，decorateRef 已把装饰挂到 allOf 外层）。
func isObjectSchema(schema map[string]any) bool {
	if schema["type"] == "object" {
		return true
	}
	_, ok := schema["allOf"]
	return ok
}

// coerceExample 依据 schema 类型把字符串标签值转换为对应的 JSON 类型，使输出更规范
func coerceExample(schema map[string]any, raw string) any {
	switch schema["type"] {
	case "integer":
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return n
		}
	case "number":
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			return f
		}
	case "boolean":
		if b, err := strconv.ParseBool(raw); err == nil {
			return b
		}
	case "array":
		// 切片默认值以逗号分隔（如 default:"a,b"），逐元素按 items 类型递归转换；
		// Trim 后为空（default:""、default:",,,"）视为空切片，与运行时填充语义一致
		trimmed := strings.Trim(strings.TrimSpace(raw), ",")
		if trimmed == "" {
			return []any{}
		}
		items, _ := schema["items"].(map[string]any)
		parts := strings.Split(trimmed, ",")
		arr := make([]any, 0, len(parts))
		for _, p := range parts {
			arr = append(arr, coerceExample(items, strings.TrimSpace(p)))
		}
		return arr
	}
	return raw
}

// isIgnored 判定字段是否通过 ignore 标签从文档中排除（body schema 与 query）。
// path 参数声明不受其影响：规范要求每个路径模板表达式都有对应参数，见 buildPathParams。
func isIgnored(field reflect.StructField) bool {
	if v := field.Tag.Get("ignore"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return false
}

// isDeprecated 判定字段是否通过 deprecated 标签标记为已废弃
func isDeprecated(field reflect.StructField) bool {
	if v := field.Tag.Get("deprecated"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return false
}

// hasFileField 判断结构体元信息中是否含上传文件字段（决定请求体是否使用 multipart/form-data）。
// 复用注册阶段预计算的 meta.fields（已展开嵌入字段），与绑定端判定逻辑保持单一来源
func hasFileField(meta structMeta) bool {
	for i := range meta.fields {
		if meta.fields[i].isFile || meta.fields[i].isFileSlice {
			return true
		}
	}
	return false
}

// uniqueName 为注册键分配唯一的 schema 名：优先使用 base，重名时追加序号。
// base 由 schemaBaseName 按角色产生（响应角色带 "Response" 后缀），相同类型的不同角色
// 因此得到不同名字，可直接从 schema 名分辨其用途。
func (g *openAPIGenerator) uniqueName(key schemaKey, base string) string {
	name := base
	for i := 2; ; i++ {
		owner, used := g.nameToType[name]
		if !used {
			g.nameToType[name] = key
			return name
		}
		if owner == key {
			return name
		}
		name = base + strconv.Itoa(i)
	}
}

// refSchema 生成对 components/schemas 的引用对象
func refSchema(name string) map[string]any {
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

// shortFuncName 从全限定函数名中取出简短名（去除包路径前缀与方法值 "-fm" 后缀）
func shortFuncName(full string) string {
	if i := strings.LastIndex(full, "."); i != -1 {
		full = full[i+1:]
	}
	return strings.TrimSuffix(full, "-fm")
}
