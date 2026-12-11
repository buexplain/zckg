// 本文件为 SQLite 集成测试——Scanner 与字段映射。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_sqlite_test.go。
package zcdb

import (
	"context"
	"strings"
	"testing"
)

// TestSQLiteInteg_ScanStruct_ErrorPaths 验证 ScanStruct/ScanStructClose 对非法 dest 返回错误：
// 非指针、非结构体指针、切片元素非结构体。
func TestSQLiteInteg_ScanStruct_ErrorPaths(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)
	ctx := context.Background()

	// 非指针 dest（结构体值）
	rows, err := db.Query(ctx, "SELECT id, name FROM users")
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	if err := ScanStruct(rows, struct {
		Name string `db:"name"`
	}{}, nil); err == nil {
		t.Error("expected error for non-pointer dest, got nil")
	}
	rows.Close()

	// 非结构体指针 dest（*int）
	rows, err = db.Query(ctx, "SELECT id FROM users")
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	if err := ScanStruct(rows, new(int), nil); err == nil {
		t.Error("expected error for *int dest, got nil")
	}
	rows.Close()

	// 切片元素非结构体（*[]int）
	rows, err = db.Query(ctx, "SELECT id FROM users")
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	var ints []int
	if err := ScanStruct(rows, &ints, nil); err == nil {
		t.Error("expected error for *[]int dest, got nil")
	}
	rows.Close()

	// ScanStructClose 对非法 dest 返回错误，且自动关闭 rows
	rows, err = db.Query(ctx, "SELECT id FROM users")
	if err != nil {
		t.Fatalf("query error: %v", err)
	}
	if err := ScanStructClose(rows, new(int), nil); err == nil {
		t.Error("expected error for *int dest via ScanStructClose, got nil")
	}
}

// TestSQLiteInteg_NullSafeField_AllTypes 验证 nullSafeField 能正确处理各种数据类型的 NULL 和非 NULL 值。
// 测试覆盖：整数、浮点数、字符串、布尔值、指针类型。
func TestSQLiteInteg_NullSafeField_AllTypes(t *testing.T) {
	db := openSQLiteTestDB(t)

	// 创建包含各种类型的表
	mustExec(t, db, `CREATE TABLE type_test (
		id       INTEGER PRIMARY KEY AUTOINCREMENT,
		-- 整数类型
		i_val    INTEGER,
		-- 浮点类型
		f_val    REAL,
		-- 字符串类型
		s_val    TEXT,
		-- 布尔类型（SQLite 用 0/1 存储）
		b_val    INTEGER
	)`)

	// 插入两行数据：一行有值，一行全部为 NULL
	mustExec(t, db, `INSERT INTO type_test (i_val, f_val, s_val, b_val) VALUES (42, 3.14, 'hello', 1)`)
	mustExec(t, db, `INSERT INTO type_test (i_val, f_val, s_val, b_val) VALUES (NULL, NULL, NULL, NULL)`)

	// 测试非指针类型：NULL 时保留零值
	t.Run("NonPointer", func(t *testing.T) {
		type row struct {
			IVal int     `db:"i_val"`
			FVal float64 `db:"f_val"`
			SVal string  `db:"s_val"`
			BVal bool    `db:"b_val"`
		}

		var results []row
		var r row
		for err := range db.Builder().Table("type_test").Select("i_val", "f_val", "s_val", "b_val").
			OrderBy("id", "ASC").Cursor(context.Background(), &r) {
			if err != nil {
				t.Fatalf("Cursor error: %v", err)
			}
			results = append(results, r)
		}

		if len(results) != 2 {
			t.Fatalf("expected 2 rows, got %d", len(results))
		}

		// 第一行：有值
		if results[0].IVal != 42 {
			t.Errorf("row[0].IVal: expected 42, got %d", results[0].IVal)
		}
		if results[0].FVal != 3.14 {
			t.Errorf("row[0].FVal: expected 3.14, got %f", results[0].FVal)
		}
		if results[0].SVal != "hello" {
			t.Errorf("row[0].SVal: expected 'hello', got %q", results[0].SVal)
		}
		if !results[0].BVal {
			t.Errorf("row[0].BVal: expected true, got false")
		}

		// 第二行：NULL → 零值
		if results[1].IVal != 0 {
			t.Errorf("row[1].IVal: expected 0 (NULL), got %d", results[1].IVal)
		}
		if results[1].FVal != 0.0 {
			t.Errorf("row[1].FVal: expected 0.0 (NULL), got %f", results[1].FVal)
		}
		if results[1].SVal != "" {
			t.Errorf("row[1].SVal: expected '' (NULL), got %q", results[1].SVal)
		}
		if results[1].BVal {
			t.Errorf("row[1].BVal: expected false (NULL), got true")
		}
	})

	// 测试指针类型：NULL 时为 nil
	t.Run("Pointer", func(t *testing.T) {
		type row struct {
			IVal *int     `db:"i_val"`
			FVal *float64 `db:"f_val"`
			SVal *string  `db:"s_val"`
			BVal *bool    `db:"b_val"`
		}

		var results []row
		var r row
		for err := range db.Builder().Table("type_test").Select("i_val", "f_val", "s_val", "b_val").
			OrderBy("id", "ASC").Cursor(context.Background(), &r) {
			if err != nil {
				t.Fatalf("Cursor error: %v", err)
			}
			results = append(results, r)
		}

		if len(results) != 2 {
			t.Fatalf("expected 2 rows, got %d", len(results))
		}

		// 第一行：有值
		if results[0].IVal == nil || *results[0].IVal != 42 {
			t.Errorf("row[0].IVal: expected *42, got %v", results[0].IVal)
		}
		if results[0].FVal == nil || *results[0].FVal != 3.14 {
			t.Errorf("row[0].FVal: expected *3.14, got %v", results[0].FVal)
		}
		if results[0].SVal == nil || *results[0].SVal != "hello" {
			t.Errorf("row[0].SVal: expected *'hello', got %v", results[0].SVal)
		}
		if results[0].BVal == nil || !*results[0].BVal {
			t.Errorf("row[0].BVal: expected *true, got %v", results[0].BVal)
		}

		// 第二行：NULL → nil
		if results[1].IVal != nil {
			t.Errorf("row[1].IVal: expected nil (NULL), got %v", *results[1].IVal)
		}
		if results[1].FVal != nil {
			t.Errorf("row[1].FVal: expected nil (NULL), got %v", *results[1].FVal)
		}
		if results[1].SVal != nil {
			t.Errorf("row[1].SVal: expected nil (NULL), got %v", *results[1].SVal)
		}
		if results[1].BVal != nil {
			t.Errorf("row[1].BVal: expected nil (NULL), got %v", *results[1].BVal)
		}
	})
}

// TestSQLiteInteg_NullSafeField_IntTypes 验证各种整数类型的 NULL 安全扫描。
func TestSQLiteInteg_NullSafeField_IntTypes(t *testing.T) {
	db := openSQLiteTestDB(t)

	mustExec(t, db, `CREATE TABLE int_test (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		i8_val  INTEGER,
		i16_val INTEGER,
		i32_val INTEGER,
		i64_val INTEGER,
		u8_val  INTEGER,
		u16_val INTEGER,
		u32_val INTEGER,
		u64_val INTEGER
	)`)

	// 插入有值行和 NULL 行（uint64 最大值超出 SQLite int64 存储范围，改用 int64 最大值）
	mustExec(t, db, `INSERT INTO int_test (i8_val, i16_val, i32_val, i64_val, u8_val, u16_val, u32_val, u64_val)
		VALUES (127, 32767, 2147483647, 9223372036854775807, 255, 65535, 4294967295, 9223372036854775807)`)
	mustExec(t, db, `INSERT INTO int_test (i8_val, i16_val, i32_val, i64_val, u8_val, u16_val, u32_val, u64_val)
		VALUES (NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)

	type row struct {
		I8  int8   `db:"i8_val"`
		I16 int16  `db:"i16_val"`
		I32 int32  `db:"i32_val"`
		I64 int64  `db:"i64_val"`
		U8  uint8  `db:"u8_val"`
		U16 uint16 `db:"u16_val"`
		U32 uint32 `db:"u32_val"`
		U64 uint64 `db:"u64_val"`
	}

	var results []row
	var r row
	for err := range db.Builder().Table("int_test").
		Select("i8_val", "i16_val", "i32_val", "i64_val", "u8_val", "u16_val", "u32_val", "u64_val").
		OrderBy("id", "ASC").Cursor(context.Background(), &r) {
		if err != nil {
			t.Fatalf("Cursor error: %v", err)
		}
		results = append(results, r)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(results))
	}

	// 第一行：验证各种整数类型的最大值
	if results[0].I8 != 127 {
		t.Errorf("I8: expected 127, got %d", results[0].I8)
	}
	if results[0].I16 != 32767 {
		t.Errorf("I16: expected 32767, got %d", results[0].I16)
	}
	if results[0].I32 != 2147483647 {
		t.Errorf("I32: expected 2147483647, got %d", results[0].I32)
	}
	if results[0].I64 != 9223372036854775807 {
		t.Errorf("I64: expected 9223372036854775807, got %d", results[0].I64)
	}
	if results[0].U8 != 255 {
		t.Errorf("U8: expected 255, got %d", results[0].U8)
	}
	if results[0].U16 != 65535 {
		t.Errorf("U16: expected 65535, got %d", results[0].U16)
	}
	if results[0].U32 != 4294967295 {
		t.Errorf("U32: expected 4294967295, got %d", results[0].U32)
	}
	if results[0].U64 != 9223372036854775807 {
		t.Errorf("U64: expected 9223372036854775807, got %d", results[0].U64)
	}

	// 第二行：全部为零值
	if results[1].I8 != 0 || results[1].I16 != 0 || results[1].I32 != 0 || results[1].I64 != 0 {
		t.Errorf("row[1] signed ints: expected all 0, got %d %d %d %d",
			results[1].I8, results[1].I16, results[1].I32, results[1].I64)
	}
	if results[1].U8 != 0 || results[1].U16 != 0 || results[1].U32 != 0 || results[1].U64 != 0 {
		t.Errorf("row[1] unsigned ints: expected all 0, got %d %d %d %d",
			results[1].U8, results[1].U16, results[1].U32, results[1].U64)
	}
}

// TestSQLiteInteg_NullSafeField_FloatTypes 验证 float32/float64 的 NULL 安全扫描。
func TestSQLiteInteg_NullSafeField_FloatTypes(t *testing.T) {
	db := openSQLiteTestDB(t)

	mustExec(t, db, `CREATE TABLE float_test (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		f32_val REAL,
		f64_val REAL
	)`)

	mustExec(t, db, `INSERT INTO float_test (f32_val, f64_val) VALUES (1.5, 2.718281828)`)
	mustExec(t, db, `INSERT INTO float_test (f32_val, f64_val) VALUES (NULL, NULL)`)

	type row struct {
		F32 float32 `db:"f32_val"`
		F64 float64 `db:"f64_val"`
	}

	var results []row
	var r row
	for err := range db.Builder().Table("float_test").Select("f32_val", "f64_val").
		OrderBy("id", "ASC").Cursor(context.Background(), &r) {
		if err != nil {
			t.Fatalf("Cursor error: %v", err)
		}
		results = append(results, r)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(results))
	}

	// 第一行
	if results[0].F32 != 1.5 {
		t.Errorf("F32: expected 1.5, got %f", results[0].F32)
	}
	if results[0].F64 != 2.718281828 {
		t.Errorf("F64: expected 2.718281828, got %f", results[0].F64)
	}

	// 第二行：NULL → 0
	if results[1].F32 != 0 {
		t.Errorf("F32: expected 0 (NULL), got %f", results[1].F32)
	}
	if results[1].F64 != 0 {
		t.Errorf("F64: expected 0 (NULL), got %f", results[1].F64)
	}
}

// TestSQLiteInteg_NullSafeField_BooleanType 验证 BOOLEAN 类型（SQLite 用 INTEGER 0/1 存储）的 NULL 安全扫描。
// SQLite 没有原生 BOOLEAN 类型，DECLARE BOOLEAN 实际使用 INTEGER 亲和性。
func TestSQLiteInteg_NullSafeField_BooleanType(t *testing.T) {
	db := openSQLiteTestDB(t)

	// 创建包含 BOOLEAN 类型字段的表（SQLite 会当作 INTEGER 处理）
	mustExec(t, db, `CREATE TABLE bool_test (
		id       INTEGER PRIMARY KEY AUTOINCREMENT,
		is_active  BOOLEAN,
		is_deleted BOOLEAN,
		is_valid   BOOLEAN NOT NULL DEFAULT 1
	)`)

	// 插入测试数据：TRUE/FALSE/NULL
	mustExec(t, db, `INSERT INTO bool_test (is_active, is_deleted, is_valid) VALUES (1, 0, 1)`)
	mustExec(t, db, `INSERT INTO bool_test (is_active, is_deleted, is_valid) VALUES (0, 1, 0)`)
	mustExec(t, db, `INSERT INTO bool_test (is_active, is_deleted, is_valid) VALUES (NULL, NULL, 1)`)

	// 测试非指针 bool 类型
	t.Run("NonPointer", func(t *testing.T) {
		type row struct {
			IsActive  bool `db:"is_active"`
			IsDeleted bool `db:"is_deleted"`
			IsValid   bool `db:"is_valid"`
		}

		var results []row
		var r row
		for err := range db.Builder().Table("bool_test").Select("is_active", "is_deleted", "is_valid").
			OrderBy("id", "ASC").Cursor(context.Background(), &r) {
			if err != nil {
				t.Fatalf("Cursor error: %v", err)
			}
			results = append(results, r)
		}

		if len(results) != 3 {
			t.Fatalf("expected 3 rows, got %d", len(results))
		}

		// 第一行：TRUE, FALSE, TRUE
		if !results[0].IsActive {
			t.Errorf("row[0].IsActive: expected true, got false")
		}
		if results[0].IsDeleted {
			t.Errorf("row[0].IsDeleted: expected false, got true")
		}
		if !results[0].IsValid {
			t.Errorf("row[0].IsValid: expected true, got false")
		}

		// 第二行：FALSE, TRUE, FALSE
		if results[1].IsActive {
			t.Errorf("row[1].IsActive: expected false, got true")
		}
		if !results[1].IsDeleted {
			t.Errorf("row[1].IsDeleted: expected true, got false")
		}
		if results[1].IsValid {
			t.Errorf("row[1].IsValid: expected false, got true")
		}

		// 第三行：NULL, NULL, TRUE → false, false, true
		if results[2].IsActive {
			t.Errorf("row[2].IsActive: expected false (NULL), got true")
		}
		if results[2].IsDeleted {
			t.Errorf("row[2].IsDeleted: expected false (NULL), got true")
		}
		if !results[2].IsValid {
			t.Errorf("row[2].IsValid: expected true, got false")
		}
	})

	// 测试指针 *bool 类型
	t.Run("Pointer", func(t *testing.T) {
		type row struct {
			IsActive  *bool `db:"is_active"`
			IsDeleted *bool `db:"is_deleted"`
			IsValid   *bool `db:"is_valid"`
		}

		var results []row
		var r row
		for err := range db.Builder().Table("bool_test").Select("is_active", "is_deleted", "is_valid").
			OrderBy("id", "ASC").Cursor(context.Background(), &r) {
			if err != nil {
				t.Fatalf("Cursor error: %v", err)
			}
			results = append(results, r)
		}

		if len(results) != 3 {
			t.Fatalf("expected 3 rows, got %d", len(results))
		}

		// 第一行：TRUE, FALSE, TRUE
		if results[0].IsActive == nil || !*results[0].IsActive {
			t.Errorf("row[0].IsActive: expected *true, got %v", results[0].IsActive)
		}
		if results[0].IsDeleted == nil || *results[0].IsDeleted {
			t.Errorf("row[0].IsDeleted: expected *false, got %v", results[0].IsDeleted)
		}
		if results[0].IsValid == nil || !*results[0].IsValid {
			t.Errorf("row[0].IsValid: expected *true, got %v", results[0].IsValid)
		}

		// 第二行：FALSE, TRUE, FALSE
		if results[1].IsActive == nil || *results[1].IsActive {
			t.Errorf("row[1].IsActive: expected *false, got %v", results[1].IsActive)
		}
		if results[1].IsDeleted == nil || !*results[1].IsDeleted {
			t.Errorf("row[1].IsDeleted: expected *true, got %v", results[1].IsDeleted)
		}
		if results[1].IsValid == nil || *results[1].IsValid {
			t.Errorf("row[1].IsValid: expected *false, got %v", results[1].IsValid)
		}

		// 第三行：NULL, NULL, TRUE → nil, nil, *true
		if results[2].IsActive != nil {
			t.Errorf("row[2].IsActive: expected nil (NULL), got %v", *results[2].IsActive)
		}
		if results[2].IsDeleted != nil {
			t.Errorf("row[2].IsDeleted: expected nil (NULL), got %v", *results[2].IsDeleted)
		}
		if results[2].IsValid == nil || !*results[2].IsValid {
			t.Errorf("row[2].IsValid: expected *true, got %v", results[2].IsValid)
		}
	})
}

// TestSQLiteInteg_NullSafeField_BlobType 验证 BLOB 类型的 NULL 安全扫描。
// BLOB 用于存储二进制数据（如图片、文件），在 Go 中对应 []byte。
func TestSQLiteInteg_NullSafeField_BlobType(t *testing.T) {
	db := openSQLiteTestDB(t)

	mustExec(t, db, `CREATE TABLE blob_test (
		id      INTEGER PRIMARY KEY AUTOINCREMENT,
		data    BLOB,
		thumbnail BLOB
	)`)

	// 插入测试数据：有值和 NULL
	binaryData := []byte{0x00, 0x01, 0x02, 0xFF, 0xFE, 0xFD}
	thumbnailData := []byte("thumbnail_bytes")
	mustExec(t, db, `INSERT INTO blob_test (data, thumbnail) VALUES (?, ?)`, binaryData, thumbnailData)
	mustExec(t, db, `INSERT INTO blob_test (data, thumbnail) VALUES (NULL, NULL)`)
	mustExec(t, db, `INSERT INTO blob_test (data, thumbnail) VALUES (?, NULL)`, []byte("only_data"))

	// 测试 []byte 类型（非指针）
	t.Run("ByteSlice", func(t *testing.T) {
		type row struct {
			Data      []byte `db:"data"`
			Thumbnail []byte `db:"thumbnail"`
		}

		var results []row
		var r row
		for err := range db.Builder().Table("blob_test").Select("data", "thumbnail").
			OrderBy("id", "ASC").Cursor(context.Background(), &r) {
			if err != nil {
				t.Fatalf("Cursor error: %v", err)
			}
			results = append(results, r)
		}

		if len(results) != 3 {
			t.Fatalf("expected 3 rows, got %d", len(results))
		}

		// 第一行：有值
		if len(results[0].Data) != len(binaryData) {
			t.Errorf("row[0].Data: expected %d bytes, got %d", len(binaryData), len(results[0].Data))
		}
		for i, b := range results[0].Data {
			if b != binaryData[i] {
				t.Errorf("row[0].Data[%d]: expected %x, got %x", i, binaryData[i], b)
			}
		}
		if string(results[0].Thumbnail) != "thumbnail_bytes" {
			t.Errorf("row[0].Thumbnail: expected 'thumbnail_bytes', got %q", results[0].Thumbnail)
		}

		// 第二行：NULL → nil 或空切片
		if results[1].Data != nil && len(results[1].Data) != 0 {
			t.Errorf("row[1].Data: expected nil or empty (NULL), got %v", results[1].Data)
		}
		if results[1].Thumbnail != nil && len(results[1].Thumbnail) != 0 {
			t.Errorf("row[1].Thumbnail: expected nil or empty (NULL), got %v", results[1].Thumbnail)
		}

		// 第三行：data 有值，thumbnail 为 NULL
		if string(results[2].Data) != "only_data" {
			t.Errorf("row[2].Data: expected 'only_data', got %q", results[2].Data)
		}
		if results[2].Thumbnail != nil && len(results[2].Thumbnail) != 0 {
			t.Errorf("row[2].Thumbnail: expected nil or empty (NULL), got %v", results[2].Thumbnail)
		}
	})
}

// TestSQLiteInteg_ScanNumericToString 验证 SQLite 数值列（驱动返回 int64）
// 扫描到 string 字段时得到数字字符串而非字符码。
func TestSQLiteInteg_ScanNumericToString(t *testing.T) {
	db := openSQLiteTestDB(t)
	mustExec(t, db, `CREATE TABLE num_str_test (id INTEGER PRIMARY KEY AUTOINCREMENT, v INTEGER)`)
	mustExec(t, db, `INSERT INTO num_str_test (v) VALUES (123)`)

	var r struct {
		V string `db:"v"`
	}
	err := db.Builder().
		Table("num_str_test").
		Select("v").
		First(context.Background(), &r)
	assertNoError(t, err)
	if r.V != "123" {
		t.Errorf("expected \"123\", got %q", r.V)
	}
}

// TestSQLiteInteg_ScanJsonToIntSlice 验证 JSON 列扫描到 []int 字段：
// BLOB 列（驱动返回 []byte）与 TEXT 列（驱动返回 string）都应正确反序列化。
func TestSQLiteInteg_ScanJsonToIntSlice(t *testing.T) {
	db := openSQLiteTestDB(t)
	mustExec(t, db, `CREATE TABLE json_arr_test (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		arr_blob BLOB,
		arr_text TEXT
	)`)
	// [1,2,3] 的十六进制：5B 31 2C 32 2C 33 5D
	mustExec(t, db, `INSERT INTO json_arr_test (arr_blob, arr_text) VALUES (X'5B312C322C335D', '[1,2,3]')`)

	var r struct {
		ArrBlob []int `db:"arr_blob"`
		ArrText []int `db:"arr_text"`
	}
	err := db.Builder().
		Table("json_arr_test").
		Select("arr_blob", "arr_text").
		First(context.Background(), &r)
	assertNoError(t, err)
	if len(r.ArrBlob) != 3 || r.ArrBlob[0] != 1 || r.ArrBlob[2] != 3 {
		t.Errorf("arr_blob: expected [1 2 3], got %v", r.ArrBlob)
	}
	if len(r.ArrText) != 3 || r.ArrText[0] != 1 || r.ArrText[2] != 3 {
		t.Errorf("arr_text: expected [1 2 3], got %v", r.ArrText)
	}
}

// TestSQLiteInteg_TableMixedCaseAlias 验证混合大小写表别名（"users As u"）
// 能被正确编译为 "users" AS "u" 并在真实数据库上执行（ZCDB-01 回归锁定：
// 修复前 PostgreSQL 方言漏判混合大小写，编译出单个含空格的错误标识符；
// SQLite 实现本就正确，本用例在真实执行层固化三方言一致的别名语义）。
func TestSQLiteInteg_TableMixedCaseAlias(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	// 混合大小写别名 + 别名列引用，端到端执行
	// （预置 5 行中 eve 的 age 为 NULL，age > 0 命中 4 行）
	count, err := db.Builder().Table("users As u").Where("u.age", ">", 0).Count(context.Background())
	if err != nil {
		t.Fatalf("mixed-case alias query failed: %v", err)
	}
	if count != 4 {
		t.Errorf("expected 4 rows via alias query, got %d", count)
	}

	// 编译产物断言：别名被拆分包裹而非整体包裹
	sqlStr, _, err := db.Builder().Table("users As u").ToSelect()
	if err != nil {
		t.Fatalf("ToSelect failed: %v", err)
	}
	if !strings.Contains(sqlStr, `"users" AS "u"`) {
		t.Errorf("expected %q in SQL, got: %s", `"users" AS "u"`, sqlStr)
	}
}

// TestSQLiteInteg_ScanTextToInt8Overflow 验证文本存储的数字扫入小位宽整型字段时
// 溢出直接报错而非静默截断（ZCDB-08 回归锁定：修复前 "300" 扫入 int8 被 Convert
// 静默截断为 44）。采用集成测试：真实数据库 TEXT 列 → 扫描链路端到端验证。
func TestSQLiteInteg_ScanTextToInt8Overflow(t *testing.T) {
	db := openSQLiteTestDB(t)
	mustExec(t, db, `CREATE TABLE metrics (
		id  INTEGER PRIMARY KEY,
		val TEXT
	)`)
	mustExec(t, db, `INSERT INTO metrics (id, val) VALUES (1, '300'), (2, '42'), (3, '-1')`)

	// 位宽范围内：正常扫描
	type rowOK struct {
		ID  int  `db:"id"`
		Val int8 `db:"val"`
	}
	var ok rowOK
	if err := db.Builder().Table("metrics").Where("id", "=", 2).First(context.Background(), &ok); err != nil {
		t.Fatalf("in-range scan failed: %v", err)
	}
	if ok.Val != 42 {
		t.Errorf("expected val=42, got %d", ok.Val)
	}

	// int8 溢出（300 > 127）：应报错而非静默截断为 44
	var overflow rowOK
	err := db.Builder().Table("metrics").Where("id", "=", 1).First(context.Background(), &overflow)
	if err == nil {
		t.Fatalf("overflow scan 应报错，实际静默截断为 val=%d", overflow.Val)
	}
	if !strings.Contains(err.Error(), "cannot convert") {
		t.Errorf("expected 'cannot convert' in error, got: %v", err)
	}

	// uint8 负数（-1 不可转 uint）：同样报错
	type rowUint struct {
		ID  int   `db:"id"`
		Val uint8 `db:"val"`
	}
	var neg rowUint
	err = db.Builder().Table("metrics").Where("id", "=", 3).First(context.Background(), &neg)
	if err == nil {
		t.Fatalf("negative-to-uint scan 应报错，实际静默截断为 val=%d", neg.Val)
	}
	if !strings.Contains(err.Error(), "cannot convert") {
		t.Errorf("expected 'cannot convert' in error, got: %v", err)
	}
}

// TestSQLiteInteg_EmbeddedShadowScanOuterWins 验证扫描列映射的「外层优先」：
// 外层字段与嵌入字段同名列时，值写入外层字段，嵌入字段保持零值。
func TestSQLiteInteg_EmbeddedShadowScanOuterWins(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type base struct {
		Name string `db:"name"`
	}
	type outerFirst struct {
		Name string `db:"name"`
		base
	}
	type embedFirst struct {
		base
		Name string `db:"name"`
	}

	var of outerFirst
	if err := db.Builder().Table("users").Select("name").Where("id", "=", 1).
		First(context.Background(), &of); err != nil {
		t.Fatalf("outerFirst First error: %v", err)
	}
	if of.Name != "alice" {
		t.Errorf("外层字段应收到值 alice，实际 %q", of.Name)
	}
	if of.base.Name != "" {
		t.Errorf("嵌入字段不应收到值，实际 %q", of.base.Name)
	}

	var ef embedFirst
	if err := db.Builder().Table("users").Select("name").Where("id", "=", 1).
		First(context.Background(), &ef); err != nil {
		t.Fatalf("embedFirst First error: %v", err)
	}
	if ef.Name != "alice" {
		t.Errorf("外层字段应收到值 alice，实际 %q", ef.Name)
	}
	if ef.base.Name != "" {
		t.Errorf("嵌入字段不应收到值，实际 %q", ef.base.Name)
	}
}

// TestSQLiteInteg_EmbeddedShadowInsertOuterWins 验证 Insert 字段提取的「外层优先」：
// 同名列去重后仅保留外层字段，只写一列且值取自外层。
func TestSQLiteInteg_EmbeddedShadowInsertOuterWins(t *testing.T) {
	db := openSQLiteTestDB(t)
	setupSQLiteUsersTable(t, db)

	type base struct {
		Name string `db:"name"`
	}
	type outer struct {
		Name string `db:"name"`
		base
	}

	if _, err := db.Builder().Table("users").
		Insert(context.Background(), outer{Name: "outer_name", base: base{Name: "inner_name"}}); err != nil {
		t.Fatalf("Insert error: %v", err)
	}

	type row struct {
		Name string `db:"name"`
	}
	var r row
	if err := db.Builder().Table("users").Where("name", "=", "outer_name").
		First(context.Background(), &r); err != nil {
		t.Fatalf("回读 outer_name error: %v", err)
	}
	if r.Name != "outer_name" {
		t.Errorf("期望写入 outer_name，实际 %q", r.Name)
	}
	exists, err := db.Builder().Table("users").Where("name", "=", "inner_name").Exists(context.Background())
	if err != nil {
		t.Fatalf("Exists error: %v", err)
	}
	if exists {
		t.Error("嵌入字段的值不应被写入")
	}
}
