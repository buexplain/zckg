package zcdb

import (
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

// ==================== getScanFieldInfo 测试 ====================

// TestGetScanFieldInfo_BasicStruct 验证基本结构体的字段映射。
func TestGetScanFieldInfo_BasicStruct(t *testing.T) {
	type User struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
		Age  int    // 无标签，自动转 snake_case
	}

	info := getScanFieldInfo(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("getScanFieldInfo returned nil")
	}

	tests := []struct {
		column string
		index  []int
	}{
		{"id", []int{0}},
		{"name", []int{1}},
		{"age", []int{2}},
	}

	for _, tt := range tests {
		idx, ok := info.columnIndex[tt.column]
		if !ok {
			t.Errorf("column %q not found in columnIndex", tt.column)
			continue
		}
		if !reflect.DeepEqual(idx, tt.index) {
			t.Errorf("column %q: expected index %v, got %v", tt.column, tt.index, idx)
		}
	}
}

// TestGetScanFieldInfo_DbTagSkip 验证 db:"-" 跳过字段。
func TestGetScanFieldInfo_DbTagSkip(t *testing.T) {
	type User struct {
		ID     int    `db:"id"`
		Secret string `db:"-"`
		Name   string `db:"name"`
	}

	info := getScanFieldInfo(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("getScanFieldInfo returned nil")
	}

	if _, ok := info.columnIndex["secret"]; ok {
		t.Error("column 'secret' should be skipped (db:\"-\")")
	}
	if _, ok := info.columnIndex["id"]; !ok {
		t.Error("column 'id' should be present")
	}
	if _, ok := info.columnIndex["name"]; !ok {
		t.Error("column 'name' should be present")
	}
}

// TestGetScanFieldInfo_UnexportedFields 验证未导出字段被跳过。
func TestGetScanFieldInfo_UnexportedFields(t *testing.T) {
	type User struct {
		ID   int    `db:"id"`
		name string `db:"name"` // 未导出
		Age  int    `db:"age"`
	}

	info := getScanFieldInfo(reflect.TypeOf(User{}), "")
	if info == nil {
		t.Fatal("getScanFieldInfo returned nil")
	}

	if _, ok := info.columnIndex["name"]; ok {
		t.Error("unexported field 'name' should be skipped")
	}
	if _, ok := info.columnIndex["id"]; !ok {
		t.Error("column 'id' should be present")
	}
	if _, ok := info.columnIndex["age"]; !ok {
		t.Error("column 'age' should be present")
	}
}

// TestGetScanFieldInfo_PointerType 验证指针类型自动解引用。
func TestGetScanFieldInfo_PointerType(t *testing.T) {
	type User struct {
		ID int `db:"id"`
	}

	info := getScanFieldInfo(reflect.TypeOf(&User{}), "")
	if info == nil {
		t.Fatal("getScanFieldInfo returned nil for pointer type")
	}

	if _, ok := info.columnIndex["id"]; !ok {
		t.Error("column 'id' should be present for pointer type")
	}
}

// TestGetScanFieldInfo_CacheHit 验证缓存命中。
func TestGetScanFieldInfo_CacheHit(t *testing.T) {
	type User struct {
		ID int `db:"id"`
	}

	// 第一次调用构建缓存
	info1 := getScanFieldInfo(reflect.TypeOf(User{}), "")
	// 第二次调用应命中缓存
	info2 := getScanFieldInfo(reflect.TypeOf(User{}), "")

	if info1 == nil {
		t.Fatal("getScanFieldInfo returned nil")
	}
	// 指针相等只是缓存命中的必要条件：两次都返回 nil 时原断言同样成立，
	// 因此必须同时锁定缓存内容。
	if _, ok := info1.columnIndex["id"]; !ok {
		t.Fatalf("缓存内容异常，缺少列 id: %+v", info1.columnIndex)
	}
	if info1 != info2 {
		t.Error("expected cache hit, got different pointers")
	}
}

// ==================== makeScanValues 测试 ====================

// TestMakeScanValues_MatchingColumns 验证列名匹配结构体字段。
func TestMakeScanValues_MatchingColumns(t *testing.T) {
	type User struct {
		ID   int    `db:"id"`
		Name string `db:"name"`
	}

	info := &scanFieldInfo{
		columnIndex: map[string][]int{
			"id":   {0},
			"name": {1},
		},
	}

	user := User{}
	structValue := reflect.ValueOf(&user).Elem()
	values := makeScanValues([]string{"id", "name"}, info, structValue, nil)

	if len(values) != 2 {
		t.Fatalf("expected 2 values, got %d", len(values))
	}

	// 验证返回值是 nullSafeField 类型
	for i, v := range values {
		if _, ok := v.(*nullSafeField); !ok {
			t.Errorf("value[%d] should be *nullSafeField, got %T", i, v)
		}
	}
}

// TestMakeScanValues_UnmatchedColumns 验证未匹配列使用 discard。
func TestMakeScanValues_UnmatchedColumns(t *testing.T) {
	type User struct {
		ID int `db:"id"`
	}

	info := &scanFieldInfo{
		columnIndex: map[string][]int{
			"id": {0},
		},
	}

	user := User{}
	structValue := reflect.ValueOf(&user).Elem()
	values := makeScanValues([]string{"id", "extra_col"}, info, structValue, nil)

	if len(values) != 2 {
		t.Fatalf("expected 2 values, got %d", len(values))
	}

	// 第一个值应该是 *nullSafeField
	if _, ok := values[0].(*nullSafeField); !ok {
		t.Errorf("values[0] should be *nullSafeField, got %T", values[0])
	}

	// 第二个值应该是 *discard
	if _, ok := values[1].(*discard); !ok {
		t.Errorf("values[1] should be *discard, got %T", values[1])
	}
}

// TestMakeScanValues_EmbeddedStruct 验证嵌入结构体字段匹配。
func TestMakeScanValues_EmbeddedStruct(t *testing.T) {
	type Base struct {
		ID int `db:"id"`
	}
	type User struct {
		Base
		Name string `db:"name"`
	}

	info := &scanFieldInfo{
		columnIndex: map[string][]int{
			"id":   {0, 0}, // Base.ID 的索引路径
			"name": {1},
		},
	}

	user := User{}
	structValue := reflect.ValueOf(&user).Elem()
	values := makeScanValues([]string{"id", "name"}, info, structValue, nil)

	if len(values) != 2 {
		t.Fatalf("expected 2 values, got %d", len(values))
	}

	// 验证嵌入字段的 nullSafeField 正确
	if _, ok := values[0].(*nullSafeField); !ok {
		t.Errorf("values[0] should be *nullSafeField (embedded), got %T", values[0])
	}
	if _, ok := values[1].(*nullSafeField); !ok {
		t.Errorf("values[1] should be *nullSafeField, got %T", values[1])
	}
}

// TestGetScanFieldInfo_EmbeddedShadowOuterWins 验证扫描列映射的「外层优先」遮蔽：
// 同名列应映射到外层字段而非嵌入层字段，与声明顺序无关。
func TestGetScanFieldInfo_EmbeddedShadowOuterWins(t *testing.T) {
	type Base struct {
		Name string `db:"name"`
	}
	type OuterFirst struct {
		Name string `db:"name"`
		Base
	}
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
			info := getScanFieldInfo(tc.typ, "")
			got, ok := info.columnIndex["name"]
			if !ok {
				t.Fatal("column name not found")
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("expected index %v, got %v", tc.want, got)
			}
		})
	}
}

// TestGetScanFieldInfo_RecursiveEmbedTerminates 锁死：自引用嵌入结构体经
// getScanFieldInfo（扫描路径）展开终止而非无限循环，且普通字段仍可映射。
func TestGetScanFieldInfo_RecursiveEmbedTerminates(t *testing.T) {
	// 类型名须大写导出：否则匿名嵌入字段被 IsExported 跳过、无法触发展开路径
	type RecSelf struct {
		*RecSelf
		Name string `db:"name"`
	}

	info := getScanFieldInfo(reflect.TypeOf(RecSelf{}), "")
	if info == nil {
		t.Fatal("getScanFieldInfo returned nil")
	}
	idx, ok := info.columnIndex["name"]
	if !ok {
		t.Fatalf("column 'name' not found in columnIndex: %+v", info.columnIndex)
	}
	if !reflect.DeepEqual(idx, []int{1}) {
		t.Errorf("expected name@[1], got %v", idx)
	}
}

// ==================== nullSafeField.Scan 测试 ====================

// TestBug_ScanStringToMapJSON 复现审查候选 #7：[]byte→map 走 JSON 反序列化，
// 但 string→map（PG/SQLite TEXT 驱动返回 string）直接报错，导致同一
// map[string]any 字段在 MySQL 可扫描、在 PG/SQLite 报错的方言不对称。
func TestBug_ScanStringToMapJSON(t *testing.T) {
	var m map[string]any
	n := &nullSafeField{field: reflect.ValueOf(&m).Elem()}
	if err := n.Scan(`{"a":1,"b":"x"}`); err != nil {
		t.Fatalf("string → map[string]any 应 JSON 反序列化，实际报错: %v", err)
	}
	if v, ok := m["a"].(float64); !ok || v != 1 {
		t.Errorf("expected m[\"a\"]=1, got %v", m["a"])
	}
	if m["b"] != "x" {
		t.Errorf("expected m[\"b\"]=\"x\", got %v", m["b"])
	}
}

// TestBug_ScanStringToStructJSON 复现审查候选 #7 的另一半：[]byte→struct 走 JSON，
// string→struct 却报错（PG/SQLite TEXT 列 JSON 文本无法扫入结构体字段）。
func TestBug_ScanStringToStructJSON(t *testing.T) {
	type meta struct {
		A int    `json:"a"`
		B string `json:"b"`
	}
	var s meta
	n := &nullSafeField{field: reflect.ValueOf(&s).Elem()}
	if err := n.Scan(`{"a":7,"b":"y"}`); err != nil {
		t.Fatalf("string → struct 应 JSON 反序列化，实际报错: %v", err)
	}
	if s.A != 7 || s.B != "y" {
		t.Errorf("expected {7 y}, got %+v", s)
	}
}

// TestNullSafeFieldScan_Boundaries 边界固化用例（审查结论）：
// 固化 nullSafeField.Scan 的类型转换矩阵与错误语义（返回错误而非 panic）。
func TestNullSafeFieldScan_Boundaries(t *testing.T) {
	newField := func(dst any) *nullSafeField {
		return &nullSafeField{field: reflect.ValueOf(dst).Elem()}
	}

	t.Run("NULL→零值与 nil 指针", func(t *testing.T) {
		s := "dirty"
		if err := newField(&s).Scan(nil); err != nil || s != "" {
			t.Errorf("NULL → 非指针字段应置零值, s=%q err=%v", s, err)
		}
		v := new(int)
		if err := newField(&v).Scan(nil); err != nil || v != nil {
			t.Errorf("NULL → 指针字段应置 nil, v=%v err=%v", v, err)
		}
	})

	t.Run("[]byte→基础类型", func(t *testing.T) {
		s := ""
		if err := newField(&s).Scan([]byte("abc")); err != nil || s != "abc" {
			t.Errorf("[]byte→string 失败: s=%q err=%v", s, err)
		}
		i := int64(0)
		if err := newField(&i).Scan([]byte("123")); err != nil || i != 123 {
			t.Errorf("[]byte→int64 失败: i=%d err=%v", i, err)
		}
		u := uint64(0)
		if err := newField(&u).Scan([]byte("456")); err != nil || u != 456 {
			t.Errorf("[]byte→uint64 失败: u=%d err=%v", u, err)
		}
		f := 0.0
		if err := newField(&f).Scan([]byte("1.5")); err != nil || f != 1.5 {
			t.Errorf("[]byte→float64 失败: f=%v err=%v", f, err)
		}
		b := false
		if err := newField(&b).Scan([]byte("true")); err != nil || !b {
			t.Errorf("[]byte→bool 失败: b=%v err=%v", b, err)
		}
		var slice []int
		if err := newField(&slice).Scan([]byte("[1,2]")); err != nil || len(slice) != 2 {
			t.Errorf("[]byte→[]int JSON 失败: %v err=%v", slice, err)
		}
		// 非法 JSON / 非法数字 → 返回错误而非 panic
		if err := newField(&slice).Scan([]byte("not-json")); err == nil {
			t.Error("非法 JSON → []int 应报错")
		}
		if err := newField(&i).Scan([]byte("abc")); err == nil {
			t.Error("非数字 []byte → int64 应报错")
		}
		// []byte → []byte 拷贝隔离
		src := []byte("xyz")
		var dst []byte
		if err := newField(&dst).Scan(src); err != nil || string(dst) != "xyz" {
			t.Errorf("[]byte→[]byte 失败: %v err=%v", dst, err)
		}
		// 非 string 键的 map → 报错而非 panic
		var im map[int]string
		if err := newField(&im).Scan([]byte("{\"1\":\"a\"}")); err == nil {
			t.Error("[]byte → map[int]string 应报错")
		}
	})

	t.Run("time.Time→string", func(t *testing.T) {
		s := ""
		ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
		if err := newField(&s).Scan(ts); err != nil || s != "2024-01-02T03:04:05Z" {
			t.Errorf("time.Time→string 应为 RFC3339: s=%q err=%v", s, err)
		}
		// time.Time → time.Time 直接匹配
		var t2 time.Time
		if err := newField(&t2).Scan(ts); err != nil || !t2.Equal(ts) {
			t.Errorf("time.Time→time.Time 失败: %v err=%v", t2, err)
		}
	})

	t.Run("数值→string 显式格式化", func(t *testing.T) {
		// 若误走 ConvertibleTo 会把数值当 rune 转字符（123 → "{"），必须固化数字字符串行为
		s := ""
		if err := newField(&s).Scan(int64(123)); err != nil || s != "123" {
			t.Errorf("int64→string 应为 \"123\": s=%q err=%v", s, err)
		}
		if err := newField(&s).Scan(uint64(456)); err != nil || s != "456" {
			t.Errorf("uint64→string 应为 \"456\": s=%q err=%v", s, err)
		}
		if err := newField(&s).Scan(float64(1.5)); err != nil || s != "1.5" {
			t.Errorf("float64→string 应为 \"1.5\": s=%q err=%v", s, err)
		}
	})

	t.Run("string→基础类型", func(t *testing.T) {
		bs := []byte{}
		if err := newField(&bs).Scan("abc"); err != nil || string(bs) != "abc" {
			t.Errorf("string→[]byte 失败: %v err=%v", bs, err)
		}
		b := false
		if err := newField(&b).Scan("true"); err != nil || !b {
			t.Errorf("string→bool 失败: %v err=%v", b, err)
		}
		i := int64(0)
		if err := newField(&i).Scan("42"); err != nil || i != 42 {
			t.Errorf("string→int64 失败: %v err=%v", i, err)
		}
		var strs []string
		if err := newField(&strs).Scan(`["a","b"]`); err != nil || len(strs) != 2 {
			t.Errorf("string→[]string JSON 失败: %v err=%v", strs, err)
		}
		// 非法输入 → 返回错误而非 panic
		if err := newField(&i).Scan("not-int"); err == nil {
			t.Error("非数字 string → int64 应报错")
		}
	})

	t.Run("数值→bool（SQLite 0/1）", func(t *testing.T) {
		b := false
		if err := newField(&b).Scan(int64(1)); err != nil || !b {
			t.Errorf("int64(1)→bool 失败: %v err=%v", b, err)
		}
		if err := newField(&b).Scan(int64(0)); err != nil || b {
			t.Errorf("int64(0)→bool 应为 false: %v err=%v", b, err)
		}
	})

	t.Run("不可转换类型报错而非 panic", func(t *testing.T) {
		var t2 time.Time
		if err := newField(&t2).Scan(int64(1)); err == nil {
			t.Error("int64 → time.Time 应报错")
		}
		var slice []int
		if err := newField(&slice).Scan(time.Now()); err == nil {
			t.Error("time.Time → []int 应报错")
		}
	})

	t.Run("指针字段解间接赋值", func(t *testing.T) {
		var p *string
		if err := newField(&p).Scan([]byte("ptr")); err != nil || p == nil || *p != "ptr" {
			t.Errorf("[]byte→*string 失败: p=%v err=%v", p, err)
		}
		var pi *int64
		if err := newField(&pi).Scan("7"); err != nil || pi == nil || *pi != 7 {
			t.Errorf("string→*int64 失败: pi=%v err=%v", pi, err)
		}
	})
}

// TestNullSafeFieldScan_TextToFloat32Overflow 验证 string/[]byte 超出 float32 范围时返回 ErrScanConvert，且不写入目标。
func TestNullSafeFieldScan_TextToFloat32Overflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  any
	}{
		{"string", "3.5e38"},
		{"bytes", []byte("3.5e38")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := float32(7.5)
			if err := (&nullSafeField{field: reflect.ValueOf(&value).Elem()}).Scan(tc.src); !errors.Is(err, ErrScanConvert) {
				t.Fatalf("float32 溢出应返回 ErrScanConvert，实际 err=%v", err)
			}
			if value != 7.5 {
				t.Fatalf("转换失败后 float32 目标被写入: %v", value)
			}

			original := value
			ptr := &original
			if err := (&nullSafeField{field: reflect.ValueOf(&ptr).Elem()}).Scan(tc.src); !errors.Is(err, ErrScanConvert) {
				t.Fatalf("*float32 溢出应返回 ErrScanConvert，实际 err=%v", err)
			}
			if ptr != &original || *ptr != 7.5 {
				t.Fatalf("转换失败后 *float32 目标被写入: %v", ptr)
			}
		})
	}
}

// TestNullSafeFieldScan_NumericRange 锁定 DOC-09：驱动直接返回数值（int64/uint64/float64）时，
// 反射 Convert 前必须按目标位宽做范围检查——越界返回 ErrScanConvert 且目标逐值不变，
// 不得静默回绕（int64(300) → int8(44)）或窄化成 +Inf（float64(3.5e38) → float32）。
// 同时固化仍然允许的语义：浮点 → 整数向零截断、边界内值正常转换、命名数值类型同样受检。
func TestNullSafeFieldScan_NumericRange(t *testing.T) {
	type namedInt8 int8
	cases := []struct {
		name    string
		src     any
		newDest func() any
		wantErr bool
		want    any
	}{
		{"int64→int8 上溢", int64(300), func() any { v := int8(7); return &v }, true, nil},
		{"int64→int8 下溢", int64(-129), func() any { v := int8(7); return &v }, true, nil},
		{"int64→int8 上边界", int64(127), func() any { v := int8(7); return &v }, false, int8(127)},
		{"int64→int8 下边界", int64(-128), func() any { v := int8(7); return &v }, false, int8(-128)},
		{"int64→uint8 负值", int64(-1), func() any { v := uint8(7); return &v }, true, nil},
		{"int64→uint8 上溢", int64(256), func() any { v := uint8(7); return &v }, true, nil},
		{"int64→uint8 上边界", int64(255), func() any { v := uint8(7); return &v }, false, uint8(255)},
		{"uint64→int64 上溢", uint64(math.MaxUint64), func() any { v := int64(7); return &v }, true, nil},
		{"uint64→int64 上边界", uint64(math.MaxInt64), func() any { v := int64(7); return &v }, false, int64(math.MaxInt64)},
		{"uint64→uint8 上溢", uint64(300), func() any { v := uint8(7); return &v }, true, nil},
		{"int64→命名 int8 上溢", int64(300), func() any { v := namedInt8(7); return &v }, true, nil},
		{"float64→float32 上溢", float64(3.5e38), func() any { v := float32(7.5); return &v }, true, nil},
		{"float64→float32 上边界", float64(math.MaxFloat32), func() any { v := float32(7.5); return &v }, false, float32(math.MaxFloat32)},
		{"float64→int8 截断后越界", float64(300.9), func() any { v := int8(7); return &v }, true, nil},
		{"float64→int8 向零截断", float64(1.9), func() any { v := int8(7); return &v }, false, int8(1)},
		{"float64→int8 负数向零截断", float64(-1.9), func() any { v := int8(7); return &v }, false, int8(-1)},
		{"float64→uint8 负值", float64(-0.5), func() any { v := uint8(7); return &v }, true, nil},
		{"float64 NaN→int64", math.NaN(), func() any { v := int64(7); return &v }, true, nil},
		{"float64 +Inf→int64", math.Inf(1), func() any { v := int64(7); return &v }, true, nil},
		{"float64 -Inf→uint64", math.Inf(-1), func() any { v := uint64(7); return &v }, true, nil},
		{"float64 2^63→int64", float64(9223372036854775808), func() any { v := int64(7); return &v }, true, nil},
		{"float64 -2^63→int64", float64(-9223372036854775808), func() any { v := int64(7); return &v }, false, int64(math.MinInt64)},
		{"float64 2^64→uint64", float64(18446744073709551616), func() any { v := uint64(7); return &v }, true, nil},
		{"int64→float32 加宽", int64(1 << 62), func() any { v := float32(7.5); return &v }, false, float32(1 << 62)},
		{"uint64→float64 加宽", uint64(1 << 63), func() any { v := float64(7.5); return &v }, false, float64(1 << 63)},
		{"float32→float64 加宽", float32(1.5), func() any { v := float64(7.5); return &v }, false, float64(1.5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := tc.newDest()
			field := reflect.ValueOf(dest).Elem()
			before := field.Interface()
			err := (&nullSafeField{field: field}).Scan(tc.src)
			if tc.wantErr {
				if !errors.Is(err, ErrScanConvert) {
					t.Fatalf("越界应返回 ErrScanConvert，实际 err=%v", err)
				}
				if !reflect.DeepEqual(field.Interface(), before) {
					t.Fatalf("转换失败后目标被写入: got %v, want %v", field.Interface(), before)
				}
				return
			}
			if err != nil {
				t.Fatalf("范围内转换不应报错: %v", err)
			}
			if got := field.Interface(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v (%T), want %v (%T)", got, got, tc.want, tc.want)
			}
		})
	}

	// ±Inf/NaN 在浮点之间原样传递（与字符串解析路径一致），只有有限值窄化成 ±Inf 才算溢出
	t.Run("浮点特殊值传递", func(t *testing.T) {
		f32 := float32(7.5)
		if err := (&nullSafeField{field: reflect.ValueOf(&f32).Elem()}).Scan(math.Inf(1)); err != nil || !math.IsInf(float64(f32), 1) {
			t.Fatalf("float64(+Inf)→float32 应原样传递: f32=%v err=%v", f32, err)
		}
		if err := (&nullSafeField{field: reflect.ValueOf(&f32).Elem()}).Scan(math.NaN()); err != nil || !math.IsNaN(float64(f32)) {
			t.Fatalf("float64(NaN)→float32 应原样传递: f32=%v err=%v", f32, err)
		}
		f64 := 7.5
		if err := (&nullSafeField{field: reflect.ValueOf(&f64).Elem()}).Scan(float32(math.Inf(-1))); err != nil || !math.IsInf(f64, -1) {
			t.Fatalf("float32(-Inf)→float64 应原样传递: f64=%v err=%v", f64, err)
		}
	})

	// 指针字段：越界时指针身份与指向值都不得变化
	t.Run("指针字段越界不写入", func(t *testing.T) {
		original := int8(7)
		ptr := &original
		if err := (&nullSafeField{field: reflect.ValueOf(&ptr).Elem()}).Scan(int64(300)); !errors.Is(err, ErrScanConvert) {
			t.Fatalf("*int8 越界应返回 ErrScanConvert，实际 err=%v", err)
		}
		if ptr != &original || *ptr != 7 {
			t.Fatalf("转换失败后 *int8 目标被写入: ptr=%v", ptr)
		}
	})
}

// TestFieldByIndexSafe_NilChain 边界固化：多级嵌入指针链遇 nil 中间节点时
// 返回不可用标记而非 panic。
func TestFieldByIndexSafe_NilChain(t *testing.T) {
	type L2 struct {
		V int `db:"v"`
	}
	type L1 struct {
		*L2
	}
	type Root struct {
		*L1
	}

	r := Root{} // L1 为 nil
	v, ok := fieldByIndexSafe(reflect.ValueOf(&r).Elem(), []int{0, 0, 0})
	if ok {
		t.Error("nil 嵌入指针链应返回 ok=false")
	}
	if v.IsValid() {
		t.Error("nil 链应返回零值 Value")
	}

	r = Root{L1: &L1{L2: &L2{V: 9}}}
	v, ok = fieldByIndexSafe(reflect.ValueOf(&r).Elem(), []int{0, 0, 0})
	if !ok || v.Int() != 9 {
		t.Errorf("完整指针链应取到值 9, ok=%v v=%v", ok, v)
	}
}

// ==================== discard 测试 ====================

// TestDiscard_Scan 验证 discard.Scan 始终返回 nil。
func TestDiscard_Scan(t *testing.T) {
	d := &discard{}
	if err := d.Scan(nil); err != nil {
		t.Errorf("discard.Scan(nil) should return nil, got %v", err)
	}
	if err := d.Scan("test"); err != nil {
		t.Errorf("discard.Scan(\"test\") should return nil, got %v", err)
	}
	if err := d.Scan(123); err != nil {
		t.Errorf("discard.Scan(123) should return nil, got %v", err)
	}
}

// TestNullSafeFieldScanByteSlices 验证 []byte 到数组与命名 byte 切片的转换：
// 短数组返回 ErrScanConvert 且不修改目标字段；等长/超长数组按 Go 语义取前 N 个；
// 命名 byte 元素 slice 逐元素转换，不依赖 reflect.Copy 的类型同一性。
func TestNullSafeFieldScanByteSlices(t *testing.T) {
	scanInto := func(dst any, src any) error {
		t.Helper()
		return (&nullSafeField{field: reflect.ValueOf(dst).Elem()}).Scan(src)
	}

	t.Run("short_array_keeps_field", func(t *testing.T) {
		field := [2]byte{9, 9}
		err := scanInto(&field, []byte{1})
		if !errors.Is(err, ErrScanConvert) {
			t.Fatalf("短 []byte→[2]byte 应报 ErrScanConvert，实际 %v", err)
		}
		if field != [2]byte{9, 9} {
			t.Fatalf("失败后字段不应被部分修改，实际 %v", field)
		}
	})

	t.Run("equal_array", func(t *testing.T) {
		var field [2]byte
		if err := scanInto(&field, []byte{1, 2}); err != nil {
			t.Fatalf("等长 []byte→[2]byte error: %v", err)
		}
		if field != [2]byte{1, 2} {
			t.Fatalf("等长数组 = %v, want [1 2]", field)
		}
	})

	t.Run("long_array_takes_prefix", func(t *testing.T) {
		var field [2]byte
		if err := scanInto(&field, []byte{1, 2, 3}); err != nil {
			t.Fatalf("超长 []byte→[2]byte error: %v", err)
		}
		if field != [2]byte{1, 2} {
			t.Fatalf("超长数组应取前 2 个元素，实际 %v", field)
		}
	})

	t.Run("named_byte_element_slice", func(t *testing.T) {
		type Octet byte
		type Octets []Octet
		var field Octets
		if err := scanInto(&field, []byte{4, 5}); err != nil {
			t.Fatalf("[]byte→Octets error: %v", err)
		}
		if !reflect.DeepEqual(field, Octets{4, 5}) {
			t.Fatalf("命名 byte 元素 slice = %#v, want %#v", field, Octets{4, 5})
		}
	})
}

// TestNullSafeFieldScanNamedTypes 锁定命名 string/bool/int 类型的扫描转换：
// 转换值必须先 Convert 到目标类型再 Set，否则 reflect.Set 会 panic（fuzz 发现）。
func TestNullSafeFieldScanNamedTypes(t *testing.T) {
	type status string
	type flag bool
	type amount int64

	scan := func(targetType reflect.Type, src any) any {
		t.Helper()
		field := reflect.New(targetType).Elem()
		if err := (&nullSafeField{field: field}).Scan(src); err != nil {
			t.Fatalf("scan %v from %T: %v", targetType, src, err)
		}
		return field.Interface()
	}

	when := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		target reflect.Type
		src    any
		want   any
	}{
		{"named string from bytes", reflect.TypeOf(status("")), []byte("active"), status("active")},
		{"named string from string", reflect.TypeOf(status("")), "done", status("done")},
		{"named string from int", reflect.TypeOf(status("")), int64(42), status("42")},
		{"named string from time", reflect.TypeOf(status("")), when, status(when.Format(time.RFC3339))},
		{"named bool from int", reflect.TypeOf(flag(false)), int64(1), flag(true)},
		{"named bool from string", reflect.TypeOf(flag(false)), "true", flag(true)},
		{"named int from string", reflect.TypeOf(amount(0)), "7", amount(7)},
		{"nil named string", reflect.TypeOf(status("")), nil, status("")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := scan(tc.target, tc.src); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("scan = %#v, want %#v", got, tc.want)
			}
		})
	}

	ptrType := reflect.TypeOf((*status)(nil))
	got := scan(ptrType, "ptr")
	if got == nil || *got.(*status) != status("ptr") {
		t.Fatalf("pointer named string scan = %#v", got)
	}
}

// TestNullSafeFieldScan_TextToTime 验证驱动以文本返回时间列时的解析路径
// （MySQL parseTime=false 的 DATE/DATETIME/TIMESTAMP 与恒为文本的 TIME）：
// 日期、日期时间、RFC3339、带时区与小数秒、纯时间，以及 []byte 源、指针字段、
// 命名时间类型、JSON 带引号兼容与非法文本边界。
func TestNullSafeFieldScan_TextToTime(t *testing.T) {
	type namedTime time.Time
	scan := func(dst any, src any) error {
		return (&nullSafeField{field: reflect.ValueOf(dst).Elem()}).Scan(src)
	}
	utc := func(h, mi, s, ns int) time.Time {
		return time.Date(2024, 6, 15, h, mi, s, ns, time.UTC)
	}
	tests := []struct {
		name    string
		src     any
		want    time.Time
		wantUTC bool
	}{
		{"日期", "2024-06-15", time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC), true},
		{"日期时间", "2024-06-15 14:30:00", utc(14, 30, 0, 0), true},
		{"小数秒", "2024-06-15 14:30:00.123456", utc(14, 30, 0, 123456000), true},
		{"RFC3339", "2024-06-15T14:30:00Z", utc(14, 30, 0, 0), true},
		{"RFC3339 偏移", "2024-06-15T22:30:00+08:00", utc(14, 30, 0, 0), false},
		{"T 分隔无时区", "2024-06-15T14:30:00", utc(14, 30, 0, 0), true},
		{"空格 ±hh 偏移", "2024-06-15 22:30:00+08", utc(14, 30, 0, 0), false},
		{"空格 ±hhmm 偏移", "2024-06-15 22:30:00+0800", utc(14, 30, 0, 0), false},
		{"纯时间", "14:30:00", time.Date(0, 1, 1, 14, 30, 0, 0, time.UTC), true},
		{"纯时间带偏移", "22:30:00+08", time.Date(0, 1, 1, 14, 30, 0, 0, time.UTC), false},
		{"日期时间到分钟", "2024-06-15 14:30", utc(14, 30, 0, 0), true},
		{"[]byte 源", []byte("2024-06-15 14:30:00"), utc(14, 30, 0, 0), true},
		{"JSON 带引号兼容", `"2024-06-15T14:30:00Z"`, utc(14, 30, 0, 0), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got time.Time
			if err := scan(&got, tt.src); err != nil {
				t.Fatalf("Scan(%v) error = %v", tt.src, err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			if tt.wantUTC && got.Location() != time.UTC {
				t.Fatalf("无时区文本应按 UTC 解释，实际 location = %v", got.Location())
			}
		})
	}

	t.Run("指针字段", func(t *testing.T) {
		var p *time.Time
		if err := scan(&p, []byte("2024-06-15 14:30:00")); err != nil || p == nil || !p.Equal(utc(14, 30, 0, 0)) {
			t.Fatalf("[]byte → *time.Time 失败: p=%v err=%v", p, err)
		}
	})

	t.Run("命名时间类型", func(t *testing.T) {
		var nt namedTime
		if err := scan(&nt, "2024-06-15"); err != nil || !time.Time(nt).Equal(utc(0, 0, 0, 0)) {
			t.Fatalf("string → 命名时间类型失败: nt=%v err=%v", nt, err)
		}
	})

	t.Run("MySQL 零日期 → 零值", func(t *testing.T) {
		for _, src := range []any{
			"0000-00-00",
			"0000-00-00 00:00:00",
			"0000-00-00 00:00:00.000000",
			[]byte("0000-00-00 00:00:00"),
		} {
			var got time.Time
			if err := scan(&got, src); err != nil || !got.IsZero() {
				t.Errorf("Scan(%v) = %v, err = %v, want 零值", src, got, err)
			}
		}
	})

	t.Run("非法文本报 ErrScanConvert", func(t *testing.T) {
		for _, text := range []string{"not-a-time", "838:59:59", "-838:59:59", "2024-13-40"} {
			var got time.Time
			if err := scan(&got, text); !errors.Is(err, ErrScanConvert) {
				t.Errorf("Scan(%q) error = %v, want ErrScanConvert", text, err)
			}
		}
	})
}

// TestNullSafeFieldScan_TextToTimeLocation 锁定扫描入口传入的时区对「无时区时间文本」生效，
// 与 go-sql-driver 在 parseTime=true 时按 DSN loc 解析文本的行为一致：
// 带显式偏移的文本不受 loc 影响，零日期恒为零值。
func TestNullSafeFieldScan_TextToTimeLocation(t *testing.T) {
	type namedTime time.Time
	plus8 := time.FixedZone("UTC+8", 8*3600)
	scan := func(dst any, src any, loc *time.Location) error {
		return (&nullSafeField{field: reflect.ValueOf(dst).Elem(), loc: loc}).Scan(src)
	}

	t.Run("无时区文本按 loc 解释", func(t *testing.T) {
		var got time.Time
		if err := scan(&got, "2024-06-15 14:30:00", plus8); err != nil {
			t.Fatalf("Scan error = %v", err)
		}
		want := time.Date(2024, 6, 15, 14, 30, 0, 0, plus8)
		if !got.Equal(want) || got.Location() != plus8 {
			t.Fatalf("got %v (loc=%v), want %v (loc=%v)", got, got.Location(), want, plus8)
		}
		// loc 未生效时结果会与「按 UTC 解释」完全相同，必须显式区分。
		utcSame := time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)
		if got.Equal(utcSame) {
			t.Fatalf("loc 未生效：结果与按 UTC 解释相同（%v）", got)
		}
		if got.Sub(utcSame) != -8*time.Hour {
			t.Fatalf("与 UTC 解释的差值 = %v, want -8h", got.Sub(utcSame))
		}
	})

	t.Run("纯时间与日期同样按 loc", func(t *testing.T) {
		var timeOnly, dateOnly time.Time
		if err := scan(&timeOnly, "14:30:00", plus8); err != nil {
			t.Fatalf("纯时间 Scan error = %v", err)
		}
		if err := scan(&dateOnly, []byte("2024-06-15"), plus8); err != nil {
			t.Fatalf("日期 Scan error = %v", err)
		}
		if !timeOnly.Equal(time.Date(0, 1, 1, 14, 30, 0, 0, plus8)) {
			t.Errorf("纯时间 = %v, want 年份 0 的 +08:00 时间点", timeOnly)
		}
		if !dateOnly.Equal(time.Date(2024, 6, 15, 0, 0, 0, 0, plus8)) {
			t.Errorf("日期 = %v, want +08:00 的当日零点", dateOnly)
		}
	})

	t.Run("带显式偏移的文本不受 loc 影响", func(t *testing.T) {
		var got time.Time
		if err := scan(&got, "2024-06-15T14:30:00Z", plus8); err != nil {
			t.Fatalf("Scan error = %v", err)
		}
		if !got.Equal(time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)) {
			t.Fatalf("got %v, want UTC 时刻", got)
		}
	})

	t.Run("零日期恒为零值", func(t *testing.T) {
		var got time.Time
		if err := scan(&got, "0000-00-00 00:00:00", plus8); err != nil || !got.IsZero() {
			t.Fatalf("零日期 = %v, err = %v, want 零值", got, err)
		}
	})

	t.Run("指针与命名类型同样按 loc", func(t *testing.T) {
		var p *time.Time
		if err := scan(&p, "2024-06-15 14:30:00", plus8); err != nil || p == nil {
			t.Fatalf("*time.Time 失败: p=%v err=%v", p, err)
		}
		if !p.Equal(time.Date(2024, 6, 15, 14, 30, 0, 0, plus8)) {
			t.Errorf("*time.Time = %v, want +08:00", p)
		}
		var nt namedTime
		if err := scan(&nt, "2024-06-15 14:30:00", plus8); err != nil {
			t.Fatalf("命名时间类型失败: %v", err)
		}
		if !time.Time(nt).Equal(time.Date(2024, 6, 15, 14, 30, 0, 0, plus8)) {
			t.Errorf("命名时间类型 = %v, want +08:00", time.Time(nt))
		}
	})
}

// TestParseTimeText_ExpectedTable 用手写期望锁死文本时间解析语义。
// 期望值逐条独立写出（不引用实现的格式清单），覆盖：loc 生效、显式偏移、零日期边界与
// 必须报 ErrScanConvert 的非法文本（null、裸 JSON、尾随小数点、超范围 TIME、非法日期）。
func TestParseTimeText_ExpectedTable(t *testing.T) {
	plus8 := time.FixedZone("UTC+8", 8*3600)
	tests := []struct {
		name    string
		text    string
		loc     *time.Location
		want    time.Time
		wantLoc *time.Location
		wantErr bool
	}{
		{name: "日期时间按 UTC", text: "2024-06-15 14:30:00", loc: nil,
			want: time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC), wantLoc: time.UTC},
		{name: "日期时间按 loc", text: "2024-06-15 14:30:00", loc: plus8,
			want: time.Date(2024, 6, 15, 14, 30, 0, 0, plus8), wantLoc: plus8},
		{name: "T 分隔按 loc", text: "2024-06-15T14:30:00", loc: plus8,
			want: time.Date(2024, 6, 15, 14, 30, 0, 0, plus8), wantLoc: plus8},
		{name: "日期按 loc", text: "2024-06-15", loc: plus8,
			want: time.Date(2024, 6, 15, 0, 0, 0, 0, plus8), wantLoc: plus8},
		{name: "纯时间年份为 0", text: "14:30:00", loc: time.UTC,
			want: time.Date(0, 1, 1, 14, 30, 0, 0, time.UTC), wantLoc: time.UTC},
		{name: "小数秒", text: "2024-06-15 14:30:00.123456", loc: time.UTC,
			want: time.Date(2024, 6, 15, 14, 30, 0, 123456000, time.UTC), wantLoc: time.UTC},
		{name: "RFC3339 Z 忽略 loc", text: "2024-06-15T14:30:00Z", loc: plus8,
			want: time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)},
		{name: "显式偏移忽略 loc", text: "2024-06-15 22:30:00+08:00", loc: time.UTC,
			want: time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)},
		{name: "带引号 JSON 兼容", text: `"2024-06-15T14:30:00Z"`, loc: plus8,
			want: time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)},
		{name: "零日期", text: "0000-00-00", want: time.Time{}},
		{name: "零日期时间", text: "0000-00-00 00:00:00", want: time.Time{}},
		{name: "零日期时间 6 位小数", text: "0000-00-00 00:00:00.000000", want: time.Time{}},
		{name: "零日期时间 1 位小数", text: "0000-00-00 00:00:00.0", want: time.Time{}},

		{name: "零日期尾随小数点", text: "0000-00-00 00:00:00.", wantErr: true},
		{name: "零日期 7 位小数", text: "0000-00-00 00:00:00.0000000", wantErr: true},
		{name: "零日期小数非零", text: "0000-00-00 00:00:00.000001", wantErr: true},
		{name: "JSON null", text: "null", wantErr: true},
		{name: "JSON null 带空格", text: " null", wantErr: true},
		{name: "JSON 对象", text: "{}", wantErr: true},
		{name: "JSON 数组", text: "[]", wantErr: true},
		{name: "负时长 TIME", text: "-838:59:59", wantErr: true},
		{name: "超 24 小时 TIME", text: "100:00:00", wantErr: true},
		{name: "非法日期", text: "2024-02-30", wantErr: true},
		{name: "前后空白", text: " 2024-01-02 ", wantErr: true},
		{name: "非时间文本", text: "not-a-time", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTimeText(tt.text, timeType, tt.loc)
			if tt.wantErr {
				if !errors.Is(err, ErrScanConvert) {
					t.Fatalf("parseTimeText(%q) err = %v, want ErrScanConvert", tt.text, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseTimeText(%q) err = %v", tt.text, err)
			}
			if !got.Equal(tt.want) {
				t.Fatalf("parseTimeText(%q) = %v, want %v", tt.text, got, tt.want)
			}
			if tt.want.IsZero() {
				if !got.IsZero() {
					t.Fatalf("parseTimeText(%q) = %v, want 零值", tt.text, got)
				}
				return
			}
			if tt.wantLoc != nil && got.Location() != tt.wantLoc {
				t.Fatalf("parseTimeText(%q) location = %v, want %v", tt.text, got.Location(), tt.wantLoc)
			}
		})
	}
}

// TestNullSafeFieldScan_ByteSliceToNonByteArray 锁定 []byte → [N]非 byte 元素数组的拒绝分支：
// 目标数组元素不是 uint8 时无法按字节铺设，必须返回 ErrScanConvert 而不是 panic 或静默截断。
func TestNullSafeFieldScan_ByteSliceToNonByteArray(t *testing.T) {
	var dst [2]int
	err := (&nullSafeField{field: reflect.ValueOf(&dst).Elem()}).Scan([]byte{1, 2})
	if !errors.Is(err, ErrScanConvert) {
		t.Fatalf("err = %v, want ErrScanConvert", err)
	}
	if dst != [2]int{} {
		t.Fatalf("失败时目标不应被修改，实际 %v", dst)
	}
}
