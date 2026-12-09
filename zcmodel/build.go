package zcmodel

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// generatedLocalNames 为生成方法分配确定性且互不冲突的局部标识符。
// reserved 是生成代码字段类型中实际使用的 import 本地名；基础名冲突时追加 2、3…，
// 避免 d/e 等包别名被方法接收者或局部变量遮蔽。
func generatedLocalNames(reserved map[string]bool, bases ...string) []string {
	used := make(map[string]bool, len(reserved)+len(bases))
	for name := range reserved {
		used[name] = true
	}
	out := make([]string, len(bases))
	for i, base := range bases {
		name := base
		for suffix := 2; used[name]; suffix++ {
			name = fmt.Sprintf("%s%d", base, suffix)
		}
		used[name] = true
		out[i] = name
	}
	return out
}

// buildToDOMethod 生成 Entity 的 ToDO 转换方法。
// 支持传入已有 DO 实例进行复用；Entity 字段为值类型，直接赋给 DO 的 any 字段，无需 nil 判断。
// reserved 为字段类型引用到的 import 本地名，生成方法必须避开这些标识符。
func buildToDOMethod(entityName, doName string, columns []Column, reserved map[string]bool) string {
	var buf bytes.Buffer
	// 首字符按 rune 小写（lowerFirst），避免多字节字符被按字节截断产生非法参数名
	lowerDO := lowerFirst(doName)
	locals := generatedLocalNames(reserved, "e", "d", lowerDO)
	recv, doVar, param := locals[0], locals[1], locals[2]
	buf.WriteString(fmt.Sprintf("func (%s *%s) ToDO(%s ...*%s) *%s {\n", recv, entityName, param, doName, doName))
	buf.WriteString("\tvar " + doVar + " *" + doName + "\n")
	buf.WriteString(fmt.Sprintf("\tif len(%s) > 0 && %s[0] != nil {\n", param, param))
	buf.WriteString("\t\t" + doVar + " = " + param + "[0]\n")
	buf.WriteString("\t} else {\n")
	buf.WriteString("\t\t" + doVar + " = &" + doName + "{}\n")
	buf.WriteString("\t}\n")
	for _, col := range columns {
		buf.WriteString(fmt.Sprintf("\t%s.%s = %s.%s\n", doVar, col.StructFieldInfo.Name, recv, col.StructFieldInfo.Name))
	}
	buf.WriteString("\treturn " + doVar + "\n")
	buf.WriteString("}")
	return buf.String()
}

// buildToEntityMethod 生成 DO 的 ToEntity 转换方法。
// 支持传入已有 Entity 实例进行复用；DO 字段为 any 类型，通过类型断言还原为具体类型并赋值，断言失败则跳过该字段。
// reserved 为字段类型引用到的 import 本地名，生成方法必须避开这些标识符。
func buildToEntityMethod(entityName, doName string, columns []Column, reserved map[string]bool) string {
	var buf bytes.Buffer
	lowerEnt := lowerFirst(entityName)
	locals := generatedLocalNames(reserved, "d", "e", lowerEnt)
	recv, entVar, param := locals[0], locals[1], locals[2]
	buf.WriteString(fmt.Sprintf("func (%s *%s) ToEntity(%s ...*%s) *%s {\n", recv, doName, param, entityName, entityName))
	buf.WriteString("\tvar " + entVar + " *" + entityName + "\n")
	buf.WriteString(fmt.Sprintf("\tif len(%s) > 0 && %s[0] != nil {\n", param, param))
	buf.WriteString("\t\t" + entVar + " = " + param + "[0]\n")
	buf.WriteString("\t} else {\n")
	buf.WriteString("\t\t" + entVar + " = &" + entityName + "{}\n")
	buf.WriteString("\t}\n")
	for _, col := range columns {
		buf.WriteString(fmt.Sprintf("\tif v, ok := %s.%s.(%s); ok {\n", recv, col.StructFieldInfo.Name, col.StructFieldInfo.Type))
		buf.WriteString(fmt.Sprintf("\t\t%s.%s = v\n", entVar, col.StructFieldInfo.Name))
		buf.WriteString("\t}\n")
	}
	buf.WriteString("\treturn " + entVar + "\n")
	buf.WriteString("}")
	return buf.String()
}

// structTagPart 是结构体 tag 的一个键值对。
type structTagPart struct {
	key   string
	value string
}

// formatStructTag 将键值对组装为结构体 tag 字面量，无条目时返回空串。
// 值先经 strconv.Quote 转义（控制字符、双引号、反斜杠），保证 reflect.StructTag
// 可通过 strconv.Unquote 完整还原原值。
// 常规情况使用反引号原始字符串；任一键或值含反引号时，整体改用双引号解释型字符串
// 字面量——反引号会提前终止原始字符串，但可安全出现在解释型字符串中，从而完整保留
// 反引号（列名含反引号时列映射 tag 仍等于真实列名）。
func formatStructTag(parts []structTagPart) string {
	if len(parts) == 0 {
		return ""
	}
	var b strings.Builder
	hasBacktick := false
	for i, p := range parts {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(p.key)
		b.WriteByte(':')
		b.WriteString(strconv.Quote(p.value))
		if strings.ContainsRune(p.key, '`') || strings.ContainsRune(p.value, '`') {
			hasBacktick = true
		}
	}
	content := b.String()
	if hasBacktick {
		return strconv.Quote(content)
	}
	return "`" + content + "`"
}

// sanitizeCommentLine 将文本中的换行/回车替换为空格，避免注释被撑断成裸行导致生成代码语法错误。
// TableComment、索引名与索引列文本进入 doc 注释前统一经此净化。
// gofmt 会把 doc 注释中连续两个单引号/反引号规范化为弯引号，因此在相邻两个引号之间插入
// 零宽空格 U+200B 阻止改写，使注释读起来与原文一致。
func sanitizeCommentLine(s string) string {
	s = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(s)
	for _, pair := range []string{"''", "``"} {
		for strings.Contains(s, pair) {
			s = strings.ReplaceAll(s, pair, pair[:1]+"\u200b"+pair[1:])
		}
	}
	return s
}

// ddlExtraWhiteList 是 ddl 片段允许渲染的 MySQL EXTRA 标记：marker 为大小写不敏感的匹配串，
// output 为 DDL 惯例的大写输出形态，切片顺序即片段内的输出顺序（保证产物稳定）。
// precision 为 true 的项会追加 EXTRA 中紧随 marker 的 (n) 精度（如 CURRENT_TIMESTAMP(3)）。
// DEFAULT_GENERATED 不在白名单内——默认值已由 DEFAULT 段呈现，属元数据噪音。
var ddlExtraWhiteList = []struct {
	marker    string
	output    string
	precision bool
}{
	{"auto_increment", "AUTO_INCREMENT", false},
	{"on update current_timestamp", "ON UPDATE CURRENT_TIMESTAMP", true},
	{"virtual generated", "VIRTUAL GENERATED", false},
	{"stored generated", "STORED GENERATED", false},
}

// mysqlTextBlobTypes 是 MySQL 不接受默认值的 TEXT/BLOB 族类型：
// SHOW CREATE TABLE 对它们只输出类型名，不补 DEFAULT NULL。
var mysqlTextBlobTypes = map[string]bool{
	"tinytext": true, "text": true, "mediumtext": true, "longtext": true,
	"tinyblob": true, "blob": true, "mediumblob": true, "longblob": true,
}

// isMySQLTextBlobType 判定类型是否属于 TEXT/BLOB 族：取括号前的基名，忽略大小写与首尾空白。
func isMySQLTextBlobType(typ string) bool {
	base := typ
	if i := strings.IndexByte(base, '('); i >= 0 {
		base = base[:i]
	}
	return mysqlTextBlobTypes[strings.ToLower(strings.TrimSpace(base))]
}

// hasGeneratedColumnExtra 判定 EXTRA 是否标记生成列（VIRTUAL/STORED GENERATED）。
// 不能用「含 generated」判定——DEFAULT_GENERATED 只表示默认值是表达式，不是生成列。
func hasGeneratedColumnExtra(extra string) bool {
	lower := strings.ToLower(extra)
	return strings.Contains(lower, "virtual generated") || strings.Contains(lower, "stored generated")
}

// assembleDDLFragment 组装字段的类 DDL 列定义片段：{Type} [{NULL|NOT NULL}] [DEFAULT 值] [EXTRA 白名单项]。
// Type 与 Default 取方言元数据原样，NULL 标记为显式书写（Nullable 为 nil 表示未知，整段省略，
// 避免手动构造 Input 时把可空列误标为 NOT NULL），EXTRA 仅保留白名单项。
//
// MySQL 例外（DOC-12）：information_schema 的 COLUMN_DEFAULT 为 NULL 时无法区分「无默认值」与
// 「显式 DEFAULT NULL」，而可空标量列的有效默认值就是 NULL。因此 Dialect 为 mysql、Default 为 nil、
// Nullable 为 true、非生成列、非 TEXT/BLOB 族时，按 SHOW CREATE TABLE 的形态输出 {Type} DEFAULT NULL，
// 用 DEFAULT NULL 取代 NULL 标记（不输出 {Type} NULL DEFAULT NULL）。
// 返回未转义的原始文本，写入 tag 前由调用方经 formatStructTag 统一转义。
func assembleDDLFragment(col Column, dialect Dialect) string {
	parts := []string{col.Type}
	if dialect == DialectMysql && col.Default == nil && col.Nullable != nil && *col.Nullable &&
		!isMySQLTextBlobType(col.Type) && !hasGeneratedColumnExtra(col.Extra) {
		parts = append(parts, "DEFAULT NULL")
	} else {
		if col.Nullable != nil {
			if *col.Nullable {
				parts = append(parts, "NULL")
			} else {
				parts = append(parts, "NOT NULL")
			}
		}
		if col.Default != nil {
			parts = append(parts, "DEFAULT "+formatDDLDefault(*col.Default))
		}
	}
	parts = append(parts, ddLExtraParts(col.Extra)...)
	return strings.Join(parts, " ")
}

// formatDDLDefault 渲染 DEFAULT 段的值：空串补一对单引号还原为字符串字面量（MySQL 元数据对
// DEFAULT 空串给出裸空串，直接拼接会产出悬空的 DEFAULT 关键字，而空串唯一无歧义地只能是
// 字符串字面量），其余值方言原样。
// 注：本注释刻意用「一对单引号」文字描述而非直接写出——gofmt 对声明级 doc 注释做智能引号
// 规范化，连续两个单引号会被改写成右双引号、连续两个反引号会被改写成左双引号，直接写出
// 会导致 gofmt 校验不通过（返回值本身不受影响，仍是普通字符串字面量）。
func formatDDLDefault(v string) string {
	if v == "" {
		return "''"
	}
	return v
}

// ddLExtraParts 按白名单顺序取出 EXTRA 中允许渲染的标记（大小写不敏感匹配），输出 DDL 惯例的大写形态，
// ON UPDATE CURRENT_TIMESTAMP 保留其后的 (n) 精度。
// 生成列（VIRTUAL/STORED GENERATED）必须保留：该列不可写，片段是 DO 侧唯一能提示这一点的地方。
func ddLExtraParts(extra string) []string {
	if extra == "" {
		return nil
	}
	lower := strings.ToLower(extra)
	var parts []string
	for _, item := range ddlExtraWhiteList {
		i := strings.Index(lower, item.marker)
		if i < 0 {
			continue
		}
		out := item.output
		if item.precision {
			out += precisionSuffix(lower[i+len(item.marker):])
		}
		parts = append(parts, out)
	}
	return parts
}

// precisionSuffix 返回 s 开头形如 (n) 的精度后缀（n 为一位或多位数字），不存在时返回空串。
func precisionSuffix(s string) string {
	if !strings.HasPrefix(s, "(") {
		return ""
	}
	end := strings.IndexByte(s, ')')
	if end < 2 {
		return ""
	}
	for _, r := range s[1:end] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return s[:end+1]
}

// buildStructDocComment 组装结构体 doc 注释：首行为 comment，其后追加索引注释块（无索引时不追加）。
// comment 与索引文本经换行净化，避免注释行断裂；两者均为空时返回空串（不生成注释）。
func buildStructDocComment(comment string, indexes []IndexInfo) string {
	lines := make([]string, 0, len(indexes)+4)
	if comment != "" {
		lines = append(lines, "// "+sanitizeCommentLine(comment))
	}
	if block := buildIndexCommentBlock(indexes); len(block) > 0 {
		lines = append(lines, "//", "// 索引:")
		lines = append(lines, block...)
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// buildIndexCommentBlock 渲染索引清单，排序固定为 PRIMARY → UNIQUE（索引名字典序）→ 普通（索引名字典序），
// 主键行渲染为 PRIMARY KEY (cols)，不显示方言内部物理索引名。返回的行均为完整注释行，
// bullet 前缀采用 gofmt 对 doc 注释清单的规范形态（// + 三个空格 + "- "），使产物与 gofmt 输出一致。
func buildIndexCommentBlock(indexes []IndexInfo) []string {
	if len(indexes) == 0 {
		return nil
	}
	// 副本排序：渲染不得改动调用方传入的切片（generate.go 直接透传 Input.Indexes）
	ordered := make([]IndexInfo, len(indexes))
	copy(ordered, indexes)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Primary != ordered[j].Primary {
			return ordered[i].Primary
		}
		if ordered[i].Unique != ordered[j].Unique {
			return ordered[i].Unique
		}
		return ordered[i].Name < ordered[j].Name
	})
	lines := make([]string, 0, len(ordered))
	for _, idx := range ordered {
		cols := sanitizeCommentLine(strings.Join(idx.Columns, ", "))
		switch {
		case idx.Primary:
			lines = append(lines, "//   - PRIMARY KEY ("+cols+")")
		case idx.Unique:
			lines = append(lines, "//   - UNIQUE KEY "+sanitizeCommentLine(idx.Name)+" ("+cols+")")
		default:
			lines = append(lines, "//   - KEY "+sanitizeCommentLine(idx.Name)+" ("+cols+")")
		}
	}
	return lines
}

// buildStruct 生成结构体定义的字符串，tag 顺序为 json、columnTagName、primary_key、ddl、description，
// 字段名和类型按最长者计算宽度对齐（最终产物在 writeGeneratedFile 中会经 go/format 统一格式化）。
// 当 col.Comment 非空时生成 `description:"Comment"` tag；col.Type 非空时生成 `ddl` tag；
// col.PrimaryKey 为 true 时生成 `primary_key:"true"` tag。
// comment 非空或 indexes 非空时在 type 声明前生成 doc 注释（含索引块）。
// useAny 为 true 时字段类型使用 any（用于 DO 结构体），为 false 时使用具体类型（用于 Entity 结构体）。
// columnTagName 指定结构体字段的 tag 名称（如 "column"、"db" 等），为空时不生成列名 tag，避免产生空 tag 名 `:"colname"`。
// json、列映射、ddl、description 的 tag 值由 formatStructTag 统一转义；含引号、反斜杠、换行或
// 反引号的列名也能经反射完整还原（含反引号时整个 tag 使用解释型字符串字面量）。
// dialect 决定 ddl 片段的方言归一化（mysql 的可空无默认值列渲染 DEFAULT NULL，见 assembleDDLFragment）。
func buildStruct(name string, columns []Column, useAny bool, comment string, columnTagName string, indexes []IndexInfo, dialect Dialect) string {
	// 计算字段名和类型的最大宽度，用于对齐
	maxNameLen, maxTypeLen := 0, 0
	for _, col := range columns {
		if l := len(col.StructFieldInfo.Name); l > maxNameLen {
			maxNameLen = l
		}
		typeLen := len(col.StructFieldInfo.Type)
		if useAny {
			typeLen = len("any")
		}
		if typeLen > maxTypeLen {
			maxTypeLen = typeLen
		}
	}
	var buf bytes.Buffer
	if doc := buildStructDocComment(comment, indexes); doc != "" {
		buf.WriteString(doc)
	}
	buf.WriteString(fmt.Sprintf("type %s struct {\n", name))
	for _, col := range columns {
		var goType string
		if useAny {
			goType = "any"
		} else {
			goType = col.StructFieldInfo.Type
		}
		// 构建字段 tag：顺序为 json、columnTagName、primary_key、ddl、description；各自数据为空时跳过
		var tagParts []structTagPart
		if col.StructFieldInfo.JsonTagValue != "" {
			tagParts = append(tagParts, structTagPart{"json", col.StructFieldInfo.JsonTagValue})
		}
		if columnTagName != "" {
			tagParts = append(tagParts, structTagPart{columnTagName, col.Name})
		}
		if col.PrimaryKey {
			tagParts = append(tagParts, structTagPart{"primary_key", "true"})
		}
		if col.Type != "" {
			tagParts = append(tagParts, structTagPart{"ddl", assembleDDLFragment(col, dialect)})
		}
		if col.Comment != "" {
			tagParts = append(tagParts, structTagPart{"description", col.Comment})
		}
		tag := formatStructTag(tagParts)
		buf.WriteString(fmt.Sprintf("\t%-*s %-*s %s\n", maxNameLen, col.StructFieldInfo.Name, maxTypeLen, goType, tag))
	}
	buf.WriteString("}")
	return buf.String()
}
