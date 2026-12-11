package zcdb

import (
	"errors"
	"reflect"
	"testing"
)

// ==================== parseStruct 测试 ====================

// TestParseStruct_BasicStruct 验证基本结构体解析。
func TestParseStruct_BasicStruct(t *testing.T) {
	type User struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
		Age  int
	}

	info := parseStruct(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(info.Fields))
	}

	expected := []struct {
		column string
		index  []int
	}{
		{"id", []int{0}},
		{"name", []int{1}},
		{"age", []int{2}}, // 无标签自动转 snake_case
	}

	for i, e := range expected {
		if info.Fields[i].Column != e.column {
			t.Errorf("field %d: expected column %q, got %q", i, e.column, info.Fields[i].Column)
		}
		if !reflect.DeepEqual(info.Fields[i].Index, e.index) {
			t.Errorf("field %d: expected index %v, got %v", i, e.index, info.Fields[i].Index)
		}
	}
}

// TestParseStruct_DbTagSkip 验证 db:"-" 跳过字段。
func TestParseStruct_DbTagSkip(t *testing.T) {
	type User struct {
		ID     int    `db:"id"`
		Secret string `db:"-"`
		Name   string `db:"name"`
	}

	info := parseStruct(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 2 {
		t.Fatalf("expected 2 fields (secret skipped), got %d", len(info.Fields))
	}
	for _, f := range info.Fields {
		if f.Column == "secret" {
			t.Error("field 'secret' should be skipped")
		}
	}
}

// TestParseStruct_AnonymousDbTagSkip 验证匿名嵌入字段自身的 db:"-" 会跳过整棵子树：
// 值嵌入、指针嵌入和嵌套嵌入都不得把子字段带入映射，扫描与插入共用同一结果。
func TestParseStruct_AnonymousDbTagSkip(t *testing.T) {
	t.Run("value_embed", func(t *testing.T) {
		type SecretValue struct {
			Secret string `db:"secret"`
		}
		type User struct {
			SecretValue `db:"-"`
			Name        string `db:"name"`
		}
		typ := reflect.TypeOf(User{})
		info := parseStruct(typ, "")
		if len(info.Fields) != 1 || info.Fields[0].Column != "name" {
			t.Fatalf("db:\"-\" 值嵌入应只保留 name，实际 %+v", info.Fields)
		}
		if _, ok := getScanFieldInfo(typ, "").columnIndex["secret"]; ok {
			t.Fatal("扫描映射不应包含被排除的值嵌入字段 secret")
		}
		cols, rows, err := extractInsertData(User{SecretValue: SecretValue{Secret: "s"}, Name: "n"}, "")
		if err != nil {
			t.Fatalf("extractInsertData error: %v", err)
		}
		if !reflect.DeepEqual(cols, []string{"name"}) || !reflect.DeepEqual(rows, [][]any{{"n"}}) {
			t.Fatalf("插入提取不应包含 secret，实际 cols=%v rows=%v", cols, rows)
		}
	})

	t.Run("pointer_embed", func(t *testing.T) {
		type SecretPtr struct {
			Secret string `db:"secret"`
		}
		type User struct {
			*SecretPtr `db:"-"`
			Name       string `db:"name"`
		}
		typ := reflect.TypeOf(User{})
		info := parseStruct(typ, "")
		if len(info.Fields) != 1 || info.Fields[0].Column != "name" {
			t.Fatalf("db:\"-\" 指针嵌入应只保留 name，实际 %+v", info.Fields)
		}
		if _, ok := getScanFieldInfo(typ, "").columnIndex["secret"]; ok {
			t.Fatal("扫描映射不应包含被排除的指针嵌入字段 secret")
		}
		cols, rows, err := extractInsertData(User{SecretPtr: &SecretPtr{Secret: "s"}, Name: "n"}, "")
		if err != nil {
			t.Fatalf("extractInsertData error: %v", err)
		}
		if !reflect.DeepEqual(cols, []string{"name"}) || !reflect.DeepEqual(rows, [][]any{{"n"}}) {
			t.Fatalf("插入提取不应包含 secret，实际 cols=%v rows=%v", cols, rows)
		}
	})

	t.Run("nested_embed", func(t *testing.T) {
		type HiddenBase struct {
			Secret string `db:"secret"`
		}
		type Middle struct {
			HiddenBase `db:"-"`
			Visible    string `db:"visible"`
		}
		type User struct {
			Middle
			Name string `db:"name"`
		}
		info := parseStruct(reflect.TypeOf(User{}), "")
		got := make(map[string][]int, len(info.Fields))
		for _, f := range info.Fields {
			got[f.Column] = f.Index
		}
		if _, ok := got["secret"]; ok {
			t.Fatalf("嵌套 db:\"-\" 应跳过整棵子树，实际映射 %v", got)
		}
		if _, ok := got["visible"]; !ok {
			t.Fatalf("同层正常嵌入字段 visible 应保留，实际 %v", got)
		}
		if _, ok := got["name"]; !ok {
			t.Fatalf("外层字段 name 应保留，实际 %v", got)
		}
	})
}

// TestParseStruct_AnonymousNormalExpansion 作为 db:"-" 修复的正向对照：
// 未排除的值嵌入与指针嵌入仍必须正常展开。
func TestParseStruct_AnonymousNormalExpansion(t *testing.T) {
	t.Run("value_embed", func(t *testing.T) {
		type Base struct {
			ID int `db:"id"`
		}
		type User struct {
			Base
			Name string `db:"name"`
		}
		info := parseStruct(reflect.TypeOf(User{}), "")
		want := map[string][]int{"id": {0, 0}, "name": {1}}
		if len(info.Fields) != len(want) {
			t.Fatalf("expected %d fields, got %d: %+v", len(want), len(info.Fields), info.Fields)
		}
		for _, f := range info.Fields {
			if exp, ok := want[f.Column]; !ok || !reflect.DeepEqual(f.Index, exp) {
				t.Fatalf("column %q: want %v, got %v（全部字段: %+v）", f.Column, exp, f.Index, info.Fields)
			}
		}
	})

	t.Run("pointer_embed", func(t *testing.T) {
		type BasePtr struct {
			ID int `db:"id"`
		}
		type User struct {
			*BasePtr
			Name string `db:"name"`
		}
		info := parseStruct(reflect.TypeOf(User{}), "")
		want := map[string][]int{"id": {0, 0}, "name": {1}}
		if len(info.Fields) != len(want) {
			t.Fatalf("expected %d fields, got %d: %+v", len(want), len(info.Fields), info.Fields)
		}
		for _, f := range info.Fields {
			if exp, ok := want[f.Column]; !ok || !reflect.DeepEqual(f.Index, exp) {
				t.Fatalf("column %q: want %v, got %v（全部字段: %+v）", f.Column, exp, f.Index, info.Fields)
			}
		}
	})
}

// TestParseStruct_UnexportedFields 验证未导出字段被跳过。
func TestParseStruct_UnexportedFields(t *testing.T) {
	type User struct {
		ID   int    `db:"id"`
		name string `db:"name"` // 未导出
		Age  int    `db:"age"`
	}

	info := parseStruct(reflect.TypeOf(User{}), "")
	if len(info.Fields) != 2 {
		t.Fatalf("expected 2 fields (unexported skipped), got %d", len(info.Fields))
	}
}

// TestParseStruct_PointerType 验证指针类型自动解引用。
func TestParseStruct_PointerType(t *testing.T) {
	type User struct {
		ID int `db:"id"`
	}

	info := parseStruct(reflect.TypeOf(&User{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil for pointer type")
	}
	if len(info.Fields) != 1 || info.Fields[0].Column != "id" {
		t.Error("pointer type should be dereferenced")
	}
}

// TestParseStruct_NonStruct 验证非结构体返回 nil。
func TestParseStruct_NonStruct(t *testing.T) {
	if info := parseStruct(reflect.TypeOf(123), ""); info != nil {
		t.Error("expected nil for int type")
	}
	if info := parseStruct(reflect.TypeOf("hello"), ""); info != nil {
		t.Error("expected nil for string type")
	}
	if info := parseStruct(reflect.TypeOf([]int{}), ""); info != nil {
		t.Error("expected nil for slice type")
	}
}

// TestParseStruct_EmbeddedStruct 验证嵌入结构体字段展开。
func TestParseStruct_EmbeddedStruct(t *testing.T) {
	type Base struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	type User struct {
		Base
		Age int `db:"age"`
	}

	info := parseStruct(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 3 {
		t.Fatalf("expected 3 fields (embedded expanded), got %d", len(info.Fields))
	}

	expected := map[string][]int{
		"id":   {0, 0},
		"name": {0, 1},
		"age":  {1},
	}

	for _, f := range info.Fields {
		exp, ok := expected[f.Column]
		if !ok {
			t.Errorf("unexpected column %q", f.Column)
			continue
		}
		if !reflect.DeepEqual(f.Index, exp) {
			t.Errorf("column %q: expected index %v, got %v", f.Column, exp, f.Index)
		}
	}
}

// TestParseStruct_NestedEmbed 验证多层嵌入结构体。
func TestParseStruct_NestedEmbed(t *testing.T) {
	type L1 struct {
		A int `db:"a"`
	}
	type L2 struct {
		L1
		B int `db:"b"`
	}
	type L3 struct {
		L2
		C int `db:"c"`
	}

	info := parseStruct(reflect.TypeOf(L3{}), "")
	if len(info.Fields) != 3 {
		t.Fatalf("expected 3 fields, got %d", len(info.Fields))
	}

	expected := map[string][]int{
		"a": {0, 0, 0},
		"b": {0, 1},
		"c": {1},
	}

	for _, f := range info.Fields {
		exp := expected[f.Column]
		if !reflect.DeepEqual(f.Index, exp) {
			t.Errorf("column %q: expected index %v, got %v", f.Column, exp, f.Index)
		}
	}
}

// TestParseStruct_CacheHit 验证缓存命中。
func TestParseStruct_CacheHit(t *testing.T) {
	type User struct {
		ID int `db:"id"`
	}

	info1 := parseStruct(reflect.TypeOf(User{}), "")
	info2 := parseStruct(reflect.TypeOf(User{}), "")
	if info1 == nil {
		t.Fatal("parseStruct returned nil")
	}
	// 指针相等只是缓存命中的必要条件：两次都返回 nil 时原断言同样成立，
	// 因此必须同时锁定缓存内容，否则解析退化也恒绿。
	if len(info1.Fields) != 1 || info1.Fields[0].Column != "id" {
		t.Fatalf("缓存内容异常: %+v", info1.Fields)
	}
	if info1 != info2 {
		t.Error("expected cache hit, got different pointers")
	}
}

// TestParseStruct_EmbeddedPtrStruct 验证嵌入指针结构体（*struct 匿名嵌入）字段展开。
// 回归背景：修复前嵌入条件限制为值类型结构体，*Base 不会被展开，
// 而是被当作普通字段（列名变为 base）；本用例锁死嵌入指针展开。
func TestParseStruct_EmbeddedPtrStruct(t *testing.T) {
	type Base struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	type User struct {
		*Base
		Age int `db:"age"`
	}

	info := parseStruct(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 3 {
		t.Fatalf("expected 3 fields (embedded ptr expanded), got %d: %+v", len(info.Fields), info.Fields)
	}

	expected := map[string][]int{
		"id":   {0, 0},
		"name": {0, 1},
		"age":  {1},
	}
	for _, f := range info.Fields {
		exp, ok := expected[f.Column]
		if !ok {
			t.Errorf("unexpected column %q", f.Column)
			continue
		}
		if !reflect.DeepEqual(f.Index, exp) {
			t.Errorf("column %q: expected index %v, got %v", f.Column, exp, f.Index)
		}
	}
}

// TestParseStruct_EmbeddedShadowOuterWins 验证同名列的嵌入展开为「外层优先」：
// 外层字段遮蔽嵌入层同名字段，与声明顺序无关（同深度冲突的取舍见
// TestParseStruct_EmbeddedSameDepthFirstDeclared）。
func TestParseStruct_EmbeddedShadowOuterWins(t *testing.T) {
	type Base struct {
		Name string `db:"name"`
	}
	// 外层字段声明在前
	type OuterFirst struct {
		Name string `db:"name"`
		Base
	}
	// 嵌入字段声明在前
	type EmbedFirst struct {
		Base
		Name string `db:"name"`
	}

	for _, tc := range []struct {
		name string
		typ  reflect.Type
		want []int
	}{
		{"外层在前", reflect.TypeOf(OuterFirst{}), []int{0}},
		{"嵌入在前", reflect.TypeOf(EmbedFirst{}), []int{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := parseStruct(tc.typ, "")
			if info == nil {
				t.Fatal("parseStruct returned nil")
			}
			if len(info.Fields) != 1 {
				t.Fatalf("expected 1 field (deduped), got %d: %+v", len(info.Fields), info.Fields)
			}
			if info.Fields[0].Column != "name" {
				t.Errorf("expected column name, got %q", info.Fields[0].Column)
			}
			if !reflect.DeepEqual(info.Fields[0].Index, tc.want) {
				t.Errorf("expected index %v, got %v", tc.want, info.Fields[0].Index)
			}
		})
	}
}

// TestParseStruct_EmbeddedSameDepthFirstDeclared 验证同深度两个匿名嵌入结构体存在同名列时，
// 取声明顺序靠前的字段（与 encoding/json 的冲突丢弃语义不同，文档已按此收窄）。
func TestParseStruct_EmbeddedSameDepthFirstDeclared(t *testing.T) {
	type A struct {
		Name string `db:"name"`
	}
	type B struct {
		Name string `db:"name"`
	}
	type C struct {
		A
		B
	}

	info := parseStruct(reflect.TypeOf(C{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 1 {
		t.Fatalf("expected 1 deduped field, got %d: %+v", len(info.Fields), info.Fields)
	}
	if info.Fields[0].Column != "name" || !reflect.DeepEqual(info.Fields[0].Index, []int{0, 0}) {
		t.Errorf("同深度冲突应取先声明的 A.Name（index [0 0]），got %+v", info.Fields[0])
	}
}

// TestParseStruct_RecursiveEmbedSelf 锁死：自引用嵌入结构体（type E struct{ *E }）
// 展开终止而非无限循环，且普通字段仍可映射。
func TestParseStruct_RecursiveEmbedSelf(t *testing.T) {
	// 类型名须大写（导出）：未导出的匿名嵌入字段会被 IsExported 直接跳过，
	// 无法触发嵌入展开路径，也就无法锁死防环逻辑
	type RecSelf struct {
		*RecSelf
		Name string `db:"name"`
	}

	info := parseStruct(reflect.TypeOf(RecSelf{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 1 {
		t.Fatalf("expected 1 field (recursive embed skipped, name kept), got %d: %+v", len(info.Fields), info.Fields)
	}
	if info.Fields[0].Column != "name" || !reflect.DeepEqual(info.Fields[0].Index, []int{1}) {
		t.Errorf("expected name@[1], got %s@%v", info.Fields[0].Column, info.Fields[0].Index)
	}
}

// 互引用嵌入对抗类型（须声明在包级：函数内局部类型不支持前向引用；
// 类型名须大写导出，否则匿名嵌入字段被 IsExported 跳过、无法触发防环）
type RecEmbedA struct{ *RecEmbedB }
type RecEmbedB struct {
	*RecEmbedA
	X int `db:"x"`
}

// TestParseStruct_RecursiveEmbedMutual 锁死：互引用嵌入结构体（type A struct{ *B } /
// type B struct{ *A }）展开终止，且非递归字段仍可映射。
func TestParseStruct_RecursiveEmbedMutual(t *testing.T) {
	info := parseStruct(reflect.TypeOf(RecEmbedA{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 1 {
		t.Fatalf("expected 1 field (recursive embed skipped, x kept), got %d: %+v", len(info.Fields), info.Fields)
	}
	if info.Fields[0].Column != "x" || !reflect.DeepEqual(info.Fields[0].Index, []int{0, 1}) {
		t.Errorf("expected x@[0 1], got %s@%v", info.Fields[0].Column, info.Fields[0].Index)
	}
}

// TestParseStruct_DiamondEmbed 锁死：菱形嵌入（同一类型经两个兄弟路径嵌入）不因
// visited 去重而改变「外层优先」结果——最先（最浅）路径的字段仍生效。
func TestParseStruct_DiamondEmbed(t *testing.T) {
	// 类型名须大写导出：否则匿名嵌入字段被 IsExported 跳过、无法触发展开路径
	type RecD struct {
		Y int `db:"y"`
	}
	type RecB struct{ RecD }
	type RecC struct{ RecD }
	type RecA struct {
		RecB
		RecC
	}

	info := parseStruct(reflect.TypeOf(RecA{}), "")
	if info == nil {
		t.Fatal("parseStruct returned nil")
	}
	if len(info.Fields) != 1 {
		t.Fatalf("expected 1 field (y deduped), got %d: %+v", len(info.Fields), info.Fields)
	}
	if !reflect.DeepEqual(info.Fields[0].Index, []int{0, 0, 0}) {
		t.Errorf("expected y@[0 0 0] (via recB), got %v", info.Fields[0].Index)
	}
}

// ==================== extractInsertData 测试 ====================

// TestExtractInsertData_SingleStruct 验证单个结构体。
func TestExtractInsertData_SingleStruct(t *testing.T) {
	type User struct {
		Name string `db:"name"`
		Age  int    `db:"age"`
	}

	cols, rows, err := extractInsertData(User{Name: "alice", Age: 25}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 2 || len(rows) != 1 || len(rows[0]) != 2 {
		t.Fatalf("unexpected result: cols=%v, rows=%v", cols, rows)
	}
}

// TestExtractInsertData_StructPointer 验证结构体指针。
func TestExtractInsertData_StructPointer(t *testing.T) {
	type User struct {
		Name string `db:"name"`
	}

	cols, rows, err := extractInsertData(&User{Name: "alice"}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 1 || rows[0][0] != "alice" {
		t.Errorf("unexpected result: cols=%v, rows=%v", cols, rows)
	}
}

// TestExtractInsertData_Slice 验证结构体切片。
func TestExtractInsertData_Slice(t *testing.T) {
	type User struct {
		Name string `db:"name"`
	}

	cols, rows, err := extractInsertData([]User{{Name: "alice"}, {Name: "bob"}}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 1 || len(rows) != 2 {
		t.Fatalf("unexpected result: cols=%v, rows=%v", cols, rows)
	}
	if rows[0][0] != "alice" || rows[1][0] != "bob" {
		t.Errorf("unexpected row values")
	}
}

// TestExtractInsertData_PointerSlice 验证指针切片。
func TestExtractInsertData_PointerSlice(t *testing.T) {
	type User struct {
		Name string `db:"name"`
	}

	u1, u2 := &User{Name: "alice"}, &User{Name: "bob"}
	_, rows, err := extractInsertData([]*User{u1, u2}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 2 || rows[0][0] != "alice" || rows[1][0] != "bob" {
		t.Errorf("unexpected result")
	}
}

// TestExtractInsertData_NilInterfaceField 验证 nil interface 字段被跳过。
func TestExtractInsertData_NilInterfaceField(t *testing.T) {
	type User struct {
		Name  string `db:"name"`
		Extra any    `db:"extra"`
	}

	cols, _, err := extractInsertData(User{Name: "alice", Extra: nil}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, c := range cols {
		if c == "extra" {
			t.Error("nil interface field should be skipped")
		}
	}
}

// TestExtractInsertData_NilPointerField 验证 nil 指针字段被跳过。
func TestExtractInsertData_NilPointerField(t *testing.T) {
	type User struct {
		Name  string  `db:"name"`
		Email *string `db:"email"`
	}

	cols, _, err := extractInsertData(User{Name: "alice", Email: nil}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, c := range cols {
		if c == "email" {
			t.Error("nil pointer field should be skipped")
		}
	}
}

// TestExtractInsertData_NonNilPointerField 验证非 nil 指针字段被解引用。
func TestExtractInsertData_NonNilPointerField(t *testing.T) {
	type User struct {
		Name  string  `db:"name"`
		Email *string `db:"email"`
	}

	email := "alice@test.com"
	cols, rows, err := extractInsertData(User{Name: "alice", Email: &email}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("expected 2 columns, got %d", len(cols))
	}
	if rows[0][1] != "alice@test.com" {
		t.Errorf("expected dereferenced value, got %v", rows[0][1])
	}
}

// TestExtractInsertData_EmptySlice 验证空切片返回错误。
func TestExtractInsertData_EmptySlice(t *testing.T) {
	type User struct {
		Name string `db:"name"`
	}

	_, _, err := extractInsertData([]User{}, "")
	if err != ErrEmptyData {
		t.Errorf("expected ErrEmptyData, got %v", err)
	}
}

// TestExtractInsertData_NonStruct 验证非结构体返回错误。
func TestExtractInsertData_NonStruct(t *testing.T) {
	_, _, err := extractInsertData("not a struct", "")
	if err != ErrInvalidStruct {
		t.Errorf("expected ErrInvalidStruct, got %v", err)
	}
}

// TestExtractInsertData_NilInput 验证 nil 输入返回错误。
func TestExtractInsertData_NilInput(t *testing.T) {
	_, _, err := extractInsertData(nil, "")
	if err != ErrInvalidStruct {
		t.Errorf("expected ErrInvalidStruct, got %v", err)
	}
}

// TestExtractInsertData_ExpressionField 验证 Expression 字段直接取值。
func TestExtractInsertData_ExpressionField(t *testing.T) {
	type User struct {
		Name string     `db:"name"`
		Age  Expression `db:"age"`
	}

	_, rows, err := extractInsertData(User{Name: "alice", Age: NewExpression("25 + 1")}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rows) != 1 || len(rows[0]) != 2 {
		t.Fatalf("unexpected result: rows=%v", rows)
	}
	if _, ok := rows[0][1].(Expression); !ok {
		t.Errorf("Expression field should be preserved, got %T", rows[0][1])
	}
}

// TestExtractInsertData_SliceNilPointerInMiddle 验证切片中 nil 指针传入 NULL。
func TestExtractInsertData_SliceNilPointerInMiddle(t *testing.T) {
	type User struct {
		Name  string  `db:"name"`
		Email *string `db:"email"`
	}

	email := "alice@test.com"
	data := []*User{
		{Name: "alice", Email: &email},
		{Name: "bob", Email: nil}, // nil → SQL NULL
	}

	_, rows, err := extractInsertData(data, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rows[0][1] != "alice@test.com" {
		t.Errorf("row 0: expected email, got %v", rows[0][1])
	}
	if rows[1][1] != nil {
		t.Errorf("row 1: expected nil (SQL NULL), got %v", rows[1][1])
	}
}

// TestExtractInsertData_EmbeddedPtrStruct 验证嵌入指针结构体的数据提取：
// 非 nil 时字段展开取值；nil 时不 panic 且跳过该嵌入字段。
func TestExtractInsertData_EmbeddedPtrStruct(t *testing.T) {
	type Base struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}
	type User struct {
		*Base
		Age int `db:"age"`
	}

	// 非 nil 嵌入指针：id/name/age 全部提取
	cols, rows, err := extractInsertData(&User{Base: &Base{ID: 1, Name: "alice"}, Age: 25}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 3 {
		t.Fatalf("expected 3 columns with non-nil embedded ptr, got %d: %v", len(cols), cols)
	}
	if len(rows) != 1 || len(rows[0]) != 3 {
		t.Fatalf("unexpected rows: %v", rows)
	}

	// nil 嵌入指针：不 panic，id/name 跳过，只剩 age
	cols, rows, err = extractInsertData(&User{Age: 30}, "")
	if err != nil {
		t.Fatalf("unexpected error with nil embedded ptr: %v", err)
	}
	if len(cols) != 1 || cols[0] != "age" {
		t.Fatalf("expected only age column with nil embedded ptr, got %v", cols)
	}
}

// ==================== extractUpdateData 测试 ====================

// TestExtractUpdateData_SingleStruct 验证单个结构体。
func TestExtractUpdateData_SingleStruct(t *testing.T) {
	type User struct {
		Name string `db:"name"`
		Age  int    `db:"age"`
	}

	cols, vals, err := extractUpdateData(User{Name: "alice", Age: 25}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 2 || len(vals) != 2 {
		t.Fatalf("unexpected result: cols=%v, vals=%v", cols, vals)
	}
}

// TestExtractUpdateData_StructPointer 验证结构体指针。
func TestExtractUpdateData_StructPointer(t *testing.T) {
	type User struct {
		Name string `db:"name"`
	}

	cols, vals, err := extractUpdateData(&User{Name: "alice"}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 1 || vals[0] != "alice" {
		t.Errorf("unexpected result")
	}
}

// TestExtractUpdateData_NilInterfaceField 验证 nil interface 字段被跳过。
func TestExtractUpdateData_NilInterfaceField(t *testing.T) {
	type User struct {
		Name  string `db:"name"`
		Extra any    `db:"extra"`
	}

	cols, _, err := extractUpdateData(User{Name: "alice", Extra: nil}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 1 || cols[0] != "name" {
		t.Errorf("nil interface field should be skipped")
	}
}

// TestExtractUpdateData_NilPointerField 验证 nil 指针字段被跳过。
func TestExtractUpdateData_NilPointerField(t *testing.T) {
	type User struct {
		Name  string  `db:"name"`
		Email *string `db:"email"`
	}

	cols, _, err := extractUpdateData(User{Name: "alice", Email: nil}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 1 || cols[0] != "name" {
		t.Errorf("nil pointer field should be skipped")
	}
}

// TestExtractUpdateData_NonStruct 验证非结构体返回错误。
func TestExtractUpdateData_NonStruct(t *testing.T) {
	_, _, err := extractUpdateData(123, "")
	if err != ErrInvalidStruct {
		t.Errorf("expected ErrInvalidStruct, got %v", err)
	}
}

// TestExtractUpdateData_NilInput 验证 nil 输入返回错误。
func TestExtractUpdateData_NilInput(t *testing.T) {
	_, _, err := extractUpdateData(nil, "")
	if err != ErrInvalidStruct {
		t.Errorf("expected ErrInvalidStruct, got %v", err)
	}
}

// TestExtractUpdateData_ExpressionField 验证 Expression 字段直接取值。
func TestExtractUpdateData_ExpressionField(t *testing.T) {
	type User struct {
		Name string     `db:"name"`
		Age  Expression `db:"age"`
	}

	cols, vals, err := extractUpdateData(User{Name: "alice", Age: NewExpression("age + 1")}, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cols) != 2 {
		t.Fatalf("expected 2 columns, got %d", len(cols))
	}
	if _, ok := vals[1].(Expression); !ok {
		t.Errorf("Expression field should be preserved, got %T", vals[1])
	}
}

// ==================== toSnakeCase 测试 ====================

// TestToSnakeCase 验证 PascalCase/camelCase 转 snake_case。
func TestToSnakeCase(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"UserName", "user_name"},
		{"ID", "id"},
		{"HTTPCode", "http_code"},
		{"SimpleXML", "simple_xml"},
		{"getHTTPResponse", "get_http_response"},
		{"myField", "my_field"},
		{"name", "name"},
		{"A", "a"},
		{"AB", "ab"},
		{"ABCDef", "abc_def"},
		// Unicode 字段名：中文字符后的大写字母不应误插下划线
		{"AX中", "ax中"},
		{"用户Name", "用户_name"},
		{"中Name", "中_name"},
	}

	for _, tt := range tests {
		result := toSnakeCase(tt.input)
		if result != tt.expected {
			t.Errorf("toSnakeCase(%q) = %q, want %q", tt.input, result, tt.expected)
		}
	}
}

// TestExtractInsertData_BatchNilColumnUnion 锁定批量插入的列集合是各行「非 nil 且可用」字段的并集：
// 首行 nil 不得让后续行的值被静默丢弃（修复前整列被丢弃），首行缺失的列传 nil；
// 所有行都为 nil 的列仍然整列跳过；全部行都没有可用字段时返回 ErrNoFields。
func TestExtractInsertData_BatchNilColumnUnion(t *testing.T) {
	type row struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
		Note any    `db:"note"`
	}

	t.Run("首行 nil 次行有值", func(t *testing.T) {
		cols, rows, err := extractInsertData([]row{
			{ID: 1, Name: "first"},
			{ID: 2, Name: "second", Note: "kept"},
		}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantCols := []string{"id", "name", "note"}
		if !reflect.DeepEqual(cols, wantCols) {
			t.Fatalf("cols = %v, want %v", cols, wantCols)
		}
		if len(rows) != 2 || len(rows[0]) != 3 || len(rows[1]) != 3 {
			t.Fatalf("rows = %v, want 2 行 × 3 列", rows)
		}
		if rows[0][2] != nil {
			t.Errorf("首行缺失列应传 nil，实际 %v", rows[0][2])
		}
		if rows[1][2] != "kept" {
			t.Errorf("次行值被丢弃：%v", rows[1][2])
		}
	})

	t.Run("次行 nil 首行有值", func(t *testing.T) {
		cols, rows, err := extractInsertData([]row{
			{ID: 1, Name: "first", Note: "kept"},
			{ID: 2, Name: "second"},
		}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(cols, []string{"id", "name", "note"}) {
			t.Fatalf("cols = %v", cols)
		}
		if rows[0][2] != "kept" || rows[1][2] != nil {
			t.Fatalf("rows = %v, want 首行 kept、次行 nil", rows)
		}
	})

	t.Run("所有行都为 nil 的列整列跳过", func(t *testing.T) {
		cols, rows, err := extractInsertData([]row{
			{ID: 1, Name: "a"},
			{ID: 2, Name: "b"},
		}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(cols, []string{"id", "name"}) {
			t.Fatalf("cols = %v, want [id name]", cols)
		}
		if len(rows[0]) != 2 || len(rows[1]) != 2 {
			t.Fatalf("rows = %v, want 每行 2 列", rows)
		}
	})

	t.Run("指针字段同样取并集", func(t *testing.T) {
		type ptrRow struct {
			ID    int64   `db:"id"`
			Email *string `db:"email"`
		}
		mail := "b@test.com"
		cols, rows, err := extractInsertData([]ptrRow{{ID: 1}, {ID: 2, Email: &mail}}, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(cols, []string{"id", "email"}) {
			t.Fatalf("cols = %v, want [id email]", cols)
		}
		if rows[0][1] != nil || rows[1][1] != mail {
			t.Fatalf("rows = %v, want 首行 nil、次行 %q", rows, mail)
		}
	})

	t.Run("所有行全部字段为 nil 返回 ErrNoFields", func(t *testing.T) {
		type nilRow struct {
			Note any     `db:"note"`
			Mail *string `db:"mail"`
		}
		if _, _, err := extractInsertData([]nilRow{{}, {}}, ""); !errors.Is(err, ErrNoFields) {
			t.Fatalf("err = %v, want ErrNoFields", err)
		}
	})
}
