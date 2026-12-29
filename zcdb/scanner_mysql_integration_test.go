// 本文件为 MySQL 集成测试——Scanner 与字段映射。
// 测试需真实数据库连接，连接与建表 helper 见 testhelpers_mysql_test.go。
package zcdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

// TestMySQLInteg_ScanStructPtrSlice 验证 ScanStruct 支持 *[]*struct 指针切片。
func TestMySQLInteg_ScanStructPtrSlice(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type row struct {
		Name string `db:"name"`
	}
	var rows []*row
	err := db.Builder().Table("users").Select("name").OrderBy("id", "ASC").Find(context.Background(), &rows)
	if err != nil {
		t.Fatalf("Find with *[]*struct error: %v", err)
	}
	if len(rows) != 5 {
		t.Errorf("expected 5 rows, got %d", len(rows))
	}
	if rows[0].Name != "alice" {
		t.Errorf("expected alice, got %s", rows[0].Name)
	}
}

// TestMySQLInteg_ScanStructNonStruct 验证 ScanStruct 传入非结构体目标时返回错误。
func TestMySQLInteg_ScanStructNonStruct(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	// 传入 *int 而非 *struct，应返回错误
	var n int
	err := db.Builder().Table("users").Select("name").Limit(1).First(context.Background(), &n)
	if err == nil {
		t.Error("expected error for non-struct dest, got nil")
	}
}

// TestMySQLInteg_ScanAllRowsNonStruct 验证 Find 传入非结构体切片时返回错误。
func TestMySQLInteg_ScanAllRowsNonStruct(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	// 传入 []int 而非 []struct，应返回错误
	var nums []int
	err := db.Builder().Table("users").Select("name").Find(context.Background(), &nums)
	if err == nil {
		t.Error("expected error for non-struct slice dest, got nil")
	}
}

// TestMySQLInteg_NullSafeField_NumericTypes 验证数值类型的 NULL 安全扫描。
// 覆盖：TINYINT, SMALLINT, MEDIUMINT, INT, BIGINT, FLOAT, DOUBLE, DECIMAL, BIT
func TestMySQLInteg_NullSafeField_NumericTypes(t *testing.T) {
	db := openMySQLTestDB(t)

	// 创建包含所有数值类型的表
	mustExec(t, db, `CREATE TABLE numeric_test (
		id       INT AUTO_INCREMENT PRIMARY KEY,
		-- 整数类型
		tiny_val TINYINT,
		small_val SMALLINT,
		med_val  MEDIUMINT,
		int_val  INT,
		big_val  BIGINT,
		-- 无符号整数
		utiny_val TINYINT UNSIGNED,
		ubig_val  BIGINT UNSIGNED,
		-- 浮点类型
		float_val FLOAT,
		double_val DOUBLE,
		-- 精确小数
		decimal_val DECIMAL(10,2),
		-- 位字段
		bit_val  BIT(8)
	)`)

	// 插入有值行和 NULL 行
	mustExec(t, db, `INSERT INTO numeric_test (tiny_val, small_val, med_val, int_val, big_val,
		utiny_val, ubig_val, float_val, double_val, decimal_val, bit_val)
		VALUES (127, 32767, 8388607, 2147483647, 9223372036854775807,
			255, 18446744073709551615, 3.14, 2.718281828, 99999.99, B'10101010')`)
	mustExec(t, db, `INSERT INTO numeric_test (tiny_val, small_val, med_val, int_val, big_val,
		utiny_val, ubig_val, float_val, double_val, decimal_val, bit_val)
		VALUES (NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)

	type numericRow struct {
		ID      int     `db:"id"`
		Tiny    int8    `db:"tiny_val"`
		Small   int16   `db:"small_val"`
		Med     int32   `db:"med_val"`
		Int     int     `db:"int_val"`
		Big     int64   `db:"big_val"`
		UTiny   uint8   `db:"utiny_val"`
		UBig    uint64  `db:"ubig_val"`
		Float   float32 `db:"float_val"`
		Double  float64 `db:"double_val"`
		Decimal float64 `db:"decimal_val"`
		Bit     []byte  `db:"bit_val"`
	}

	var results []numericRow
	err := db.Builder().Table("numeric_test").
		Select("id", "tiny_val", "small_val", "med_val", "int_val", "big_val",
			"utiny_val", "ubig_val", "float_val", "double_val", "decimal_val", "bit_val").
		OrderBy("id", "ASC").
		Find(context.Background(), &results)
	if err != nil {
		t.Fatalf("Find error: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(results))
	}

	// 验证有值行
	r := results[0]
	if r.Tiny != 127 {
		t.Errorf("Tiny: expected 127, got %d", r.Tiny)
	}
	if r.Small != 32767 {
		t.Errorf("Small: expected 32767, got %d", r.Small)
	}
	if r.Big != 9223372036854775807 {
		t.Errorf("Big: expected max int64, got %d", r.Big)
	}
	if r.UTiny != 255 {
		t.Errorf("UTiny: expected 255, got %d", r.UTiny)
	}
	if r.Double != 2.718281828 {
		t.Errorf("Double: expected 2.718281828, got %f", r.Double)
	}
	if r.Decimal != 99999.99 {
		t.Errorf("Decimal: expected 99999.99, got %f", r.Decimal)
	}

	// 验证 NULL 行（非指针类型应为零值）
	nullRow := results[1]
	if nullRow.Tiny != 0 {
		t.Errorf("NULL Tiny: expected 0, got %d", nullRow.Tiny)
	}
	if nullRow.Big != 0 {
		t.Errorf("NULL Big: expected 0, got %d", nullRow.Big)
	}
	if nullRow.Double != 0 {
		t.Errorf("NULL Double: expected 0, got %f", nullRow.Double)
	}
}

// TestMySQLInteg_NullSafeField_DateTimeTypes 验证日期时间类型的 NULL 安全扫描。
// 覆盖：DATE, TIME, DATETIME, TIMESTAMP, YEAR
func TestMySQLInteg_NullSafeField_DateTimeTypes(t *testing.T) {
	db := openMySQLTestDB(t)

	mustExec(t, db, `CREATE TABLE datetime_test (
		id         INT AUTO_INCREMENT PRIMARY KEY,
		date_val   DATE,
		time_val   TIME,
		datetime_val DATETIME,
		timestamp_val TIMESTAMP NULL DEFAULT NULL,
		year_val   YEAR
	)`)

	// 插入有值行和 NULL 行
	mustExec(t, db, `INSERT INTO datetime_test (date_val, time_val, datetime_val, timestamp_val, year_val)
		VALUES ('2024-06-15', '14:30:00', '2024-06-15 14:30:00', '2024-06-15 14:30:00', 2024)`)
	mustExec(t, db, `INSERT INTO datetime_test (date_val, time_val, datetime_val, timestamp_val, year_val)
		VALUES (NULL, NULL, NULL, NULL, NULL)`)

	type datetimeRow struct {
		ID        int    `db:"id"`
		Date      string `db:"date_val"`
		Time      string `db:"time_val"`
		DateTime  string `db:"datetime_val"`
		Timestamp string `db:"timestamp_val"`
		Year      int    `db:"year_val"`
	}

	var results []datetimeRow
	err := db.Builder().Table("datetime_test").
		Select("id", "date_val", "time_val", "datetime_val", "timestamp_val", "year_val").
		OrderBy("id", "ASC").
		Find(context.Background(), &results)
	if err != nil {
		t.Fatalf("Find error: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(results))
	}

	// 验证有值行
	r := results[0]
	if r.Date != "2024-06-15T00:00:00+08:00" {
		t.Errorf("Date: expected 2024-06-15T00:00:00+08:00, got %s", r.Date)
	}
	if r.Time != "14:30:00" {
		t.Errorf("Time: expected 14:30:00, got %s", r.Time)
	}
	if r.Year != 2024 {
		t.Errorf("Year: expected 2024, got %d", r.Year)
	}

	// 验证 NULL 行
	nullRow := results[1]
	if nullRow.Date != "" {
		t.Errorf("NULL Date: expected empty, got %s", nullRow.Date)
	}
	if nullRow.Year != 0 {
		t.Errorf("NULL Year: expected 0, got %d", nullRow.Year)
	}
}

// TestMySQLInteg_NullSafeField_StringTypes 验证字符串类型的 NULL 安全扫描。
// 覆盖：CHAR, VARCHAR, TINYTEXT, TEXT, MEDIUMTEXT, LONGTEXT, ENUM, SET, JSON
func TestMySQLInteg_NullSafeField_StringTypes(t *testing.T) {
	db := openMySQLTestDB(t)

	mustExec(t, db, `CREATE TABLE string_test (
		id          INT AUTO_INCREMENT PRIMARY KEY,
		char_val    CHAR(10),
		varchar_val VARCHAR(100),
		tinytext_val TINYTEXT,
		text_val    TEXT,
		mediumtext_val MEDIUMTEXT,
		longtext_val LONGTEXT,
		enum_val    ENUM('small', 'medium', 'large'),
		set_val     SET('a', 'b', 'c'),
		json_val    JSON
	)`)

	// 插入有值行和 NULL 行
	mustExec(t, db, `INSERT INTO string_test (char_val, varchar_val, tinytext_val, text_val,
		mediumtext_val, longtext_val, enum_val, set_val, json_val)
		VALUES ('hello', 'world', 'tiny text', 'normal text', 'medium text', 'long text',
			'medium', 'a,b', '{"key": "value"}')`)
	mustExec(t, db, `INSERT INTO string_test (char_val, varchar_val, tinytext_val, text_val,
		mediumtext_val, longtext_val, enum_val, set_val, json_val)
		VALUES (NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)

	type stringRow struct {
		ID         int    `db:"id"`
		Char       string `db:"char_val"`
		Varchar    string `db:"varchar_val"`
		TinyText   string `db:"tinytext_val"`
		Text       string `db:"text_val"`
		MediumText string `db:"mediumtext_val"`
		LongText   string `db:"longtext_val"`
		Enum       string `db:"enum_val"`
		Set        string `db:"set_val"`
		JSON       string `db:"json_val"`
	}

	var results []stringRow
	err := db.Builder().Table("string_test").
		Select("id", "char_val", "varchar_val", "tinytext_val", "text_val",
			"mediumtext_val", "longtext_val", "enum_val", "set_val", "json_val").
		OrderBy("id", "ASC").
		Find(context.Background(), &results)
	if err != nil {
		t.Fatalf("Find error: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(results))
	}

	// 验证有值行
	r := results[0]
	if r.Char != "hello" {
		t.Errorf("Char: expected hello, got %s", r.Char)
	}
	if r.Varchar != "world" {
		t.Errorf("Varchar: expected world, got %s", r.Varchar)
	}
	if r.Enum != "medium" {
		t.Errorf("Enum: expected medium, got %s", r.Enum)
	}
	if r.Set != "a,b" {
		t.Errorf("Set: expected a,b, got %s", r.Set)
	}

	// 验证 NULL 行
	nullRow := results[1]
	if nullRow.Varchar != "" {
		t.Errorf("NULL Varchar: expected empty, got %s", nullRow.Varchar)
	}
	if nullRow.Enum != "" {
		t.Errorf("NULL Enum: expected empty, got %s", nullRow.Enum)
	}
}

// TestMySQLInteg_NullSafeField_BinaryTypes 验证二进制类型的 NULL 安全扫描。
// 覆盖：BINARY, VARBINARY, TINYBLOB, BLOB, MEDIUMBLOB, LONGBLOB
func TestMySQLInteg_NullSafeField_BinaryTypes(t *testing.T) {
	db := openMySQLTestDB(t)

	mustExec(t, db, `CREATE TABLE binary_test (
		id           INT AUTO_INCREMENT PRIMARY KEY,
		binary_val   BINARY(16),
		varbinary_val VARBINARY(100),
		tinyblob_val TINYBLOB,
		blob_val     BLOB,
		mediumblob_val MEDIUMBLOB,
		longblob_val LONGBLOB
	)`)

	// 插入有值行和 NULL 行
	binaryData := []byte{0x00, 0x01, 0x02, 0xFF, 0xFE, 0xFD}
	mustExec(t, db, `INSERT INTO binary_test (binary_val, varbinary_val, tinyblob_val, blob_val, mediumblob_val, longblob_val)
		VALUES (?, ?, ?, ?, ?, ?)`, binaryData, binaryData, binaryData, binaryData, binaryData, binaryData)
	mustExec(t, db, `INSERT INTO binary_test (binary_val, varbinary_val, tinyblob_val, blob_val, mediumblob_val, longblob_val)
		VALUES (NULL, NULL, NULL, NULL, NULL, NULL)`)

	type binaryRow struct {
		ID         int    `db:"id"`
		Binary     []byte `db:"binary_val"`
		Varbinary  []byte `db:"varbinary_val"`
		TinyBlob   []byte `db:"tinyblob_val"`
		Blob       []byte `db:"blob_val"`
		MediumBlob []byte `db:"mediumblob_val"`
		LongBlob   []byte `db:"longblob_val"`
	}

	var results []binaryRow
	err := db.Builder().Table("binary_test").
		Select("id", "binary_val", "varbinary_val", "tinyblob_val", "blob_val", "mediumblob_val", "longblob_val").
		OrderBy("id", "ASC").
		Find(context.Background(), &results)
	if err != nil {
		t.Fatalf("Find error: %v", err)
	}

	if len(results) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(results))
	}

	// 验证有值行
	r := results[0]
	if len(r.Blob) != len(binaryData) {
		t.Errorf("Blob: expected length %d, got %d", len(binaryData), len(r.Blob))
	}

	// 验证 NULL 行
	nullRow := results[1]
	if nullRow.Blob != nil {
		t.Errorf("NULL Blob: expected nil, got %v", nullRow.Blob)
	}
}

// TestMySQLInteg_NullSafeField_BooleanType 验证 BOOLEAN 类型的 NULL 安全扫描。
// MySQL 的 BOOLEAN 实际是 TINYINT(1) 的别名。
func TestMySQLInteg_NullSafeField_BooleanType(t *testing.T) {
	db := openMySQLTestDB(t)

	mustExec(t, db, `CREATE TABLE bool_test (
		id         INT AUTO_INCREMENT PRIMARY KEY,
		is_active  BOOLEAN,
		is_deleted BOOLEAN,
		is_valid   BOOLEAN NOT NULL DEFAULT TRUE
	)`)

	// 插入 TRUE/FALSE/NULL
	mustExec(t, db, `INSERT INTO bool_test (is_active, is_deleted, is_valid) VALUES (TRUE, FALSE, TRUE)`)
	mustExec(t, db, `INSERT INTO bool_test (is_active, is_deleted, is_valid) VALUES (FALSE, TRUE, FALSE)`)
	mustExec(t, db, `INSERT INTO bool_test (is_active, is_deleted, is_valid) VALUES (NULL, NULL, TRUE)`)

	type boolRow struct {
		ID        int  `db:"id"`
		IsActive  bool `db:"is_active"`
		IsDeleted bool `db:"is_deleted"`
		IsValid   bool `db:"is_valid"`
	}

	var results []boolRow
	err := db.Builder().Table("bool_test").
		Select("id", "is_active", "is_deleted", "is_valid").
		OrderBy("id", "ASC").
		Find(context.Background(), &results)
	if err != nil {
		t.Fatalf("Find error: %v", err)
	}

	if len(results) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(results))
	}

	// 验证 TRUE 行
	if !results[0].IsActive {
		t.Errorf("row[0].IsActive: expected true, got false")
	}
	if results[0].IsDeleted {
		t.Errorf("row[0].IsDeleted: expected false, got true")
	}

	// 验证 FALSE 行
	if results[1].IsActive {
		t.Errorf("row[1].IsActive: expected false, got true")
	}
	if !results[1].IsDeleted {
		t.Errorf("row[1].IsDeleted: expected true, got false")
	}

	// 验证 NULL 行（非指针应为零值 false）
	if results[2].IsActive {
		t.Errorf("row[2].IsActive: expected false (NULL), got true")
	}
}

// TestMySQLInteg_NullSafeField_JSONConversions 验证 JSON 类型可以转换到多种 Go 类型。
// 覆盖：[]byte、json.RawMessage、map[string]any、自定义结构体
func TestMySQLInteg_NullSafeField_JSONConversions(t *testing.T) {
	db := openMySQLTestDB(t)

	mustExec(t, db, `CREATE TABLE json_conv_test (
		id       INT AUTO_INCREMENT PRIMARY KEY,
		json_val JSON
	)`)

	mustExec(t, db, `INSERT INTO json_conv_test (json_val) VALUES ('{"name":"alice","age":25}')`)
	mustExec(t, db, `INSERT INTO json_conv_test (json_val) VALUES (NULL)`)

	// 测试 1: JSON → []byte
	t.Run("JSON_to_[]byte", func(t *testing.T) {
		type row struct {
			ID   int    `db:"id"`
			Data []byte `db:"json_val"`
		}
		var results []row
		err := db.Builder().Table("json_conv_test").Select("id", "json_val").
			OrderBy("id", "ASC").Find(context.Background(), &results)
		if err != nil {
			t.Fatalf("Find error: %v", err)
		}
		if len(results[0].Data) == 0 {
			t.Errorf("expected non-empty []byte, got empty")
		}
		if results[1].Data != nil {
			t.Errorf("NULL: expected nil, got %v", results[1].Data)
		}
	})

	// 测试 2: JSON → json.RawMessage
	t.Run("JSON_to_RawMessage", func(t *testing.T) {
		type row struct {
			ID   int             `db:"id"`
			Data json.RawMessage `db:"json_val"`
		}
		var results []row
		err := db.Builder().Table("json_conv_test").Select("id", "json_val").
			OrderBy("id", "ASC").Find(context.Background(), &results)
		if err != nil {
			t.Fatalf("Find error: %v", err)
		}
		if len(results[0].Data) == 0 {
			t.Errorf("expected non-empty RawMessage, got empty")
		}
		if results[1].Data != nil {
			t.Errorf("NULL: expected nil, got %v", results[1].Data)
		}
	})

	// 测试 3: JSON → map[string]any
	t.Run("JSON_to_map", func(t *testing.T) {
		type row struct {
			ID   int            `db:"id"`
			Data map[string]any `db:"json_val"`
		}
		var results []row
		err := db.Builder().Table("json_conv_test").Select("id", "json_val").
			OrderBy("id", "ASC").Find(context.Background(), &results)
		if err != nil {
			t.Fatalf("Find error: %v", err)
		}
		if results[0].Data["name"] != "alice" {
			t.Errorf("expected name=alice, got %v", results[0].Data["name"])
		}
		if results[1].Data != nil {
			t.Errorf("NULL: expected nil map, got %v", results[1].Data)
		}
	})

	// 测试 4: JSON → 自定义结构体
	t.Run("JSON_to_struct", func(t *testing.T) {
		type Person struct {
			Name string `json:"name"`
			Age  int    `json:"age"`
		}
		type row struct {
			ID   int    `db:"id"`
			Data Person `db:"json_val"`
		}
		var results []row
		err := db.Builder().Table("json_conv_test").Select("id", "json_val").
			OrderBy("id", "ASC").Find(context.Background(), &results)
		if err != nil {
			t.Fatalf("Find error: %v", err)
		}
		if results[0].Data.Name != "alice" {
			t.Errorf("expected name=alice, got %s", results[0].Data.Name)
		}
		if results[0].Data.Age != 25 {
			t.Errorf("expected age=25, got %d", results[0].Data.Age)
		}
		if results[1].Data.Name != "" {
			t.Errorf("NULL: expected zero struct, got %+v", results[1].Data)
		}
	})

	// 测试 5: JSON → *结构体（字段本身是指针）
	t.Run("JSON_to_ptr_struct", func(t *testing.T) {
		type Person struct {
			Name string `json:"name"`
			Age  int    `json:"age"`
		}
		type row struct {
			ID   int     `db:"id"`
			Data *Person `db:"json_val"`
		}
		var results []row
		err := db.Builder().Table("json_conv_test").Select("id", "json_val").
			OrderBy("id", "ASC").Find(context.Background(), &results)
		if err != nil {
			t.Fatalf("Find error: %v", err)
		}
		if results[0].Data == nil {
			t.Fatalf("expected non-nil *Person")
		}
		if results[0].Data.Name != "alice" {
			t.Errorf("expected name=alice, got %s", results[0].Data.Name)
		}
		if results[0].Data.Age != 25 {
			t.Errorf("expected age=25, got %d", results[0].Data.Age)
		}
		// NULL 行：指针应为 nil
		if results[1].Data != nil {
			t.Errorf("NULL: expected nil *Person, got %+v", results[1].Data)
		}
	})

	// 测试 6: JSON → 结构体含嵌套指针结构体字段
	t.Run("JSON_to_nested_ptr_struct", func(t *testing.T) {
		type Address struct {
			City string `json:"city"`
		}
		type Person struct {
			Name    string   `json:"name"`
			Age     int      `json:"age"`
			Address *Address `json:"address"`
		}
		// 插入含嵌套对象的数据
		mustExec(t, db, `INSERT INTO json_conv_test (json_val) VALUES ('{"name":"charlie","age":35,"address":{"city":"Shanghai"}}')`)
		type row struct {
			ID   int    `db:"id"`
			Data Person `db:"json_val"`
		}
		var results []row
		err := db.Builder().Table("json_conv_test").Select("id", "json_val").
			OrderBy("id", "ASC").Find(context.Background(), &results)
		if err != nil {
			t.Fatalf("Find error: %v", err)
		}
		// 第三行是嵌套数据
		r := results[2]
		if r.Data.Name != "charlie" {
			t.Errorf("expected name=charlie, got %s", r.Data.Name)
		}
		if r.Data.Address == nil {
			t.Fatalf("expected non-nil Address")
		}
		if r.Data.Address.City != "Shanghai" {
			t.Errorf("expected city=Shanghai, got %s", r.Data.Address.City)
		}
		// 第一行没有 address 字段，嵌套指针应为 nil
		if results[0].Data.Address != nil {
			t.Errorf("expected nil Address for row without address, got %+v", results[0].Data.Address)
		}
	})
}

// TestMySQLInteg_EmbeddedShadowScanOuterWins 验证扫描列映射的「外层优先」：
// 外层字段与嵌入字段同名列时，值写入外层字段，嵌入字段保持零值。
func TestMySQLInteg_EmbeddedShadowScanOuterWins(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type base struct {
		Name string `db:"name"`
	}
	// 外层字段声明在前
	type outerFirst struct {
		Name string `db:"name"`
		base
	}
	// 嵌入字段声明在前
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

// TestMySQLInteg_EmbeddedShadowInsertOuterWins 验证 Insert 字段提取的「外层优先」：
// 同名列去重后仅保留外层字段，只写一列且值取自外层。
func TestMySQLInteg_EmbeddedShadowInsertOuterWins(t *testing.T) {
	db := openMySQLTestDB(t)
	setupMySQLUsersTable(t, db)

	type base struct {
		Name string `db:"name"`
	}
	type outer struct {
		Name string `db:"name"`
		base
	}

	// 修复前：同名「name」列被追加两次，SQL 报「column specified twice」；
	// 修复后：去重只保留外层字段，写入 outer_name。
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

// TestMySQLInteg_NullSafeField_TextToTime 验证驱动以文本返回时间列时仍能扫入 time.Time：
// 用 parseTime=false 的连接读取 DATE/DATETIME/TIMESTAMP（驱动返回 []byte），
// 以及始终以文本返回的 TIME 列。这是「表设计了时间列，不因驱动未主动返回 time.Time 而无法映射」的回归。
// 用例先断言驱动确实返回文本（前提校验），避免驱动行为变化后测试退化为空转。
func TestMySQLInteg_NullSafeField_TextToTime(t *testing.T) {
	db := openMySQLTestDB(t)
	mustExec(t, db, `CREATE TABLE text_time_test (
		id            INT AUTO_INCREMENT PRIMARY KEY,
		date_val      DATE,
		datetime_val  DATETIME,
		timestamp_val TIMESTAMP NULL,
		time_val      TIME
	)`)
	t.Cleanup(func() {
		_, _ = db.Exec(context.Background(), "DROP TABLE IF EXISTS text_time_test")
	})
	mustExec(t, db, `INSERT INTO text_time_test (date_val, datetime_val, timestamp_val, time_val)
		VALUES ('2024-06-15', '2024-06-15 14:30:00', '2024-06-15 14:30:00', '14:30:00')`)

	// parseTime=false：DATE/DATETIME/TIMESTAMP/TIME 均按文本返回
	dsn := mysqlTestDatabaseDSN(t, false, "Local")
	raw, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("打开 parseTime=false 连接失败: %v", err)
	}
	defer closeTestResource(t, "parseTime=false DB", raw.Close)
	ctx := context.Background()
	if err := raw.PingContext(ctx); err != nil {
		t.Fatalf("parseTime=false 连接 Ping 失败: %v", err)
	}

	// 前提校验：确认驱动真的以文本（[]byte）返回各时间列
	premise, err := raw.QueryContext(ctx, "SELECT date_val, datetime_val, timestamp_val, time_val FROM text_time_test")
	if err != nil {
		t.Fatalf("前提查询失败: %v", err)
	}
	var rawDate, rawDateTime, rawTimestamp, rawTime any
	if !premise.Next() {
		_ = premise.Close()
		t.Fatal("前提查询无结果行")
	}
	if err := premise.Scan(&rawDate, &rawDateTime, &rawTimestamp, &rawTime); err != nil {
		_ = premise.Close()
		t.Fatalf("前提扫描失败: %v", err)
	}
	if err := premise.Close(); err != nil {
		t.Fatalf("关闭前提结果集失败: %v", err)
	}
	for name, v := range map[string]any{
		"DATE": rawDate, "DATETIME": rawDateTime, "TIMESTAMP": rawTimestamp, "TIME": rawTime,
	} {
		if _, ok := v.([]byte); !ok {
			t.Fatalf("驱动未按文本返回 %s: %T", name, v)
		}
	}

	rows, err := raw.QueryContext(ctx, "SELECT date_val, datetime_val, timestamp_val, time_val FROM text_time_test")
	if err != nil {
		t.Fatalf("查询 text_time_test 失败: %v", err)
	}
	var got struct {
		Date      time.Time `db:"date_val"`
		DateTime  time.Time `db:"datetime_val"`
		Timestamp time.Time `db:"timestamp_val"`
		Time      time.Time `db:"time_val"`
	}
	if err := ScanStruct(rows, &got, nil); err != nil {
		_ = rows.Close()
		t.Fatalf("文本时间 → time.Time 扫描失败: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("关闭结果集失败: %v", err)
	}

	wantDate := time.Date(2024, 6, 15, 0, 0, 0, 0, time.UTC)
	wantDateTime := time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)
	wantTime := time.Date(0, 1, 1, 14, 30, 0, 0, time.UTC)
	if !got.Date.Equal(wantDate) {
		t.Errorf("date_val = %v, want %v", got.Date, wantDate)
	}
	if !got.DateTime.Equal(wantDateTime) {
		t.Errorf("datetime_val = %v, want %v", got.DateTime, wantDateTime)
	}
	if !got.Timestamp.Equal(wantDateTime) {
		t.Errorf("timestamp_val = %v, want %v", got.Timestamp, wantDateTime)
	}
	if !got.Time.Equal(wantTime) {
		t.Errorf("time_val = %v, want %v", got.Time, wantTime)
	}
}

// TestMySQLInteg_NullSafeField_ZeroDateToZeroTime 锁定 MySQL 零日期行为与驱动一致：
// 无论 parseTime 开关，DATE/DATETIME/TIMESTAMP 的 0000-00-00[ 00:00:00] 都扫描为 time.Time{}。
// 建表与写入需要放宽 sql_mode（默认的 NO_ZERO_DATE/严格模式会拒绝零日期），
// 因此固定到同一连接执行全部语句。
func TestMySQLInteg_NullSafeField_ZeroDateToZeroTime(t *testing.T) {
	openMySQLTestDB(t) // 确保测试库存在并清理旧表
	ctx := context.Background()
	for _, tc := range []struct{ name, dsn string }{
		{"parseTime=false（文本解析路径）", mysqlTestDatabaseDSN(t, false, "Local")},
		{"parseTime=true（驱动解析路径）", mysqlTestDatabaseDSN(t, true, "Local")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("mysql", tc.dsn)
			if err != nil {
				t.Fatalf("打开连接失败: %v", err)
			}
			defer closeTestResource(t, "zero date DB", db.Close)
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("获取固定连接失败: %v", err)
			}
			defer closeTestResource(t, "zero date conn", conn.Close)
			if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode = ''"); err != nil {
				t.Fatalf("放宽 sql_mode 失败: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS zero_date_test"); err != nil {
				t.Fatalf("清理零日期表失败: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "CREATE TABLE zero_date_test (d DATE, dt DATETIME, ts TIMESTAMP NULL)"); err != nil {
				t.Fatalf("创建零日期表失败: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "INSERT INTO zero_date_test VALUES ('0000-00-00', '0000-00-00 00:00:00', '0000-00-00 00:00:00')"); err != nil {
				t.Fatalf("写入零日期失败: %v", err)
			}
			rows, err := conn.QueryContext(ctx, "SELECT d, dt, ts FROM zero_date_test")
			if err != nil {
				t.Fatalf("查询零日期失败: %v", err)
			}
			var got struct {
				Date      time.Time `db:"d"`
				DateTime  time.Time `db:"dt"`
				Timestamp time.Time `db:"ts"`
			}
			if err := ScanStruct(rows, &got, nil); err != nil {
				_ = rows.Close()
				t.Fatalf("零日期扫描失败: %v", err)
			}
			if err := rows.Close(); err != nil {
				t.Fatalf("关闭结果集失败: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS zero_date_test"); err != nil {
				t.Errorf("清理零日期表失败: %v", err)
			}
			if !got.Date.IsZero() {
				t.Errorf("DATE 零日期 = %v, want 零值", got.Date)
			}
			if !got.DateTime.IsZero() {
				t.Errorf("DATETIME 零日期 = %v, want 零值", got.DateTime)
			}
			if !got.Timestamp.IsZero() {
				t.Errorf("TIMESTAMP 零日期 = %v, want 零值", got.Timestamp)
			}
		})
	}
}

// TestMySQLInteg_TextTimeMatchesDriverLocation 端到端锁定文本时间路径与 parseTime=true 驱动路径时刻一致：
// 同一张表同一行、仅 parseTime 不同的两种 DSN（loc 相同），扫入 time.Time 的时刻必须相等。
// 覆盖两条路径：ScanStruct 显式传入 loc、Builder/DAO（连接池按 DSN 推导 loc）；
// 并锁定 loc 传 nil 时按 UTC 解释。
// 修复前文本路径恒按 UTC 解释，loc 与 UTC 存在偏移时与驱动相差该偏移量。
// 断言按 loc 在该时刻的实际 UTC 偏移推导，兼容 TZ=UTC 等任意本机时区配置。
func TestMySQLInteg_TextTimeMatchesDriverLocation(t *testing.T) {
	openMySQLTestDB(t) // 确保测试库存在并清理旧表
	ctx := context.Background()
	const table = "text_loc_test"

	for _, locName := range []string{"Local", "UTC"} {
		t.Run("loc="+locName, func(t *testing.T) {
			loc, err := time.LoadLocation(locName)
			if err != nil {
				t.Fatalf("加载时区 %s 失败: %v", locName, err)
			}
			driverDSN := mysqlTestDatabaseDSN(t, true, locName)
			textDSN := mysqlTestDatabaseDSN(t, false, locName)

			// 建表与写入固定在一条连接上（零日期与时区均与会话相关）
			db, err := sql.Open("mysql", driverDSN)
			if err != nil {
				t.Fatalf("打开驱动连接失败: %v", err)
			}
			defer closeTestResource(t, "driver DB", db.Close)
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("获取固定连接失败: %v", err)
			}
			defer closeTestResource(t, "driver conn", conn.Close)
			for _, stmt := range []string{
				"DROP TABLE IF EXISTS " + table,
				"CREATE TABLE " + table + " (dt DATETIME, ts TIMESTAMP NULL)",
				"INSERT INTO " + table + " VALUES ('2024-06-15 14:30:00', '2024-06-15 14:30:00')",
			} {
				if _, err := conn.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("exec %q 失败: %v", stmt, err)
				}
			}
			// 清理用独立连接：子测试内的 conn 会先被 defer 关闭，不能复用
			t.Cleanup(func() {
				cleanupDB, err := sql.Open("mysql", driverDSN)
				if err != nil {
					t.Errorf("打开清理连接失败: %v", err)
					return
				}
				defer closeTestResource(t, "cleanup DB", cleanupDB.Close)
				if _, err := cleanupDB.ExecContext(context.Background(), "DROP TABLE IF EXISTS "+table); err != nil {
					t.Errorf("清理表失败: %v", err)
				}
			})

			type row struct {
				Dt time.Time `db:"dt"`
				Ts time.Time `db:"ts"`
			}
			scanVia := func(scan func(rows *sql.Rows, dest any) error) row {
				t.Helper()
				rows, err := conn.QueryContext(ctx, "SELECT dt, ts FROM "+table)
				if err != nil {
					t.Fatalf("查询失败: %v", err)
				}
				var got row
				scanErr := scan(rows, &got)
				if cerr := rows.Close(); cerr != nil {
					t.Fatalf("关闭结果集失败: %v", cerr)
				}
				if scanErr != nil {
					t.Fatalf("扫描失败: %v", scanErr)
				}
				return got
			}

			// oracle：驱动 parseTime=true 直接返回 time.Time
			want := scanVia(func(rows *sql.Rows, dest any) error {
				return ScanStruct(rows, dest, loc)
			})

			// 文本路径 + 显式 loc：必须与驱动完全一致
			textDB, err := sql.Open("mysql", textDSN)
			if err != nil {
				t.Fatalf("打开文本连接失败: %v", err)
			}
			defer closeTestResource(t, "text DB", textDB.Close)
			textConn, err := textDB.Conn(ctx)
			if err != nil {
				t.Fatalf("获取文本连接失败: %v", err)
			}
			defer closeTestResource(t, "text conn", textConn.Close)
			// 前提校验：文本连接确实以 []byte 返回时间列
			premise, err := textConn.QueryContext(ctx, "SELECT dt FROM "+table)
			if err != nil {
				t.Fatalf("前提查询失败: %v", err)
			}
			var rawDt any
			if !premise.Next() {
				_ = premise.Close()
				t.Fatal("前提查询无结果行")
			}
			if err := premise.Scan(&rawDt); err != nil {
				_ = premise.Close()
				t.Fatalf("前提扫描失败: %v", err)
			}
			if err := premise.Close(); err != nil {
				t.Fatalf("关闭前提结果集失败: %v", err)
			}
			if _, ok := rawDt.([]byte); !ok {
				t.Fatalf("文本连接未按 []byte 返回时间列: %T", rawDt)
			}

			scanTextConn := func(scanLoc *time.Location) row {
				t.Helper()
				rows, err := textConn.QueryContext(ctx, "SELECT dt, ts FROM "+table)
				if err != nil {
					t.Fatalf("文本查询失败: %v", err)
				}
				var got row
				scanErr := ScanStruct(rows, &got, scanLoc)
				if cerr := rows.Close(); cerr != nil {
					t.Fatalf("关闭文本结果集失败: %v", cerr)
				}
				if scanErr != nil {
					t.Fatalf("文本扫描失败: %v", scanErr)
				}
				return got
			}

			// 显式 loc：必须与驱动完全一致
			gotExplicit := scanTextConn(loc)
			if !gotExplicit.Dt.Equal(want.Dt) || !gotExplicit.Ts.Equal(want.Ts) {
				t.Fatalf("显式 loc 路径与驱动不一致: dt=%v/%v ts=%v/%v",
					gotExplicit.Dt, want.Dt, gotExplicit.Ts, want.Ts)
			}

			// loc 传 nil 按 UTC：与驱动的时刻差恰好等于 loc 在该时刻的 UTC 偏移
			// （本机 Local 恰好为 UTC 时偏移为 0，两者相等属于正确行为，见 ScanStruct 注释）
			gotNil := scanTextConn(nil)
			utcInterpreted := time.Date(2024, 6, 15, 14, 30, 0, 0, time.UTC)
			if !gotNil.Dt.Equal(utcInterpreted) {
				t.Fatalf("loc=nil 应按 UTC 解释，实际 dt=%v", gotNil.Dt)
			}
			_, offset := want.Dt.Zone()
			if offset == 0 && !gotNil.Dt.Equal(want.Dt) {
				t.Fatal("loc 偏移为 0 时 nil（UTC）路径应与驱动时刻相同")
			}
			if offset != 0 && gotNil.Dt.Equal(want.Dt) {
				t.Fatalf("loc 偏移为 %d 秒时 nil（UTC）路径不应与驱动时刻相同（loc 未生效）", offset)
			}

			// Builder/DAO 路径：连接池按主库 DSN 推导 loc，无需调用方显式传入
			pool, err := NewPool(ctx, PoolConfig{DriverName: "mysql", DSN: textDSN, MaxOpenConns: 1})
			if err != nil {
				t.Fatalf("建池失败: %v", err)
			}
			dao, err := NewDBDao(DBDaoConfig{Pool: pool, Dialect: "mysql", OnSQL: nil, TagName: "", Comment: ""})
			if err != nil {
				t.Fatalf("建 DAO 失败: %v", err)
			}
			defer closeTestResource(t, "text DAO", dao.Close)
			var gotDAO row
			if err := dao.Builder().Table(table).First(ctx, &gotDAO); err != nil {
				t.Fatalf("Builder 扫描失败: %v", err)
			}
			if !gotDAO.Dt.Equal(want.Dt) || !gotDAO.Ts.Equal(want.Ts) {
				t.Fatalf("Builder 路径与驱动不一致: dt=%v/%v ts=%v/%v", gotDAO.Dt, want.Dt, gotDAO.Ts, want.Ts)
			}
		})
	}
}
