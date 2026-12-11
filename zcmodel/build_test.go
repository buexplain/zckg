package zcmodel

import (
	"go/format"
	"go/parser"
	"go/token"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// testColumns 构造测试用列信息
func testColumns() []Column {
	return []Column{
		{Name: "id", Comment: "主键", StructFieldInfo: StructFieldInfo{Name: "ID", Type: "int64", JsonTagValue: "id"}},
		{Name: "user_name", Comment: "用户名", StructFieldInfo: StructFieldInfo{Name: "UserName", Type: "string", JsonTagValue: "userName"}},
		{Name: "created_at", StructFieldInfo: StructFieldInfo{Name: "CreatedAt", Type: "time.Time", JsonTagValue: "createdAt"}},
	}
}

// TestBuildStruct_Entity 验证 Entity 结构体生成：具体类型、tag 顺序为 json/db/description
func TestBuildStruct_Entity(t *testing.T) {
	got := buildStruct("UserInfoEntity", testColumns(), false, "UserInfoEntity 用户表", "db", nil, DialectMysql)
	want := []string{
		"// UserInfoEntity 用户表",
		"type UserInfoEntity struct {",
		"`json:\"id\" db:\"id\" description:\"主键\"`",
		"`json:\"userName\" db:\"user_name\" description:\"用户名\"`",
		"`json:\"createdAt\" db:\"created_at\"`",
	}
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("buildStruct 输出缺少: %s\n输出:\n%s", s, got)
		}
	}
	// 字段类型按 gofmt 对齐，用正则匹配字段行
	wantRegex := []*regexp.Regexp{
		regexp.MustCompile(`ID\s+int64\s+` + "`json:\"id\" db:\"id\" description:\"主键\"`"),
		regexp.MustCompile(`UserName\s+string\s+` + "`json:\"userName\" db:\"user_name\" description:\"用户名\"`"),
		regexp.MustCompile(`CreatedAt\s+time\.Time\s+` + "`json:\"createdAt\" db:\"created_at\"`"),
	}
	for _, re := range wantRegex {
		if !re.MatchString(got) {
			t.Errorf("buildStruct 输出未匹配: %v\n输出:\n%s", re, got)
		}
	}
}

// TestBuildStruct_DO 验证 DO 结构体生成：字段类型统一为 any
func TestBuildStruct_DO(t *testing.T) {
	got := buildStruct("UserInfoDO", testColumns(), true, "", "db", nil, DialectMysql)
	if !strings.Contains(got, "type UserInfoDO struct {") {
		t.Errorf("buildStruct 输出缺少结构体声明:\n%s", got)
	}
	if !regexp.MustCompile(`ID\s+any\s+` + "`json:\"id\" db:\"id\" description:\"主键\"`").MatchString(got) {
		t.Errorf("buildStruct useAny 输出缺少 any 类型字段:\n%s", got)
	}
	if strings.Contains(got, "int64") {
		t.Errorf("buildStruct useAny 输出不应包含具体类型 int64:\n%s", got)
	}
}

// TestBuildStruct_CustomTagName 验证自定义 tag 名称（如 "column"）
func TestBuildStruct_CustomTagName(t *testing.T) {
	got := buildStruct("UserInfoEntity", testColumns(), false, "", "column", nil, DialectMysql)
	if !strings.Contains(got, "`json:\"id\" column:\"id\" description:\"主键\"`") {
		t.Errorf("buildStruct 自定义 tag 名称输出错误:\n%s", got)
	}
}

// TestBuildStruct_EmptyComment 验证无注释字段不生成 description tag
func TestBuildStruct_EmptyComment(t *testing.T) {
	cols := []Column{
		{Name: "id", StructFieldInfo: StructFieldInfo{Name: "ID", Type: "int64"}},
	}
	got := buildStruct("Entity", cols, false, "", "db", nil, DialectMysql)
	if strings.Contains(got, "description:") {
		t.Errorf("无注释字段不应生成 description tag:\n%s", got)
	}
	// 无 JsonTagValue 时不应生成 json tag
	if !regexp.MustCompile(`ID\s+int64\s+` + "`db:\"id\"`").MatchString(got) {
		t.Errorf("无 JsonTagValue 字段只应包含 db tag:\n%s", got)
	}
}

// TestBuildToDOMethod 验证 ToDO 方法生成：复用参数、直接赋值不取指针
func TestBuildToDOMethod(t *testing.T) {
	got := buildToDOMethod("UserInfoEntity", "UserInfoDO", testColumns(), nil)
	want := []string{
		"func (e *UserInfoEntity) ToDO(userInfoDO ...*UserInfoDO) *UserInfoDO {",
		"if len(userInfoDO) > 0 && userInfoDO[0] != nil {",
		"d = userInfoDO[0]",
		"d = &UserInfoDO{}",
		"d.ID = e.ID",
		"d.UserName = e.UserName",
		"d.CreatedAt = e.CreatedAt",
		"return d",
	}
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("buildToDOMethod 输出缺少: %s\n输出:\n%s", s, got)
		}
	}
	if strings.Contains(got, "&e.") {
		t.Errorf("buildToDOMethod 不应取地址赋值:\n%s", got)
	}
}

// TestFormatStructTag 验证 tag 组装：常规值使用反引号原始字符串；值含反引号时改用
// 双引号解释型字符串字面量。两种形态都必须能被 strconv.Unquote 还原为 tag 内容，
// 再经 reflect.StructTag.Get 完整还原原值（含双引号、换行、反斜杠与反引号）。
func TestFormatStructTag(t *testing.T) {
	tests := []struct {
		name     string
		parts    []structTagPart
		wantRaw  bool
		wantVals map[string]string
	}{
		{name: "无条目", parts: nil, wantVals: nil},
		{name: "普通文本", parts: []structTagPart{{"json", "userName"}}, wantRaw: true, wantVals: map[string]string{"json": "userName"}},
		{name: "双引号与换行", parts: []structTagPart{{"description", "第一行\"quoted\"\n第二行"}}, wantRaw: true, wantVals: map[string]string{"description": "第一行\"quoted\"\n第二行"}},
		{name: "反斜杠", parts: []structTagPart{{"description", `C:\temp\a`}}, wantRaw: true, wantVals: map[string]string{"description": `C:\temp\a`}},
		{name: "反引号列名", parts: []structTagPart{{"db", "a`b"}}, wantRaw: false, wantVals: map[string]string{"db": "a`b"}},
		{name: "反引号注释", parts: []structTagPart{{"description", "列表`封面`"}}, wantRaw: false, wantVals: map[string]string{"description": "列表`封面`"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tag := formatStructTag(tt.parts)
			if len(tt.parts) == 0 {
				if tag != "" {
					t.Fatalf("formatStructTag(nil) = %q, want empty", tag)
				}
				return
			}
			if tt.wantRaw {
				if !strings.HasPrefix(tag, "`") || !strings.HasSuffix(tag, "`") {
					t.Fatalf("普通值应使用反引号原始字符串，got %q", tag)
				}
			} else if !strings.HasPrefix(tag, `"`) {
				t.Fatalf("含反引号的值应使用解释型字符串字面量，got %q", tag)
			}
			content, err := strconv.Unquote(tag)
			if err != nil {
				t.Fatalf("tag 字面量无法 Unquote: %v\n%s", err, tag)
			}
			for key, want := range tt.wantVals {
				if got := reflect.StructTag(content).Get(key); got != want {
					t.Errorf("tag %q 还原失败: got %q, want %q\ntag 字面量: %s", key, got, want, tag)
				}
			}
		})
	}
}

// TestFormatStructTag_ReflectRestore 验证含换行与双引号的注释经两次 Unquote 后完整还原。
func TestFormatStructTag_ReflectRestore(t *testing.T) {
	comment := "列表封面，示例：[{\"url\":\"https://a.c.cc/1.jpg\"}]\n第二行说明"
	tag := formatStructTag([]structTagPart{{"json", "listCover"}, {"db", "list_cover"}, {"description", comment}})
	content, err := strconv.Unquote(tag)
	if err != nil {
		t.Fatalf("tag 字面量无法 Unquote: %v\n%s", err, tag)
	}
	if got := reflect.StructTag(content).Get("description"); got != comment {
		t.Errorf("reflect 还原失败\ngot:  %q\nwant: %q", got, comment)
	}
}

// TestBuildStruct_CommentWithSpecialChars 验证含双引号/反引号/换行的注释生成的代码可解析且反射可完整读取
func TestBuildStruct_CommentWithSpecialChars(t *testing.T) {
	comment := "列表封面，示例：[{\"url\":\"https://a.c.cc/1.jpg\"}]\n第二行"
	cols := []Column{
		{Name: "list_cover", Comment: comment, StructFieldInfo: StructFieldInfo{Name: "ListCover", Type: "string", JsonTagValue: "listCover"}},
	}
	got := buildStruct("TEntity", cols, false, "", "db", nil, DialectMysql)
	// 语法可解析（反引号字符串不会被提前终止、tag 为单行）
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, "", "package model\n"+got, parser.AllErrors); err != nil {
		t.Fatalf("生成代码存在语法错误: %v\n%s", err, got)
	}
	// 换行/双引号已转义为转义序列，不会破坏 tag 解析
	if !regexp.MustCompile(`description:"列表封面，示例：\[\{\\"url\\":\\"https://a\.c\.cc/1\.jpg\\"\}\]\\n第二行"`).MatchString(got) {
		t.Errorf("description tag 未正确转义:\n%s", got)
	}
	// 提取 tag 经 reflect 验证可完整还原
	m := regexp.MustCompile(`db:"list_cover" description:"(.*)"`).FindStringSubmatch(got)
	if len(m) != 2 {
		t.Fatalf("无法提取 description tag:\n%s", got)
	}
	if gotDesc := reflect.StructTag(`description:"` + m[1] + `"`).Get("description"); gotDesc != comment {
		t.Errorf("reflect 还原失败\ngot:  %q\nwant: %q", gotDesc, comment)
	}
}

// TestBuildStruct_JsonTagValueWithSpecialChars 验证含双引号/换行/反斜杠的 JsonTagValue
// 生成的代码可解析且 reflect.StructTag 可完整还原（与 Comment 的净化行为对齐）。
func TestBuildStruct_JsonTagValueWithSpecialChars(t *testing.T) {
	jsonTag := "列表[\"a\"]\n第二行\\x"
	cols := []Column{
		{Name: "list_cover", StructFieldInfo: StructFieldInfo{Name: "ListCover", Type: "string", JsonTagValue: jsonTag}},
	}
	got := buildStruct("TEntity", cols, false, "", "db", nil, DialectMysql)
	// 语法可解析（双引号/换行/反斜杠均被转义，反引号字符串不会被提前终止）
	file, err := parser.ParseFile(token.NewFileSet(), "", "package model\n"+got, parser.AllErrors)
	if err != nil {
		t.Fatalf("生成代码存在语法错误: %v\n%s", err, got)
	}
	tag := fieldTagOf(file, "ListCover")
	if tag == "" {
		t.Fatalf("未提取到字段 tag:\n%s", got)
	}
	if gotJSON := reflect.StructTag(tag).Get("json"); gotJSON != jsonTag {
		t.Errorf("json tag 还原失败\ngot:  %q\nwant: %q", gotJSON, jsonTag)
	}
}

// TestBuildStruct_JsonTagValueWithBacktick 验证含反引号的 JsonTagValue 完整保留：
// 整个 tag 改用双引号解释型字符串字面量，代码可解析且 reflect 读回原值。
func TestBuildStruct_JsonTagValueWithBacktick(t *testing.T) {
	const jsonTag = "列表`封面`"
	cols := []Column{
		{Name: "list_cover", StructFieldInfo: StructFieldInfo{Name: "ListCover", Type: "string", JsonTagValue: jsonTag}},
	}
	got := buildStruct("TEntity", cols, false, "", "db", nil, DialectMysql)
	file, err := parser.ParseFile(token.NewFileSet(), "", "package model\n"+got, parser.AllErrors)
	if err != nil {
		t.Fatalf("生成代码存在语法错误: %v\n%s", err, got)
	}
	tag := fieldTagOf(file, "ListCover")
	if gotJSON := reflect.StructTag(tag).Get("json"); gotJSON != jsonTag {
		t.Errorf("json tag 未保留反引号: got %q, want %q\n%s", gotJSON, jsonTag, got)
	}
}

// TestBuildStruct_ColumnTagValueWithSpecialChars 验证列映射 tag 的值（列名）与 json/ddl 一样经统一转义：
// PG/SQLite 引号标识符可含双引号、反斜杠、换行，未转义时 Lookup 会静默读出截断值或失败并连带吞掉后续 tag；
// 转义后从 AST 提取的 tag 经 reflect.StructTag.Lookup 完整还原列名，且后续 ddl tag 不受影响。
// 反引号列名改用解释型字符串字面量承载 tag，从而完整保留真实列名。
func TestBuildStruct_ColumnTagValueWithSpecialChars(t *testing.T) {
	cases := []struct{ name, col, want string }{
		{"双引号", `a"b`, `a"b`},
		{"反斜杠", `a\b`, `a\b`},
		{"换行", "a\nb", "a\nb"},
		{"反引号完整保留", "a`b", "a`b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cols := []Column{{Name: tc.col, Type: "text", StructFieldInfo: StructFieldInfo{Name: "F", Type: "string"}}}
			got := buildStruct("TEntity", cols, false, "", "db", nil, DialectMysql)
			file, err := parser.ParseFile(token.NewFileSet(), "", "package model\n"+got, parser.AllErrors)
			if err != nil {
				t.Fatalf("生成代码存在语法错误: %v\n%s", err, got)
			}
			tag := reflect.StructTag(fieldTagOf(file, "F"))
			if v, ok := tag.Lookup("db"); !ok || v != tc.want {
				t.Errorf("db tag 还原失败: Lookup = (%q, %v), want %q\n%s", v, ok, tc.want, got)
			}
			if v, ok := tag.Lookup("ddl"); !ok || v != "text" {
				t.Errorf("后续 ddl tag 应完整可读: Lookup = (%q, %v)\n%s", v, ok, got)
			}
		})
	}
}

// TestBuildStruct_EmptyColumnTagName 验证 ColumnTagName 为空时跳过列名 tag，仅保留 json/description，
// 且无任何 tag 的字段不输出空反引号。
func TestBuildStruct_EmptyColumnTagName(t *testing.T) {
	cols := []Column{
		{Name: "id", Comment: "主键", StructFieldInfo: StructFieldInfo{Name: "ID", Type: "int64", JsonTagValue: "id"}},
		{Name: "user_name", StructFieldInfo: StructFieldInfo{Name: "UserName", Type: "string"}},
	}
	got := buildStruct("UserInfoEntity", cols, false, "", "", nil, DialectMysql)
	// 不生成空 tag 名（反引号后直接跟冒号的 `:"id"` 模式）
	if strings.Contains(got, "`:\"") {
		t.Errorf("ColumnTagName 为空时不应生成空 tag 名:\n%s", got)
	}
	// json/description tag 仍保留
	if !strings.Contains(got, "`json:\"id\" description:\"主键\"`") {
		t.Errorf("json/description tag 应保留:\n%s", got)
	}
	// 无任何 tag 的字段不输出空反引号
	if strings.Contains(got, "``") {
		t.Errorf("无 tag 字段不应输出空 tag:\n%s", got)
	}
}

// ==================== ddl 片段组装（assembleDDLFragment） ====================

// TestAssembleDDLFragment_NullableTriState 验证 NULL 标记的三态语义：
// true → NULL、false → NOT NULL、nil（未知）→ 整段省略。
// nil 省略是有意为之——手工构造 Input 未设置该字段时，若缺省渲染 NOT NULL 会把可空列静默误标。
// MySQL 的可空无默认值列走 DOC-12 归一化（DEFAULT NULL 取代 NULL 标记），故三态以 PG/SQLite 锚定，
// 并单列 MySQL 对照。
func TestAssembleDDLFragment_NullableTriState(t *testing.T) {
	cases := []struct {
		name     string
		dialect  Dialect
		nullable *bool
		want     string
	}{
		{"未知省略标记", DialectPostgres, nil, "varchar(255)"},
		{"可空渲染 NULL", DialectPostgres, boolPtr(true), "varchar(255) NULL"},
		{"非空渲染 NOT NULL", DialectPostgres, boolPtr(false), "varchar(255) NOT NULL"},
		{"SQLite 可空渲染 NULL", DialectSqlite, boolPtr(true), "varchar(255) NULL"},
		{"MySQL 可空无默认值归一化", DialectMysql, boolPtr(true), "varchar(255) DEFAULT NULL"},
		{"MySQL 非空仍渲染 NOT NULL", DialectMysql, boolPtr(false), "varchar(255) NOT NULL"},
		{"MySQL 可空性未知仍省略标记", DialectMysql, nil, "varchar(255)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := assembleDDLFragment(Column{Type: "varchar(255)", Nullable: tc.nullable}, tc.dialect)
			if got != tc.want {
				t.Errorf("assembleDDLFragment() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAssembleDDLFragment_MySQLDefaultNullNormalization 锁定 DOC-12 的归一化边界（对齐 MySQL 8.4
// SHOW CREATE TABLE 实测）：mysql + Default=nil + Nullable=true + 非生成列 + 非 TEXT/BLOB 族
// 才输出 {Type} DEFAULT NULL，且不得输出 {Type} NULL DEFAULT NULL；
// TEXT/BLOB 族、生成列、NOT NULL、Nullable 未知、已有默认值五类例外保持原规则。
// DEFAULT_GENERATED 只表示默认值是表达式，不是生成列，不参与排除。
func TestAssembleDDLFragment_MySQLDefaultNullNormalization(t *testing.T) {
	cases := []struct {
		name string
		col  Column
		want string
	}{
		{"int 可空无默认值", Column{Type: "int", Nullable: boolPtr(true)}, "int DEFAULT NULL"},
		{"bigint unsigned", Column{Type: "bigint unsigned", Nullable: boolPtr(true)}, "bigint unsigned DEFAULT NULL"},
		{"decimal 精度", Column{Type: "decimal(10,2)", Nullable: boolPtr(true)}, "decimal(10,2) DEFAULT NULL"},
		{"json 可空", Column{Type: "json", Nullable: boolPtr(true)}, "json DEFAULT NULL"},
		{"enum 值域", Column{Type: "enum('a','b')", Nullable: boolPtr(true)}, "enum('a','b') DEFAULT NULL"},
		{"timestamp", Column{Type: "timestamp", Nullable: boolPtr(true)}, "timestamp DEFAULT NULL"},
		{"bit 精度", Column{Type: "bit(8)", Nullable: boolPtr(true)}, "bit(8) DEFAULT NULL"},
		{"DEFAULT_GENERATED 不是生成列", Column{Type: "datetime", Nullable: boolPtr(true), Extra: "DEFAULT_GENERATED"}, "datetime DEFAULT NULL"},
		{"ON UPDATE 白名单项在 DEFAULT 之后", Column{Type: "datetime(3)", Nullable: boolPtr(true), Extra: "on update CURRENT_TIMESTAMP(3)"}, "datetime(3) DEFAULT NULL ON UPDATE CURRENT_TIMESTAMP(3)"},
		{"text 不补", Column{Type: "text", Nullable: boolPtr(true)}, "text NULL"},
		{"tinytext 不补", Column{Type: "tinytext", Nullable: boolPtr(true)}, "tinytext NULL"},
		{"mediumtext 不补", Column{Type: "mediumtext", Nullable: boolPtr(true)}, "mediumtext NULL"},
		{"longtext 不补", Column{Type: "longtext", Nullable: boolPtr(true)}, "longtext NULL"},
		{"blob 不补", Column{Type: "blob", Nullable: boolPtr(true)}, "blob NULL"},
		{"tinyblob 不补", Column{Type: "tinyblob", Nullable: boolPtr(true)}, "tinyblob NULL"},
		{"mediumblob 不补", Column{Type: "mediumblob", Nullable: boolPtr(true)}, "mediumblob NULL"},
		{"longblob 不补", Column{Type: "longblob", Nullable: boolPtr(true)}, "longblob NULL"},
		{"TEXT 大写不补", Column{Type: "TEXT", Nullable: boolPtr(true)}, "TEXT NULL"},
		{"BLOB 带长度不补", Column{Type: "BLOB(10)", Nullable: boolPtr(true)}, "BLOB(10) NULL"},
		{"虚拟生成列不补", Column{Type: "int", Nullable: boolPtr(true), Extra: "VIRTUAL GENERATED"}, "int NULL VIRTUAL GENERATED"},
		{"存储生成列不补", Column{Type: "int", Nullable: boolPtr(true), Extra: "STORED GENERATED"}, "int NULL STORED GENERATED"},
		{"生成列标记小写也排除", Column{Type: "int", Nullable: boolPtr(true), Extra: "virtual generated"}, "int NULL VIRTUAL GENERATED"},
		{"NOT NULL 不补", Column{Type: "int", Nullable: boolPtr(false)}, "int NOT NULL"},
		{"Nullable 未知不补", Column{Type: "int"}, "int"},
		{"已有默认值不覆盖", Column{Type: "int", Nullable: boolPtr(true), Default: strPtr("0")}, "int NULL DEFAULT 0"},
		{"空串默认值不覆盖", Column{Type: "varchar(10)", Nullable: boolPtr(true), Default: strPtr("")}, "varchar(10) NULL DEFAULT ''"},
		{"显式 NULL 文本原样", Column{Type: "int", Nullable: boolPtr(true), Default: strPtr("NULL")}, "int NULL DEFAULT NULL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := assembleDDLFragment(tc.col, DialectMysql)
			if got != tc.want {
				t.Errorf("assembleDDLFragment() = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "NULL DEFAULT NULL") && tc.col.Default == nil {
				t.Errorf("归一化不得输出 NULL DEFAULT NULL 形态: %q", got)
			}
		})
	}

	// 同一列在 PG/SQLite 下不归一化：显式 DEFAULT NULL 在那两方言是非 nil 的元数据文本
	for _, d := range []Dialect{DialectPostgres, DialectSqlite} {
		col := Column{Type: "int", Nullable: boolPtr(true)}
		if got := assembleDDLFragment(col, d); got != "int NULL" {
			t.Errorf("dialect=%s: assembleDDLFragment() = %q, want %q", d, got, "int NULL")
		}
	}
}

// TestAssembleDDLFragment_Default 验证 DEFAULT 段的在场判定与渲染：
// 判定只看指针不看值——nil 无段、空串补一对单引号还原字面量、其余值方言原样（裸值/表达式/带引号字面量）。
func TestAssembleDDLFragment_Default(t *testing.T) {
	cases := []struct {
		name string
		col  Column
		want string
	}{
		{"无默认值", Column{Type: "varchar(10)", Nullable: boolPtr(false)}, "varchar(10) NOT NULL"},
		{"空串默认值补引号还原字面量", Column{Type: "varchar(10)", Nullable: boolPtr(false), Default: strPtr("")}, "varchar(10) NOT NULL DEFAULT ''"},
		{"MySQL 裸值原样", Column{Type: "varchar(10)", Nullable: boolPtr(false), Default: strPtr("pending")}, "varchar(10) NOT NULL DEFAULT pending"},
		{"数值原样", Column{Type: "decimal(10,2)", Nullable: boolPtr(false), Default: strPtr("0.00")}, "decimal(10,2) NOT NULL DEFAULT 0.00"},
		{"PG 表达式原样", Column{Type: "character varying(20)", Nullable: boolPtr(false), Default: strPtr("'pending'::character varying")}, "character varying(20) NOT NULL DEFAULT 'pending'::character varying"},
		{"SQLite 带引号字面量原样", Column{Type: "text", Nullable: boolPtr(true), Default: strPtr("'x'")}, "text NULL DEFAULT 'x'"},
		{"可空性未知时默认值仍追加", Column{Type: "text", Default: strPtr("1.5")}, "text DEFAULT 1.5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := assembleDDLFragment(tc.col, DialectMysql); got != tc.want {
				t.Errorf("assembleDDLFragment() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAssembleDDLFragment_ExtraWhiteList 验证 MySQL EXTRA 的白名单过滤与固定输出顺序：
// 仅 auto_increment、on update CURRENT_TIMESTAMP、VIRTUAL GENERATED、STORED GENERATED 四项保留，
// 按白名单顺序以大写形态输出，ON UPDATE 项保留紧随其后的 (n) 精度（括号内须为数字）；
// DEFAULT_GENERATED 是噪音、其余标记（如 NDB 的 STORAGE DISK）不在白名单，一律过滤。
func TestAssembleDDLFragment_ExtraWhiteList(t *testing.T) {
	cases := []struct {
		name  string
		typ   string
		extra string
		want  string
	}{
		{"自增小写转大写", "bigint", "auto_increment", "bigint NOT NULL AUTO_INCREMENT"},
		{"DEFAULT_GENERATED 过滤（默认值已由 DEFAULT 段呈现）", "datetime", "DEFAULT_GENERATED", "datetime NOT NULL"},
		{"虚拟生成列保留（该列不可写）", "int", "VIRTUAL GENERATED", "int NOT NULL VIRTUAL GENERATED"},
		{"存储生成列保留", "int", "STORED GENERATED", "int NOT NULL STORED GENERATED"},
		{"多项按白名单顺序而非输入顺序", "timestamp", "DEFAULT_GENERATED on update CURRENT_TIMESTAMP", "timestamp NOT NULL ON UPDATE CURRENT_TIMESTAMP"},
		{"非白名单标记过滤", "varchar(10)", "STORAGE DISK", "varchar(10) NOT NULL"},
		{"匹配大小写不敏感", "bigint", "AUTO_INCREMENT", "bigint NOT NULL AUTO_INCREMENT"},
		// MySQL 8.4 实测：datetime(3)/timestamp(6) 的 EXTRA 形如 on update CURRENT_TIMESTAMP(3)，精度须随 ON UPDATE 保留
		{"ON UPDATE 保留精度", "datetime(3)", "DEFAULT_GENERATED on update CURRENT_TIMESTAMP(3)", "datetime(3) NOT NULL ON UPDATE CURRENT_TIMESTAMP(3)"},
		{"ON UPDATE 保留多位精度", "timestamp(6)", "on update CURRENT_TIMESTAMP(6)", "timestamp(6) NOT NULL ON UPDATE CURRENT_TIMESTAMP(6)"},
		{"括号内非数字不视为精度", "datetime", "on update CURRENT_TIMESTAMP(x)", "datetime NOT NULL ON UPDATE CURRENT_TIMESTAMP"},
		{"空括号不视为精度", "datetime", "on update CURRENT_TIMESTAMP()", "datetime NOT NULL ON UPDATE CURRENT_TIMESTAMP"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			col := Column{Type: tc.typ, Nullable: boolPtr(false), Extra: tc.extra}
			if got := assembleDDLFragment(col, DialectMysql); got != tc.want {
				t.Errorf("assembleDDLFragment() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAssembleDDLFragment_TypePreservedVerbatim 验证类型原样透传：
// enum 值域的单引号、括号与 unsigned 修饰符不被改写（片段是重组的类 DDL 文本，不做归一化）。
func TestAssembleDDLFragment_TypePreservedVerbatim(t *testing.T) {
	col := Column{Type: "enum('pending','paid')", Nullable: boolPtr(false), Extra: "auto_increment"}
	want := "enum('pending','paid') NOT NULL AUTO_INCREMENT"
	if got := assembleDDLFragment(col, DialectMysql); got != want {
		t.Errorf("assembleDDLFragment() = %q, want %q", got, want)
	}
}

// ==================== 索引注释块（buildIndexCommentBlock） ====================

// TestBuildIndexCommentBlock_Ordering 验证排序固定为 PRIMARY → UNIQUE（索引名字典序）→ 普通（索引名字典序），
// 输出稳定以利于 git diff 与 golden 断言；并验证排序在副本上进行，不改动调用方传入的切片。
func TestBuildIndexCommentBlock_Ordering(t *testing.T) {
	indexes := []IndexInfo{
		{Name: "idx_b", Columns: []string{"c"}},
		{Name: "uk_zzz", Columns: []string{"b"}, Unique: true},
		{Name: "user_order_pkey", Columns: []string{"id"}, Unique: true, Primary: true},
		{Name: "idx_a", Columns: []string{"d"}},
		{Name: "uk_aaa", Columns: []string{"a"}, Unique: true},
	}
	want := []string{
		"//   - PRIMARY KEY (id)",
		"//   - UNIQUE KEY uk_aaa (a)",
		"//   - UNIQUE KEY uk_zzz (b)",
		"//   - KEY idx_a (d)",
		"//   - KEY idx_b (c)",
	}
	got := buildIndexCommentBlock(indexes)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("索引块排序错误\ngot:  %q\nwant: %q", got, want)
	}
	// 渲染不得改动调用方传入的切片（generate.go 直接透传 Input.Indexes）
	if indexes[0].Name != "idx_b" || indexes[2].Name != "user_order_pkey" {
		t.Errorf("渲染改动了调用方切片顺序: %v", indexes)
	}
}

// TestBuildIndexCommentBlock_Format 验证渲染格式：主键行不显示方言内部物理索引名
// （渲染端只依据 Primary 标记判定，不依赖索引名的命名形态——PG 的 xxx_pkey 与 SQLite 风格的
// sqlite_autoindex_* 均被隐藏；后者实践中由 zcdb 合成为 PRIMARY，此处按单元输入锁定该规则）、
// 多列按定义顺序以逗号加空格连接、非主键索引名原样呈现、表达式列占位符 #expr 透传；
// 索引名与列文本中的换行净化为空格，防止注释行断裂。
// 排序键为净化前的原始索引名（真实索引名不含换行，此处 "idx\nnewline" 因 '\n' 的字节序小于 '_' 而排在前面）。
func TestBuildIndexCommentBlock_Format(t *testing.T) {
	got := buildIndexCommentBlock([]IndexInfo{
		{Name: "user_order_pkey", Columns: []string{"id"}, Unique: true, Primary: true},
		{Name: "sqlite_autoindex_probe_1", Columns: []string{"tenant_id"}, Unique: true, Primary: true},
		{Name: "uk_multi", Columns: []string{"user_id", "status"}, Unique: true},
		{Name: "idx_expr", Columns: []string{"#expr"}},
		{Name: "idx\nnewline", Columns: []string{"a\nb"}},
	})
	want := []string{
		// 两个主键行（单元输入刻意同时给两种方言命名形态）之间仍按索引名字典序稳定排列
		"//   - PRIMARY KEY (tenant_id)",
		"//   - PRIMARY KEY (id)",
		"//   - UNIQUE KEY uk_multi (user_id, status)",
		"//   - KEY idx newline (a b)",
		"//   - KEY idx_expr (#expr)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("索引块渲染错误\ngot:  %q\nwant: %q", got, want)
	}
	joined := strings.Join(got, "\n")
	assertNotContains(t, joined, "user_order_pkey", "主键行不应显示 PG 的物理索引名")
	assertNotContains(t, joined, "sqlite_autoindex_probe_1", "主键行不应显示 SQLite 风格的自动索引名")
}

// TestBuildIndexCommentBlock_Empty 验证无索引时整块省略：nil 与空切片均返回空结果，
// 供 buildStructDocComment 只渲染首行（数据驱动，无数据自然省略）。
func TestBuildIndexCommentBlock_Empty(t *testing.T) {
	if got := buildIndexCommentBlock(nil); len(got) != 0 {
		t.Errorf("nil 索引应返回空结果，实际: %q", got)
	}
	if got := buildIndexCommentBlock([]IndexInfo{}); len(got) != 0 {
		t.Errorf("空索引切片应返回空结果，实际: %q", got)
	}
}

// ==================== doc 注释组装（buildStructDocComment） ====================

// TestBuildStructDocComment 验证注释组装规则：首行为既有 comment，索引块前插空注释行与「索引:」标题；
// comment 与索引均为空时不生成注释；仅有索引（comment 为空）时只渲染索引块。
func TestBuildStructDocComment(t *testing.T) {
	indexes := []IndexInfo{{Name: "user_order_pkey", Columns: []string{"id"}, Unique: true, Primary: true}}
	cases := []struct {
		name    string
		comment string
		indexes []IndexInfo
		want    string
	}{
		{"两者皆空不生成注释", "", nil, ""},
		{"仅索引块", "", indexes, "//\n// 索引:\n//   - PRIMARY KEY (id)\n"},
		{"首行加索引块", "T 表", indexes, "// T 表\n//\n// 索引:\n//   - PRIMARY KEY (id)\n"},
		{"仅首行", "T 表", nil, "// T 表\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildStructDocComment(tc.comment, tc.indexes); got != tc.want {
				t.Errorf("buildStructDocComment() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSanitizeCommentLine 验证换行净化：LF、CRLF、CR 均替换为单个空格（CRLF 不被拆成两个空格），
// 无换行的文本原样返回；连续两个单引号/反引号之间插入零宽空格 U+200B（三连及以上逐对插入，
// 结果中不再残留任何相邻引号对）。
func TestSanitizeCommentLine(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"LF", "a\nb", "a b"},
		{"CRLF 只替换为一个空格", "a\r\nb", "a b"},
		{"CR", "a\rb", "a b"},
		{"无换行原样", "正常 文本", "正常 文本"},
		{"空串", "", ""},
		{"单个单引号原样", "it's", "it's"},
		{"连续两个单引号", "默认''", "默认'\u200b'"},
		{"连续三个单引号", "'''", "'\u200b'\u200b'"},
		{"连续两个反引号", "``x``", "`\u200b`x`\u200b`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeCommentLine(tc.in); got != tc.want {
				t.Errorf("sanitizeCommentLine(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestBuildStruct_TableCommentNewlineRegression 回归锁死：TableComment 含换行/回车时
// doc 注释被净化为单行，不再生成裸行（裸行会让落盘语法自校验报错且根因难定位）。
func TestBuildStruct_TableCommentNewlineRegression(t *testing.T) {
	cols := []Column{{Name: "id", StructFieldInfo: StructFieldInfo{Name: "ID", Type: "int64"}}}
	got := buildStruct("TEntity", cols, false, "订单表\n第二行\r\n第三行", "db", nil, DialectMysql)
	if !strings.HasPrefix(got, "// 订单表 第二行 第三行\ntype TEntity struct {") {
		t.Errorf("TableComment 换行应净化为空格并保持单行注释:\n%s", got)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "", "package model\n"+got, parser.AllErrors); err != nil {
		t.Errorf("净化后的产物应可解析: %v\n%s", err, got)
	}
}

// TestBuildStruct_DocCommentQuotesSurviveGofmt 回归锁死：表注释、索引名与索引列文本中的连续单引号/反引号
// 经 gofmt（go/format 对声明级 doc 注释做智能引号规范化）后不得被改写为弯引号 ” / “；
// 断言 gofmt 前后 doc 注释逐字节一致，且去掉零宽空格后仍是原文。
func TestBuildStruct_DocCommentQuotesSurviveGofmt(t *testing.T) {
	cols := []Column{{Name: "id", StructFieldInfo: StructFieldInfo{Name: "ID", Type: "int64"}}}
	indexes := []IndexInfo{{Name: "idx_''a", Columns: []string{"lower(''x'')"}}}
	got := buildStruct("TEntity", cols, false, "默认值为'' 或 ``x``", "db", indexes, DialectMysql)
	formatted, err := format.Source([]byte("package model\n\n" + got + "\n"))
	if err != nil {
		t.Fatalf("产物无法通过 gofmt: %v\n%s", err, got)
	}
	out := string(formatted)
	assertNotContains(t, out, "”", "doc 注释不应出现右弯引号")
	assertNotContains(t, out, "“", "doc 注释不应出现左弯引号")
	plain := strings.ReplaceAll(out, "\u200b", "")
	assertContainsAll(t, plain, []string{
		"// 默认值为'' 或 ``x``\n",
		"//   - KEY idx_''a (lower(''x''))\n",
	}, "去掉零宽空格后应还原原文")
}

// TestBuildStruct_CompositePrimaryKey 验证联合主键：多列均生成 primary_key:"true"
// （主键在 DDL 中是表级约束而非列内联属性，故不并入 ddl 片段，仅由该 tag 与索引块呈现）。
func TestBuildStruct_CompositePrimaryKey(t *testing.T) {
	cols := []Column{
		{Name: "user_id", Type: "bigint", Nullable: boolPtr(false), PrimaryKey: true, StructFieldInfo: StructFieldInfo{Name: "UserID", Type: "int64"}},
		{Name: "role_id", Type: "bigint", Nullable: boolPtr(false), PrimaryKey: true, StructFieldInfo: StructFieldInfo{Name: "RoleID", Type: "int64"}},
		{Name: "granted_at", Type: "datetime", Nullable: boolPtr(false), StructFieldInfo: StructFieldInfo{Name: "GrantedAt", Type: "time.Time"}},
	}
	got := buildStruct("UserRoleEntity", cols, false, "", "db", nil, DialectMysql)
	if n := strings.Count(got, `primary_key:"true"`); n != 2 {
		t.Errorf("联合主键应标记两列，实际标记 %d 处:\n%s", n, got)
	}
	if strings.Contains(got, "granted_at\" primary_key") {
		t.Errorf("非主键列不应带 primary_key tag:\n%s", got)
	}
	// 主键标记位于 ddl 之前（tag 顺序 json → db → primary_key → ddl → description）
	assertContains(t, got, "`db:\"user_id\" primary_key:\"true\" ddl:\"bigint NOT NULL\"`", "主键列的 tag 顺序")
	// ddl 片段不含 PRIMARY KEY 约束文本（表级信息由 primary_key tag 与索引块承载）
	assertNotContains(t, got, "ddl:\"bigint NOT NULL PRIMARY KEY", "ddl 片段不应内联主键约束")
}

// TestBuildStruct_EmptyColumnsWithIndexes 覆盖「空列 + 非空索引」组合：
// 结构体为空但索引块照常渲染（数据驱动，两者各自独立），且产物可被 go/parser 解析。
func TestBuildStruct_EmptyColumnsWithIndexes(t *testing.T) {
	indexes := []IndexInfo{{Name: "PRIMARY", Columns: []string{"id"}, Unique: true, Primary: true}}
	got := buildStruct("EmptyEntity", nil, false, "空表", "db", indexes, DialectMysql)
	want := "// 空表\n//\n// 索引:\n//   - PRIMARY KEY (id)\ntype EmptyEntity struct {\n}"
	if got != want {
		t.Errorf("空列 + 非空索引的产物错误\ngot:  %q\nwant: %q", got, want)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "", "package model\n"+got, parser.AllErrors); err != nil {
		t.Errorf("产物应可解析: %v\n%s", err, got)
	}
}

// TestBuildIndexCommentBlock_SymbolOnlyName 覆盖纯符号索引名（如 MySQL 函数索引的内部名、用户自造的符号名）：
// 不校验列名/索引名合法性，原样呈现（索引块是提示性元数据，严格校验会误报表达式索引），
// 且符号文本不会破坏注释行结构（产物仍可解析）。
func TestBuildIndexCommentBlock_SymbolOnlyName(t *testing.T) {
	got := buildIndexCommentBlock([]IndexInfo{
		{Name: "-|-", Columns: []string{"a"}},
		{Name: "#expr_idx", Columns: []string{"#expr"}, Unique: true},
	})
	want := []string{
		"//   - UNIQUE KEY #expr_idx (#expr)",
		"//   - KEY -|- (a)",
	}
	if len(got) != len(want) {
		t.Fatalf("索引块行数错误\ngot:  %q\nwant: %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("索引块第 %d 行错误\ngot:  %q\nwant: %q", i+1, got[i], want[i])
		}
	}
	structCode := buildStruct("TEntity", []Column{{Name: "a", Type: "text", StructFieldInfo: StructFieldInfo{Name: "A", Type: "string"}}}, false, "T 表", "db", []IndexInfo{{Name: "-|-", Columns: []string{"a"}}}, DialectMysql)
	if _, err := parser.ParseFile(token.NewFileSet(), "", "package model\n"+structCode, parser.AllErrors); err != nil {
		t.Errorf("含符号索引名的产物应可解析: %v\n%s", err, structCode)
	}
}

// fuzzExtraFragmentExpectations 是独立于 ddLExtraParts 的字面量期望：满足白名单的 EXTRA
// 必须按固定顺序与固定大小写输出，精度仅保留纯数字，未命中白名单的标记不得出现。
func fuzzExtraFragmentExpectations() map[string]string {
	return map[string]string{
		"":                                 "",
		"auto_increment":                   "AUTO_INCREMENT",
		"AUTO_INCREMENT DEFAULT_GENERATED": "AUTO_INCREMENT",
		"on update CURRENT_TIMESTAMP(3)":   "ON UPDATE CURRENT_TIMESTAMP(3)",
		"on update CURRENT_TIMESTAMP(x)":   "ON UPDATE CURRENT_TIMESTAMP",
		"virtual generated":                "VIRTUAL GENERATED",
		"stored generated":                 "STORED GENERATED",
		"auto_increment virtual generated stored generated": "AUTO_INCREMENT VIRTUAL GENERATED STORED GENERATED",
		"on update current_timestamp default_generated":     "ON UPDATE CURRENT_TIMESTAMP",
		"default_generated": "",
	}
}

// FuzzAssembleDDLFragment 校验类 DDL 片段与 tag 净化：
// 独立参考模型推导 NULL/NOT NULL、DEFAULT（空串为 ”）与 EXTRA 白名单/顺序/精度，
// 并按 dialectIdx 覆盖三方言（mysql 走 DOC-12 的 DEFAULT NULL 归一化）；
// EXTRA 另用独立字面量期望表锚定白名单语义；再经 buildStruct + go/parser +
// reflect.StructTag 验证 tag 值完整还原（含反引号时使用解释型字符串字面量）。
// 普通 go test 只运行种子；探索命令：
//
//	go test ./zcmodel -run '^$' -fuzz '^FuzzAssembleDDLFragment$' -fuzztime=30s
func FuzzAssembleDDLFragment(f *testing.F) {
	type seed struct {
		colType     string
		defaultText string
		extra       string
		comment     string
		nullableIdx uint8
		defaultSet  bool
	}
	seeds := []seed{
		{"text", "", "", "", 0, false},
		{"varchar(255)", "", "", "用户名", 2, false},
		{"enum('pending','paid')", "", "auto_increment", "", 1, false},
		{"decimal(10,2)", "0.00", "", "", 2, true},
		{"datetime", "", "on update CURRENT_TIMESTAMP(3)", "", 0, false},
		{"int", "", "auto_increment DEFAULT_GENERATED virtual generated", "", 2, false},
		{"text", "", "", "a`b\nc\"d\\e", 0, false},
		{"text", "", "", "", 1, false},
		{"text", "", "", "", 2, false},
		{"int", "", "", "", 1, false},
		{"longblob", "", "", "", 1, false},
		{"int", "", "STORED GENERATED", "", 1, false},
	}
	// 每个种子跑三种方言：dialectIdx%3 == 0 为 mysql（DOC-12 归一化只在该方言生效）
	for _, s := range seeds {
		for d := uint8(0); d < 3; d++ {
			f.Add(s.colType, s.defaultText, s.extra, s.comment, s.nullableIdx, s.defaultSet, d)
		}
	}
	extraRefs := fuzzExtraFragmentExpectations()
	for extra := range extraRefs {
		f.Add("text", "", extra, "", uint8(0), false, uint8(0))
	}

	f.Fuzz(func(t *testing.T, colType, defaultText, extra, comment string, nullableIdx uint8, defaultSet bool, dialectIdx uint8) {
		dialect := []Dialect{DialectMysql, DialectPostgres, DialectSqlite}[dialectIdx%3]
		if len(colType) > 1<<10 || len(defaultText) > 1<<10 || len(extra) > 1<<10 || len(comment) > 1<<10 {
			return
		}
		var nullable *bool
		switch nullableIdx % 3 {
		case 1:
			value := true
			nullable = &value
		case 2:
			value := false
			nullable = &value
		}
		var defaultPtr *string
		if defaultSet {
			value := defaultText
			defaultPtr = &value
		}
		column := Column{
			Name:            "col",
			Type:            colType,
			Comment:         comment,
			Nullable:        nullable,
			Default:         defaultPtr,
			Extra:           extra,
			StructFieldInfo: StructFieldInfo{Name: "F", Type: "string"},
		}

		got := assembleDDLFragment(column, dialect)
		if wantExtra, ok := extraRefs[extra]; ok {
			wantFragment := strings.TrimSpace("v " + wantExtra)
			if refGot := assembleDDLFragment(Column{Type: "v", Extra: extra}, dialect); refGot != wantFragment {
				t.Fatalf("extra=%q: assembleDDLFragment=%q, want %q", extra, refGot, wantFragment)
			}
		}
		if want := fuzzExpectedDDLFragment(column, dialect); got != want {
			t.Fatalf("type=%q nullable=%v default=%v extra=%q\ngot:  %q\nwant: %q", colType, nullable, defaultSet, extra, got, want)
		}
		if again := assembleDDLFragment(column, dialect); again != got {
			t.Fatalf("assembleDDLFragment not deterministic: %q -> %q", got, again)
		}

		source := "package model\n" + buildStruct("TEntity", []Column{column}, false, "", "db", nil, dialect)
		file, err := parser.ParseFile(token.NewFileSet(), "", source, parser.AllErrors)
		if err != nil {
			t.Fatalf("generated struct syntax error: %v\n%s", err, source)
		}
		tag := reflect.StructTag(fieldTagOf(file, "F"))
		// buildStruct 仅在 Column.Type 非空时输出 ddl tag；Type 为空属手工构造边界。
		if colType != "" {
			if value, ok := tag.Lookup("ddl"); !ok || value != got {
				t.Fatalf("ddl tag round-trip: got (%q,%v), want %q\nfragment=%q", value, ok, got, got)
			}
		}
		if comment != "" {
			if value, ok := tag.Lookup("description"); !ok || value != comment {
				t.Fatalf("description tag round-trip: got (%q,%v), want %q", value, ok, comment)
			}
		}
	})
}

// fuzzExpectedDDLFragment 独立实现 assembleDDLFragment 的文档规则，
// 含 DOC-12 的 MySQL 归一化：可空、无默认值、非 TEXT/BLOB 族、非生成列时输出 DEFAULT NULL 取代 NULL。
func fuzzExpectedDDLFragment(col Column, dialect Dialect) string {
	parts := []string{col.Type}
	normalized := false
	if dialect == DialectMysql && col.Default == nil && col.Nullable != nil && *col.Nullable {
		base := strings.ToLower(strings.TrimSpace(col.Type))
		if i := strings.IndexByte(base, '('); i >= 0 {
			base = base[:i]
		}
		textBlob := false
		for _, name := range []string{"tinytext", "text", "mediumtext", "longtext", "tinyblob", "blob", "mediumblob", "longblob"} {
			if base == name {
				textBlob = true
				break
			}
		}
		lowerExtra := strings.ToLower(col.Extra)
		generated := strings.Contains(lowerExtra, "virtual generated") || strings.Contains(lowerExtra, "stored generated")
		normalized = !textBlob && !generated
	}
	if normalized {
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
			value := *col.Default
			if value == "" {
				value = "''"
			}
			parts = append(parts, "DEFAULT "+value)
		}
	}
	parts = append(parts, fuzzExpectedDDLExtra(col.Extra)...)
	return strings.Join(parts, " ")
}

func fuzzExpectedDDLExtra(extra string) []string {
	if extra == "" {
		return nil
	}
	lower := strings.ToLower(extra)
	order := []struct {
		marker    string
		output    string
		precision bool
	}{
		{"auto_increment", "AUTO_INCREMENT", false},
		{"on update current_timestamp", "ON UPDATE CURRENT_TIMESTAMP", true},
		{"virtual generated", "VIRTUAL GENERATED", false},
		{"stored generated", "STORED GENERATED", false},
	}
	var parts []string
	for _, item := range order {
		idx := strings.Index(lower, item.marker)
		if idx < 0 {
			continue
		}
		out := item.output
		if item.precision {
			rest := lower[idx+len(item.marker):]
			if strings.HasPrefix(rest, "(") {
				if end := strings.IndexByte(rest, ')'); end >= 2 {
					digits := rest[1:end]
					allDigits := true
					for _, r := range digits {
						if r < '0' || r > '9' {
							allDigits = false
							break
						}
					}
					if allDigits {
						out += rest[:end+1]
					}
				}
			}
		}
		parts = append(parts, out)
	}
	return parts
}

// TestBuildToDOMethod_PointerFields 验证指针字段的 ToDO 生成：
// 非 nil 时解引用赋值（DO 的 any 不能承载指针），nil 时把 DO 字段置 nil（zcdb 单条写路径跳过该列）。
func TestBuildToDOMethod_PointerFields(t *testing.T) {
	columns := []Column{
		{StructFieldInfo: StructFieldInfo{Name: "Name", Type: "*string"}},
		{StructFieldInfo: StructFieldInfo{Name: "CreatedAt", Type: "*time.Time"}},
	}
	got := buildToDOMethod("UserEntity", "UserDO", columns, nil)
	want := []string{
		"func (e *UserEntity) ToDO(userDO ...*UserDO) *UserDO {",
		"if e.Name != nil {",
		"d.Name = *e.Name",
		"d.Name = nil",
		"if e.CreatedAt != nil {",
		"d.CreatedAt = *e.CreatedAt",
		"d.CreatedAt = nil",
		"return d",
	}
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("buildToDOMethod 指针字段输出缺少: %s\n输出:\n%s", s, got)
		}
	}
}
