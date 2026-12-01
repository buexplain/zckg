package zchttp

import (
	"encoding"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"sync"
	"time"
)

// OpenAPIMeta 可嵌入到 handler 的 Req 结构体中，用于声明 OpenAPI 操作级元信息。
// 通过结构体标签设置（各自独立的 tag）：
//   - tags:        以 "/" 分隔的标签，如 "User Management/Account"
//   - summary:     操作摘要
//   - description: 操作详细描述
//   - deprecated:  标记操作为已废弃（"true" 启用），废弃原因写在 description 中
//
// 示例：
//
//	type CreateUserReq struct {
//	    zchttp.OpenAPIMeta `tags:"User Management/Account" summary:"创建用户"`
//	    Name string `json:"name" nonzero:"true"`
//	}
type OpenAPIMeta struct{}

// metaType 用于识别嵌入的 OpenAPIMeta 字段
var metaType = reflect.TypeOf(OpenAPIMeta{})

// KeepRawBody 嵌入到 handler 的 Req 结构体顶层（值嵌入），声明本 Req 不绑定请求体：
// 无论 HTTP 方法，均按 GET/DELETE/HEAD 规则只绑定 query 与路径参数，r.Body 不被读取，
// 原样留给中间件与 handler（经 RequestFromContext 获取），适用于反向代理、webhook 验签等场景。
// 默认值、nonzero 校验、Validator 与"路径参数 > query"覆盖顺序不变。
// *KeepRawBody 或嵌套在更深层结构体中的嵌入不识别；与上传文件字段同时出现时注册 panic。
//
// 示例：
//
//	type ProxyReq struct {
//	    zchttp.KeepRawBody
//	    Rest string `json:"rest"`
//	}
type KeepRawBody struct{}

// keepRawBodyType 用于识别 Req 顶层嵌入的 KeepRawBody 字段
var keepRawBodyType = reflect.TypeOf(KeepRawBody{})

// validatorType 是 Validator 接口的 reflect.Type，用于快速判断结构体是否实现了校验接口
var validatorType = reflect.TypeOf((*Validator)(nil)).Elem()

// fieldMeta 缓存单个结构体字段的绑定元信息，包括 Form/JSON 两套来源信息、类型特征、标签值等
type fieldMeta struct {
	name         string              // Form 链绑定名（query/form/multipart/path）；空表示不参与
	indices      []int               // 从根结构体出发的字段索引路径，如 []int{0}；嵌入字段展开后可能为多级如 []int{0,1}
	field        reflect.StructField // 实际字段的反射信息（类型、标签等），供 OpenAPI 生成使用
	jsonIncluded bool                // 是否参与 JSON body（精确 json:"-" 为 false；json:"-," 为 true，键名 "-"）
	excluded     bool                // Form 与 JSON 都不参与（form:"-" 且 json:"-"），整体跳过
	nonzero      bool                // 是否不允许零值（nonzero:"true"）
	hasDefault   bool                // 是否声明了可解析的 default 标签（值非法时为 false）
	defaultVal   string              // default 标签的原始值
	// defaultSatisfiesNonzero 表示已解析的 default 值本身不是零值：
	// 只有它为 true 时，default 才能取消 OpenAPI 的 required 推断（与运行时 validateNonzero 一致）。
	defaultSatisfiesNonzero bool
	isSlice                 bool           // 是否为非文件切片（用于默认值逗号分隔展开）
	isFile                  bool           // 是否为 *multipart.FileHeader
	isFileSlice             bool           // 是否为 []*multipart.FileHeader
	timeFormat              string         // time_format 标签值
	timeLocation            *time.Location // time_location 标签解析后的时区
}

// requiredByNonzero 判定字段是否必须在 OpenAPI 中标记为 required：
// 声明 nonzero:"true"，且不存在能通过运行时非零校验的 default。
// 注意 default 为 0/空串等零值时不能满足 nonzero，此时仍需 required。
func (fm fieldMeta) requiredByNonzero() bool {
	return fm.nonzero && (!fm.hasDefault || !fm.defaultSatisfiesNonzero)
}

// structMeta 缓存单个结构体类型的聚合元信息
type structMeta struct {
	fields              []fieldMeta // 所有可绑定字段的元信息列表
	implementsValidator bool        // 结构体是否实现 Validator 接口
	// 注册期预计算的来源能力：避免请求期反复扫描 fields。
	hasFormText bool // 至少一个 Form 链可绑定的标量/标量切片字段
	hasFormFile bool // 至少一个 multipart 文件字段
	hasJSON     bool // 至少一个 JSON body 可绑定字段
	hasAnyBody  bool // hasFormText || hasFormFile || hasJSON
	// jsonHasFileField 表示 JSON 解码产物中可能出现文件字段（含嵌套结构、容器与 map）。
	// 文件只能来自 multipart，故这类类型解码后需要递归清零文件字段；
	// 绝大多数 Req 不含文件字段，用该标记把递归开销挡在请求期之外。
	jsonHasFileField bool
}

// operationMeta 从 Req 结构体的 OpenAPIMeta 嵌入字段解析出的操作级元信息
type operationMeta struct {
	tags        []string
	summary     string
	description string
	deprecated  bool // 操作是否已废弃
}

// maxPtrDerefDepth 指针/元素解引用的最大层数，
// 防止自引用命名类型（如 type P *P、type S []S）导致死循环或无限递归
const maxPtrDerefDepth = 32

// derefType 解引用指针类型直到得到非指针类型；
// 带深度上限，防自引用指针类型（如 type P *P）死循环，超限时原样返回
func derefType(t reflect.Type) reflect.Type {
	for i := 0; t.Kind() == reflect.Ptr && i < maxPtrDerefDepth; i++ {
		t = t.Elem()
	}
	return t
}

// derefValue 沿非 nil 指针链解引用，直到得到非指针值、遇到 nil 或达到深度上限。
// deref 表示至少解引用过一层；nil 指针与超限的循环指针原样返回。
func derefValue(v reflect.Value) (reflect.Value, bool) {
	deref := false
	for i := 0; i < maxPtrDerefDepth && v.Kind() == reflect.Ptr; i++ {
		if v.IsNil() {
			break
		}
		v = v.Elem()
		deref = true
	}
	return v, deref
}

// structMetaCache 全局缓存已构建的 structMeta（reflect.Type -> structMeta）。
// 请求阶段的嵌套遍历（nonzero 校验 / 请求阶段默认值填充）会遇到注册期未预计算的
// 嵌套类型，若每次请求都重新执行 buildStructMeta 会产生大量重复反射与标签解析；
// structMeta 构建后只读、不可变，可安全跨 goroutine 共享。
var structMetaCache sync.Map

// cachedStructMeta 返回类型 t 的 structMeta，优先命中缓存，未命中时构建并写入缓存。
// 请求阶段的嵌套类型元信息获取必须走本函数，避免每请求重复构建。
// 写入用 LoadOrStore：并发首次构建同一类型时所有 goroutine 返回同一份缓存实例
// （structMeta 为值类型、构建后只读，可安全共享；构建结果确定性相同，
// 竞态窗口内的重复构建仅浪费少量反射开销，无正确性问题）。
func cachedStructMeta(t reflect.Type) structMeta {
	if v, ok := structMetaCache.Load(t); ok {
		return v.(structMeta)
	}
	m := buildStructMeta(t)
	if actual, loaded := structMetaCache.LoadOrStore(t, m); loaded {
		// 并发 goroutine 已抢先写入，统一返回缓存中的实例
		m = actual.(structMeta)
	}
	return m
}

// isJSONExcluded 判断字段是否被精确的 json:"-" 排除（json:"-," 是合法键名，不排除）。
var (
	jsonUnmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()
	textUnmarshalerType = reflect.TypeOf((*encoding.TextUnmarshaler)(nil)).Elem()
)

func isJSONExcluded(f reflect.StructField) bool {
	return f.Tag.Get("json") == "-"
}

// isJSONBindableType 判定 encoding/json 能否把 JSON 值写入该类型。
// hasJSON 表达的是「实际可绑定」而不是「字段可见」：chan/func/complex 等承载不了 JSON 值，
// 文件字段只能来自 multipart，它们都不让 Req 具备 JSON 来源能力，
// 从而「没有可绑定字段就完全不读取 body」的承诺对这些类型同样成立。
// 自定义 UnmarshalJSON/UnmarshalText 的类型由自定义方法决定，一律视为可绑定。
// struct 不递归判定：其内部字段能否承载 JSON 由 encoding/json 在解码时逐字段决定。
func isJSONBindableType(t reflect.Type) bool {
	return isJSONBindableTypeDepth(t, 0)
}

func isJSONBindableTypeDepth(t reflect.Type, depth int) bool {
	// 自引用命名类型（type P *P / type S []S）防环，上限与 derefType 一致
	if depth > maxPtrDerefDepth {
		return false
	}
	if t == fileHeaderPtrType {
		return false
	}
	if t.Implements(jsonUnmarshalerType) || reflect.PointerTo(t).Implements(jsonUnmarshalerType) ||
		t.Implements(textUnmarshalerType) || reflect.PointerTo(t).Implements(textUnmarshalerType) {
		return true
	}
	switch t.Kind() {
	case reflect.Chan, reflect.Func, reflect.Complex64, reflect.Complex128, reflect.UnsafePointer:
		return false
	case reflect.Ptr, reflect.Slice, reflect.Array:
		return isJSONBindableTypeDepth(t.Elem(), depth+1)
	case reflect.Map:
		return isJSONBindableTypeDepth(t.Elem(), depth+1)
	default:
		return true
	}
}

// isFileType 报告 t 是否为 multipart 文件字段类型：*multipart.FileHeader 或其切片。
// 文件只能来自 multipart，JSON 请求体与 query/form 文本都不参与这类字段。
func isFileType(t reflect.Type) bool {
	return t == fileHeaderPtrType || (t.Kind() == reflect.Slice && t.Elem() == fileHeaderPtrType)
}

// typeHasFileField 判定 t 的 JSON 解码产物中是否可能出现文件字段，
// 沿指针/切片/数组/map 元素与结构体导出字段递归。visiting 防结构体自引用环，
// depth 防自引用命名类型（type P *P / type S []S）无限解引用，上限与 derefType 一致。
// 只作为「是否需要清零」的保守闸门：不解析 json 标签，误判为 true 只多一次遍历，不影响正确性。
func typeHasFileField(t reflect.Type, depth int, visiting map[reflect.Type]bool) bool {
	if depth > maxPtrDerefDepth {
		return false
	}
	if isFileType(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Ptr, reflect.Slice, reflect.Array, reflect.Map:
		return typeHasFileField(t.Elem(), depth+1, visiting)
	case reflect.Struct:
		if visiting[t] {
			return false
		}
		visiting[t] = true
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			if typeHasFileField(f.Type, depth+1, visiting) {
				return true
			}
		}
	}
	return false
}

// buildStructMeta 通过反射遍历结构体字段，预计算 structMeta 与 fieldMeta 列表。
// 注册阶段一次性完成，请求阶段直接复用 meta 避免重复反射。
// 预计算内容包括：字段名解析、整体排除标记、文件字段判定、nonzero/hasDefault（含 default 值解析）
// 判定、时间格式预解析。
// 自引用嵌入（如 type E1 struct{ *E1 }）经 visiting 防环：首次命中环时展开为空 meta，
// 结果与入口路径无关（确定性），可安全缓存（修复 REC-01）。
func buildStructMeta(t reflect.Type) structMeta {
	return buildStructMetaWithVisiting(t, map[reflect.Type]bool{})
}

// buildStructMetaWithVisiting 是 buildStructMeta 的内部实现，携带 visiting（嵌入展开路径上的类型集）
// 检测自引用嵌入环。环上的嵌入字段被跳过并告警（不阻断注册），
// 确保合法但病态的自引用嵌入类型不会导致栈溢出。
func buildStructMetaWithVisiting(t reflect.Type, visiting map[reflect.Type]bool) structMeta {
	meta := structMeta{}
	if t.Kind() != reflect.Struct {
		return meta
	}
	if visiting[t] {
		// 自引用嵌入环：该类型的展开已由路径上更早的帧负责，此处返回空 meta 断开环
		return meta
	}
	visiting[t] = true
	defer delete(visiting, t)

	// 判断 *T 是否实现 Validator（值接收者和指针接收者均可）
	meta.implementsValidator = reflect.PointerTo(t).Implements(validatorType)

	// 预分配切片容量，避免大结构体反复扩容
	meta.fields = make([]fieldMeta, 0, t.NumField())

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		// 跳过未导出字段（但匿名嵌入的 struct 类型除外，因为 encoding/json 会展开其导出字段）。
		// 例外中的例外：未导出 + 匿名 + 指向 struct 的指针（如 type Req struct{ *base }）——
		// 展开后 fieldByIndex 对 nil 嵌入指针执行 v.Set(reflect.New(...)) 时，该字段由未导出字段
		// 获得，reflect 拒绝写入（encoding/json 对 nil 未导出嵌入指针同样报错而非展开），会 panic。
		// 故跳过展开并告警，其内部字段不进入可绑定集合。未导出「值」嵌入（type Req struct{ base }）
		// 不受影响：值字段已在内存中、fieldByIndex 不触发 Set，内部导出字段可正常绑定/填默认值/校验。
		if f.PkgPath != "" {
			if !(f.Anonymous && isStructLike(f.Type)) {
				continue
			}
			if f.Type.Kind() == reflect.Ptr {
				slog.Warn("unexported embedded pointer struct is not supported for binding, its fields are skipped; use an exported type name or value embedding",
					"zckg", "zchttp",
					"struct", t.Name(),
					"field", f.Name,
					"embedded", f.Type.String(),
				)
				continue
			}
		}
		// 跳过内嵌的 OpenAPIMeta
		if f.Anonymous && f.Type == metaType {
			continue
		}

		// 匿名嵌入的 struct/指针指向 struct：对齐 encoding/json 扁平语义，递归展开其导出字段
		if f.Anonymous && isStructLike(f.Type) {
			// 复用带上限的 derefType，防自引用指针类型（修复 REC-07）
			embeddedType := derefType(f.Type)
			if embeddedType.Kind() == reflect.Struct {
				if visiting[embeddedType] {
					slog.Warn("recursive embedded struct detected, embedding skipped",
						"zckg", "zchttp",
						"struct", t.Name(),
						"field", f.Name,
						"embedded", embeddedType.String(),
					)
					continue
				}
				subMeta := buildStructMetaWithVisiting(embeddedType, visiting)
				// 父字段的 json:"-" 先于展开生效：encoding/json 整块跳过该嵌入，
				// 子字段一律不参与 JSON；Form 链不受影响，仍按各自绑定名展开。
				parentJSONExcluded := isJSONExcluded(f)
				for _, subFm := range subMeta.fields {
					if parentJSONExcluded {
						subFm.jsonIncluded = false
						subFm.excluded = subFm.name == ""
					}
					if subFm.excluded {
						continue
					}
					// 多级索引：父字段索引 + 子字段索引
					flattened := make([]int, 0, 1+len(subFm.indices))
					flattened = append(flattened, i)
					flattened = append(flattened, subFm.indices...)
					subFm.indices = flattened
					meta.fields = append(meta.fields, subFm)
				}
				continue
			}
		}

		fm := fieldMeta{indices: []int{i}, field: f}
		fm.name = resolveFormName(f)
		fm.jsonIncluded = !isJSONExcluded(f) && isJSONBindableType(f.Type)
		fm.excluded = fm.name == "" && !fm.jsonIncluded
		if fm.excluded {
			// form:"-" 且 json:"-"：两个来源都不接收，整体跳过运行时标签解析。
			meta.fields = append(meta.fields, fm)
			continue
		}

		// 文件字段判定。只有 Form 链绑定名非空时才视为文件字段；
		// form:"-" 的字段仍可走 JSON（若未被 json:"-" 排除），不参与 multipart 文件绑定。
		switch {
		case fm.name != "" && f.Type == fileHeaderPtrType:
			fm.isFile = true
		case fm.name != "" && f.Type.Kind() == reflect.Slice && f.Type.Elem() == fileHeaderPtrType:
			fm.isFileSlice = true
		case f.Type.Kind() == reflect.Slice:
			fm.isSlice = true
		}

		// nonzero 与 default 独立解析，两者不互斥。
		// hasDefault 同时驱动运行时默认值填充（applyDefaults）与 OpenAPI required 判定；
		// 只有 default 值能被运行时解析时才置 true，非法值按未设置处理（注册期由
		// checkUnsupportedDefaults 输出告警），避免文档宣称一个永远不会填充的默认值。
		if v, ok := f.Tag.Lookup("nonzero"); ok {
			if b, err := strconv.ParseBool(v); err == nil && b {
				fm.nonzero = true
			}
		}
		if _, ok := f.Tag.Lookup("default"); ok && isDefaultSupported(f.Type) {
			fm.defaultVal = f.Tag.Get("default")
			if parsed, ok := parseDefaultValue(f.Type, fm.defaultVal); ok {
				fm.hasDefault = true
				if fm.nonzero {
					fm.defaultSatisfiesNonzero = !parsed.IsZero()
				}
			}
		}

		// 时间相关标签（对绑定支持的各类字段形态解析：time.Time、其指针，以及以它们为元素的单层切片）
		if isBoundTimeType(f.Type) {
			fm.timeFormat = f.Tag.Get("time_format")
			if locTag := f.Tag.Get("time_location"); locTag != "" {
				if loc, err := time.LoadLocation(locTag); err == nil {
					fm.timeLocation = loc
				} else {
					slog.Warn("invalid time_location tag, falling back to time.Local",
						"zckg", "zchttp",
						"tag_value", locTag,
						"struct", t.Name(),
						"field", f.Name,
						"error", err,
					)
				}
			}
		}

		meta.fields = append(meta.fields, fm)
	}
	computeStructMetaFlags(&meta)
	meta.jsonHasFileField = typeHasFileField(t, 0, map[reflect.Type]bool{})
	checkDuplicateFormNames(t, meta.fields)
	checkDuplicateJSONNames(t)
	checkIgnoreNonzeroConflict(t, meta.fields)
	return meta
}

// computeStructMetaFlags 在注册期计算来源能力，请求期直接使用，避免重复扫描 fields。
func computeStructMetaFlags(meta *structMeta) {
	for i := range meta.fields {
		fm := &meta.fields[i]
		if fm.isFile || fm.isFileSlice {
			meta.hasFormFile = true
		} else if fm.name != "" && isQueryBindableType(fm.field.Type) {
			meta.hasFormText = true
		}
		if fm.jsonIncluded {
			meta.hasJSON = true
		}
	}
	meta.hasAnyBody = meta.hasFormText || meta.hasFormFile || meta.hasJSON
}

// checkDuplicateFormNames 在注册期拒绝重复 Form 链绑定名：query/form/multipart/path
// 对同名字段会产生不确定行为，Req 定义必须显式无歧义。
func checkDuplicateFormNames(t reflect.Type, fields []fieldMeta) {
	seen := make(map[string]fieldMeta, len(fields))
	for _, fm := range fields {
		if fm.name == "" {
			continue
		}
		if prev, ok := seen[fm.name]; ok {
			panic(fmt.Sprintf(
				"zchttp: duplicate form binding name %q in Req struct %s: fields %s and %s",
				fm.name, t.String(), prev.field.Name, fm.field.Name,
			))
		}
		seen[fm.name] = fm
	}
}

// checkIgnoreNonzeroConflict 在注册期拒绝 ignore:"true" 与 nonzero:"true" 的组合。
// ignore 只把字段从 schema/query 隐藏，运行时仍绑定并校验；nonzero 又让它在运行时必填。
// 两者并存时 OpenAPI 会放行缺字段的请求而运行时返回 400，接受集合分裂且无法在 3.0 中表达
// 「隐藏的必填字段」，因此要求 Req 定义显式二选一，而不是静默产出不可信的契约。
func checkIgnoreNonzeroConflict(t reflect.Type, fields []fieldMeta) {
	for _, fm := range fields {
		if fm.nonzero && isIgnored(fm.field) {
			panic(fmt.Sprintf(
				"zchttp: field %s in Req struct %s has both ignore:\"true\" and nonzero:\"true\": "+
					"ignore hides it from the schema while nonzero keeps it required at runtime, "+
					"so the generated contract cannot match runtime; keep only one of the two tags",
				fm.field.Name, t.String(),
			))
		}
	}
}

// checkDuplicateJSONNames 在注册期拒绝重复 JSON 名。递归展开无 json 名的匿名嵌入，
// 带 json 名的嵌入作为普通字段，不递归；json:"-" 跳过，json:"-," 是名为 "-" 的字段。
// 与 encoding/json 的“同深度冲突丢弃/浅层遮蔽”不同，Req 定义出现任何重复 JSON 名都 panic。
func checkDuplicateJSONNames(t reflect.Type) {
	seen := make(map[string]reflect.StructField)
	var walk func(reflect.Type)
	visiting := make(map[reflect.Type]bool)
	walk = func(rt reflect.Type) {
		if visiting[rt] {
			return
		}
		visiting[rt] = true
		defer delete(visiting, rt)
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if sf.Anonymous && sf.Type == metaType {
				continue
			}
			if !sf.IsExported() {
				if !sf.Anonymous {
					continue
				}
				et := derefType(sf.Type)
				if sf.Type.Kind() == reflect.Ptr || et.Kind() != reflect.Struct {
					continue
				}
			}
			if isJSONExcluded(sf) {
				continue
			}
			name := tagName(sf.Tag.Get("json"))
			if !isValidJSONTag(name) {
				name = ""
			}
			if name == "" && sf.Anonymous {
				if et := derefType(sf.Type); et.Kind() == reflect.Struct {
					walk(et)
					continue
				}
			}
			if name == "" {
				name = sf.Name
			}
			if prev, ok := seen[name]; ok {
				panic(fmt.Sprintf(
					"zchttp: duplicate json name %q in Req struct %s: fields %s and %s",
					name, t.String(), prev.Name, sf.Name,
				))
			}
			seen[name] = sf
		}
	}
	walk(t)
}

// isBoundTimeType 判断字段类型是否为绑定链路支持解析的时间形态，与 binding.go 的
// setFieldValue / parseScalar 能力保持一致：time.Time、其任意层指针，以及以它们为元素的单层切片。
// 判定过窄会让 time_format / time_location 在指针与切片字段上被静默丢弃（元数据层丢掉标签，
// 绑定层退化为自动探测），因此这里的形态必须与绑定实现同步维护。
// 指针解引用复用带上限的 derefType：自引用命名类型（type P *P）必须在这里终止。
func isBoundTimeType(t reflect.Type) bool {
	if t.Kind() == reflect.Slice {
		return derefType(t.Elem()) == timeType
	}
	return derefType(t) == timeType
}

// fieldByIndex 沿索引路径从根结构体出发定位到目标字段，中间若遇 nil 指针则自动初始化。
// 供绑定/校验/默认值路径使用，保证嵌套结构体中的字段可安全访问。
// 支持多级索引路径（如 []int{0,1}），用于匿名嵌入 struct 展开后的字段定位。
// Ptr 分支处理嵌入指针字段（如 *Base）的自动初始化，确保多级路径可安全遍历。
func fieldByIndex(v reflect.Value, indices []int) reflect.Value {
	for _, i := range indices {
		if v.Kind() == reflect.Ptr {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v
}

// isStructPtr 判断类型是否为指向结构体的指针
func isStructPtr(t reflect.Type) bool {
	return t.Kind() == reflect.Ptr && t.Elem().Kind() == reflect.Struct
}

// isStructLike 判断类型是否为 struct 或指向 struct 的指针（含多级指针）。
// 用于判定匿名嵌入字段是否应被展开（对齐 encoding/json 语义）。
// 复用带上限的 derefType，防自引用指针类型死循环（修复 REC-07；该触发路径实际
// 被编译器封死——嵌入 *T 要求 T 非指针，此处为预防性加固）。
func isStructLike(t reflect.Type) bool {
	return derefType(t).Kind() == reflect.Struct
}

// isFlattenableEmbed 判断匿名嵌入字段是否会被 buildStructMeta 展开为顶层字段：
// 导出 struct / 指向 struct 的指针，或未导出的值 struct（未导出指针嵌入已被跳过展开）。
// 供 hasNonzeroInTree / hasRequestPhaseDefaults / checkUnsupportedDefaults 三个
// 原始类型树扫描器使用，使其穿透未导出嵌入字段的规则与 buildStructMeta 的展开逻辑保持一致。
func isFlattenableEmbed(f reflect.StructField) bool {
	if !f.Anonymous || !isStructLike(f.Type) {
		return false
	}
	// 未导出指针嵌入（type Req struct{ *base }）已被 buildStructMeta 跳过展开
	if f.PkgPath != "" && f.Type.Kind() == reflect.Ptr {
		return false
	}
	return true
}
