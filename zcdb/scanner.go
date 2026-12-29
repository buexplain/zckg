package zcdb

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/buexplain/zckg/internal/boundedcache"
)

// scanFieldInfo 缓存的扫描字段信息，用于列名到结构体字段的映射。
type scanFieldInfo struct {
	// columnIndex 列名 → 结构体字段索引路径的映射（支持嵌入结构体）
	columnIndex map[string][]int
}

// scanCache 扫描结果的字段映射缓存，按（类型, 标签名）复合键有界缓存，
// 上限与淘汰策略同 structCache（见 reflect.go）。
var scanCache = boundedcache.New[structCacheKey, *scanFieldInfo](maxStructCacheEntries)

// timeType 是 time.Time 的反射类型，用于识别「文本 → 时间字段」的解析路径。
var timeType = reflect.TypeOf(time.Time{})

// isTimeTarget 判断目标类型是否为时间类型：time.Time 或底层类型与之一致的命名类型
// （如 type LocalTime time.Time）。其它结构体字段仍走 JSON 反序列化。
func isTimeTarget(target reflect.Type) bool {
	if target == timeType {
		return true
	}
	return target.Kind() == reflect.Struct &&
		timeType.ConvertibleTo(target) && target.ConvertibleTo(timeType)
}

// timeTextLayouts 是驱动以文本返回时间列时依次尝试的解析格式：
//   - RFC3339 及空格分隔的带时区日期时间（通用文本）；
//   - 日期时间（MySQL DATETIME/TIMESTAMP 文本、SQLite 常用写法）；
//   - 日期（DATE）；
//   - 纯时间（MySQL/PostgreSQL TIME 文本），年份为 0，与 lib/pq 的 TIME 解析一致。
//
// 时区支持 Z、±hh、±hhmm、±hh:mm；无时区文本按调用方给定的 loc 解释（loc 为 nil 时按 UTC），
// 与 go-sql-driver 在 parseTime=true 时按 DSN 的 loc 解析文本的行为一致。
// MySQL TIME 的负数与超过 24 小时的形态（如 -838:59:59、100:00:00）无法表示为时间点，解析失败报 ErrScanConvert。
var timeTextLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z0700",
	"2006-01-02 15:04:05.999999999Z07",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04",
	"2006-01-02",
	"15:04:05.999999999Z07:00",
	"15:04:05.999999999Z0700",
	"15:04:05.999999999Z07",
	"15:04:05.999999999",
	"15:04",
}

// parseTimeText 按 timeTextLayouts 解析文本时间；MySQL 零日期返回零值 time.Time
// （与 parseTime=true 时驱动 parseDateTime 的返回值一致）；其余均失败时兼容旧的 JSON 形态
// （带引号的 RFC3339 字符串），仍失败返回 ErrScanConvert。
//
// loc 是无时区文本的解释位置（nil 按 UTC），必须与连接 DSN 的 loc 保持一致，
// 否则同一列在 parseTime=true 与文本路径下会得到不同时刻。
func parseTimeText(text string, targetType reflect.Type, loc *time.Location) (time.Time, error) {
	if isZeroDateTimeText(text) {
		return time.Time{}, nil
	}
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range timeTextLayouts {
		if t, err := time.ParseInLocation(layout, text, loc); err == nil {
			return t, nil
		}
	}
	// 兜底只接受带引号的 JSON 字符串：裸值与 null 不是时间文本，必须报错而不是静默得到零值。
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		var t time.Time
		if err := json.Unmarshal([]byte(text), &t); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: cannot parse %q as %s", ErrScanConvert, text, targetType)
}

// isZeroDateTimeText 判定 MySQL 的「零日期」文本：0000-00-00、
// 0000-00-00 00:00:00，以及小数秒全为 0 的 0000-00-00 00:00:00.0…（1~6 位）。
// parseTime=true 时 go-sql-driver 对零日期返回 time.Time{}，文本路径必须保持一致。
// 尾随小数点但没有任何小数位（0000-00-00 00:00:00.）不是合法零日期，返回 false 交由格式清单报错。
func isZeroDateTimeText(text string) bool {
	const zeroDate = "0000-00-00"
	if text == zeroDate {
		return true
	}
	const zeroDateTime = "0000-00-00 00:00:00"
	if text == zeroDateTime {
		return true
	}
	if !strings.HasPrefix(text, zeroDateTime+".") {
		return false
	}
	frac := text[len(zeroDateTime)+1:]
	if frac == "" || len(frac) > 6 {
		return false
	}
	for _, r := range frac {
		if r != '0' {
			return false
		}
	}
	return true
}

// pickTagName 从变参中选取标签名：未传或为空时回退默认 db 标签。
func pickTagName(tagName []string) string {
	if len(tagName) > 0 && tagName[0] != "" {
		return tagName[0]
	}
	return defaultTagName
}

// getScanFieldInfo 获取或构建结构体类型的列名→字段索引映射。
// tagName 为列映射标签名（如 "db"），空值回退为默认的 db 标签。
// 支持嵌入结构体（匿名字段），其内部字段会被递归展开。
func getScanFieldInfo(t reflect.Type, tagName string) *scanFieldInfo {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if tagName == "" {
		tagName = defaultTagName
	}
	key := structCacheKey{typ: t, tag: tagName}
	return scanCache.GetOrBuild(key, func() *scanFieldInfo {
		info := &scanFieldInfo{
			columnIndex: make(map[string][]int),
		}
		buildScanFields(t, info, tagName)
		return info
	})
}

// buildScanFields 构建扫描字段映射，复用 collectStructFields 的外层优先展开结果。
func buildScanFields(t reflect.Type, info *scanFieldInfo, tagName string) {
	for _, f := range collectStructFields(t, tagName) {
		info.columnIndex[f.Column] = f.Index
	}
}

// ScanStruct 将 *sql.Rows 扫描到 dest 中，不关闭 rows。
// dest 可以是：
//   - *struct 指针：扫描第一行到结构体，未找到返回 sql.ErrNoRows
//   - *[]struct 指针：扫描所有行到结构体切片
//   - *[]*struct 指针：扫描所有行到结构体指针切片
//
// loc 是「无时区时间文本」的解释位置（nil 按 UTC）：驱动未主动返回 time.Time 的
// DATE/DATETIME/TIME 文本按它解析。它与连接 DSN 的 loc 一致时，文本路径才与
// parseTime=true 的驱动路径得到同一时刻；本函数拿不到 DSN，必须由调用方传入——
// 经 zcdb 连接池与 Builder 扫描时由连接池按主库 DSN 自动推导，直接持有 *sql.Rows 时
// 传连接对应的时区（MySQL 的 loc 参数），无时区概念时传 nil。
//
// 变参 tagName 可指定列映射标签名（默认 "db"）。
// 根据标签或 snake_case 自动匹配列名到字段。
// 调用方负责关闭 rows。
//
//	rows, err := db.Query(ctx, sqlStr, args...)
//	if err != nil { ... }
//	defer rows.Close()
//	err = zcdb.ScanStruct(rows, &users, nil)
func ScanStruct(rows *sql.Rows, dest any, loc *time.Location, tagName ...string) error {
	return scanStruct(rows, dest, loc, tagName...)
}

func scanStruct(rows *sql.Rows, dest any, loc *time.Location, tagName ...string) error {
	if loc == nil {
		loc = time.UTC
	}
	tag := pickTagName(tagName)
	destValue := reflect.ValueOf(dest)
	if destValue.Kind() != reflect.Ptr {
		return fmt.Errorf("%w, got %T", ErrNotPointer, dest)
	}
	destValue = destValue.Elem()

	columns, err := rows.Columns()
	if err != nil {
		return fmt.Errorf("zcdb: get columns failed: %w", err)
	}

	switch destValue.Kind() {
	case reflect.Struct:
		return scanOneRow(rows, columns, destValue, tag, loc)
	case reflect.Slice:
		return scanAllRows(rows, columns, destValue, tag, loc)
	default:
		return fmt.Errorf("%w, got *%s", ErrScanDest, destValue.Kind())
	}
}

// ScanStructClose 将 *sql.Rows 扫描到 dest 中，完成后自动关闭 rows。
// 是 ScanStruct 的便捷包装，适用于不需要流式读取的场景；
// loc 与变参 tagName 语义同 ScanStruct。
func ScanStructClose(rows *sql.Rows, dest any, loc *time.Location, tagName ...string) error {
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)
	return scanStruct(rows, dest, loc, tagName...)
}

// scanOneRow 扫描第一行到结构体，未找到返回 sql.ErrNoRows。
func scanOneRow(rows *sql.Rows, columns []string, dest reflect.Value, tagName string, loc *time.Location) error {
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}

	fieldInfo := getScanFieldInfo(dest.Type(), tagName)
	values := makeScanValues(columns, fieldInfo, dest, loc)
	if err := rows.Scan(values...); err != nil {
		return fmt.Errorf("zcdb: scan row failed: %w", err)
	}
	return rows.Err()
}

// scanAllRows 扫描所有行到结构体切片。
func scanAllRows(rows *sql.Rows, columns []string, dest reflect.Value, tagName string, loc *time.Location) error {
	elemType := dest.Type().Elem()
	isPtr := elemType.Kind() == reflect.Ptr
	if isPtr {
		elemType = elemType.Elem()
	}
	if elemType.Kind() != reflect.Struct {
		return fmt.Errorf("%w: slice element must be struct or *struct, got %s", ErrInvalidStruct, dest.Type().Elem())
	}

	fieldInfo := getScanFieldInfo(elemType, tagName)

	for rows.Next() {
		elem := reflect.New(elemType).Elem()
		values := makeScanValues(columns, fieldInfo, elem, loc)
		if err := rows.Scan(values...); err != nil {
			return fmt.Errorf("zcdb: scan row failed: %w", err)
		}
		if isPtr {
			ptr := reflect.New(elemType)
			ptr.Elem().Set(elem)
			dest.Set(reflect.Append(dest, ptr))
		} else {
			dest.Set(reflect.Append(dest, elem))
		}
	}
	return rows.Err()
}

// makeScanValues 为每一行创建扫描目标值切片。
// 按列名匹配结构体字段，未匹配的列扫描到 discard（忽略）。
// 支持 NULL 值：非指针字段遇到 NULL 时保留零值，指针字段遇到 NULL 时设为 nil。
func makeScanValues(columns []string, info *scanFieldInfo, structValue reflect.Value, loc *time.Location) []any {
	values := make([]any, len(columns))
	for i, col := range columns {
		idx, ok := info.columnIndex[col]
		if !ok {
			values[i] = &discard{}
			continue
		}
		field, ok := fieldByIndexSafe(structValue, idx)
		if !ok {
			values[i] = &discard{}
			continue
		}
		values[i] = &nullSafeField{field: field, loc: loc}
	}
	return values
}

// discard 实现 sql.Scanner，用于忽略不需要的列。
type discard struct{}

// Scan 实现 sql.Scanner：无条件丢弃扫描值（用于未匹配列与不可用字段）。
func (d *discard) Scan(_ any) error {
	return nil
}

// nullSafeField 包装结构体字段，实现 sql.Scanner 接口。
// 遇到 NULL 时保留零值（非指针）或设为 nil（指针），避免扫描报错。
type nullSafeField struct {
	field reflect.Value
	// loc 是「无时区时间文本」的解释位置，nil 按 UTC；由扫描入口按连接 DSN 的 loc 传入。
	loc *time.Location
}

// Scan 实现 sql.Scanner：将 src 按目标字段类型转换后写入包裹的结构体字段；
// NULL 时指针字段置 nil、非指针字段置零值（不报错），转换规则见函数体分支。
func (n *nullSafeField) Scan(src any) error {
	// NULL 值处理：设为零值（指针类型为 nil，非指针类型为零值）
	if src == nil {
		n.field.Set(reflect.Zero(n.field.Type()))
		return nil
	}

	// 确定实际要设置的目标值（处理指针间接）
	isPtr := n.field.Kind() == reflect.Ptr
	targetType := n.field.Type()
	if isPtr {
		targetType = targetType.Elem()
	}
	targetKind := targetType.Kind()

	// 类型转换
	val := reflect.ValueOf(src)

	// 辅助函数：将转换后的值设置到字段（处理指针间接）。
	// 先把值 Convert 到目标字段的精确类型：命名 string/bool 等类型与内置类型
	// 底层相同但类型不同，直接 Set 会触发 reflect.Set panic。
	setFinalValue := func(converted reflect.Value) {
		if converted.Type() != targetType {
			converted = converted.Convert(targetType)
		}
		if isPtr {
			newVal := reflect.New(targetType).Elem()
			newVal.Set(converted)
			n.field.Set(newVal.Addr())
		} else {
			n.field.Set(converted)
		}
	}

	// 处理 []byte → 目标类型的转换
	if val.Kind() == reflect.Slice && val.Type().Elem().Kind() == reflect.Uint8 {
		switch targetKind {
		case reflect.String:
			setFinalValue(reflect.ValueOf(string(val.Bytes())))
			return nil
		case reflect.Slice:
			if targetType.Elem().Kind() == reflect.Uint8 {
				// []byte → []byte、json.RawMessage 或命名 byte 元素 slice。
				// 逐元素 SetUint，避免 reflect.Copy 要求元素类型完全相同而 panic。
				dst := reflect.MakeSlice(targetType, val.Len(), val.Len())
				for i := 0; i < val.Len(); i++ {
					dst.Index(i).SetUint(val.Index(i).Uint())
				}
				setFinalValue(dst)
				return nil
			}
			// 其它切片类型（如 []int、[]string）：数据库通常以 JSON 文本存储，
			// 直接 reflect.Copy 会因元素类型不匹配而 panic，故走 JSON 反序列化
			dst := reflect.New(targetType)
			if err := json.Unmarshal(val.Bytes(), dst.Interface()); err != nil {
				return fmt.Errorf("%w: cannot unmarshal JSON to %v: %w", ErrScanConvert, targetType, err)
			}
			setFinalValue(dst.Elem())
			return nil
		case reflect.Array:
			if targetType.Elem().Kind() != reflect.Uint8 {
				return fmt.Errorf("%w: cannot convert byte slice to array %s", ErrScanConvert, targetType)
			}
			// 与 Go 的 slice→array 转换一致：长度不足报错，等长/超长取前 N 个。
			// 显式检查长度，避免 reflect.Convert 在长度不足时 panic。
			if val.Len() < targetType.Len() {
				return fmt.Errorf("%w: cannot convert byte slice of length %d to array %s of length %d",
					ErrScanConvert, val.Len(), targetType, targetType.Len())
			}
			dst := reflect.New(targetType).Elem()
			for i := 0; i < targetType.Len(); i++ {
				dst.Index(i).SetUint(val.Index(i).Uint())
			}
			setFinalValue(dst)
			return nil
		case reflect.Map:
			// []byte → map[string]any（JSON 反序列化）
			if targetType.Key().Kind() == reflect.String {
				m := reflect.New(targetType).Interface()
				if err := json.Unmarshal(val.Bytes(), m); err != nil {
					return fmt.Errorf("%w: cannot unmarshal JSON to map: %w", ErrScanConvert, err)
				}
				setFinalValue(reflect.ValueOf(m).Elem())
				return nil
			}
		case reflect.Struct:
			// []byte → 时间字段：驱动把 DATE/DATETIME/TIME 以文本返回时按常见格式解析，
			// 避免「驱动不主动返回 time.Time 就无法映射」的割裂。
			if isTimeTarget(targetType) {
				t, err := parseTimeText(string(val.Bytes()), targetType, n.loc)
				if err != nil {
					return err
				}
				setFinalValue(reflect.ValueOf(t))
				return nil
			}
			// []byte → 自定义结构体（JSON 反序列化）
			dst := reflect.New(targetType)
			if err := json.Unmarshal(val.Bytes(), dst.Interface()); err != nil {
				return fmt.Errorf("%w: cannot unmarshal JSON to struct: %w", ErrScanConvert, err)
			}
			setFinalValue(dst.Elem())
			return nil
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			// 按目标类型位宽解析，溢出时 ParseInt 直接报错，避免 Convert 静默截断（如 "300" → int8）
			i, err := strconv.ParseInt(string(val.Bytes()), 10, targetType.Bits())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to %s", ErrScanConvert, string(val.Bytes()), targetKind)
			}
			setFinalValue(reflect.ValueOf(i).Convert(targetType))
			return nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			// 按目标类型位宽解析，溢出时 ParseUint 直接报错，避免 Convert 静默截断
			u, err := strconv.ParseUint(string(val.Bytes()), 10, targetType.Bits())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to %s", ErrScanConvert, string(val.Bytes()), targetKind)
			}
			setFinalValue(reflect.ValueOf(u).Convert(targetType))
			return nil
		case reflect.Float32, reflect.Float64:
			// 按目标位宽解析，避免 float64 窄化成 float32 时溢出为 Inf
			f, err := strconv.ParseFloat(string(val.Bytes()), targetType.Bits())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to %s", ErrScanConvert, string(val.Bytes()), targetKind)
			}
			setFinalValue(reflect.ValueOf(f).Convert(targetType))
			return nil
		case reflect.Bool:
			b, err := strconv.ParseBool(string(val.Bytes()))
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to bool", ErrScanConvert, string(val.Bytes()))
			}
			setFinalValue(reflect.ValueOf(b))
			return nil
		}
	}

	// 处理 time.Time → string 的转换（MySQL 日期时间类型）
	if t, ok := src.(time.Time); ok && targetKind == reflect.String {
		setFinalValue(reflect.ValueOf(t.Format(time.RFC3339)))
		return nil
	}

	// 处理数值 → string 的转换（SQLite/PostgreSQL 驱动对数值列返回 int64/float64，
	// 目标是 string 字段时若走 ConvertibleTo 会把数值当成 rune 码转成字符，
	// 如 123 → "{"，必须显式格式化为数字字符串）
	if targetKind == reflect.String {
		switch val.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			setFinalValue(reflect.ValueOf(strconv.FormatInt(val.Int(), 10)))
			return nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			setFinalValue(reflect.ValueOf(strconv.FormatUint(val.Uint(), 10)))
			return nil
		case reflect.Float32, reflect.Float64:
			setFinalValue(reflect.ValueOf(strconv.FormatFloat(val.Float(), 'g', -1, 64)))
			return nil
		}
	}

	// 处理 string → 目标类型的转换（PostgreSQL TEXT 驱动返回 string）
	if val.Kind() == reflect.String {
		switch targetKind {
		case reflect.Slice:
			if targetType.Elem().Kind() == reflect.Uint8 {
				// string → []byte（或 []byte 别名）：直接转换，拷贝字节
				setFinalValue(val.Convert(targetType))
				return nil
			}
			// string → 其它切片类型（如 []int、[]string）：数据库通常以 JSON 文本存储
			dst := reflect.New(targetType)
			if err := json.Unmarshal([]byte(val.String()), dst.Interface()); err != nil {
				return fmt.Errorf("%w: cannot unmarshal JSON to %v: %w", ErrScanConvert, targetType, err)
			}
			setFinalValue(dst.Elem())
			return nil
		case reflect.Map:
			// string → map[string]any（JSON 反序列化，与 []byte→map 分支对称；
			// PG/SQLite 驱动的 TEXT 列返回 string）
			if targetType.Key().Kind() == reflect.String {
				m := reflect.New(targetType).Interface()
				if err := json.Unmarshal([]byte(val.String()), m); err != nil {
					return fmt.Errorf("%w: cannot unmarshal JSON to map: %w", ErrScanConvert, err)
				}
				setFinalValue(reflect.ValueOf(m).Elem())
				return nil
			}
		case reflect.Struct:
			// string → 时间字段：与 []byte 分支对称，按常见时间文本格式解析。
			if isTimeTarget(targetType) {
				t, err := parseTimeText(val.String(), targetType, n.loc)
				if err != nil {
					return err
				}
				setFinalValue(reflect.ValueOf(t))
				return nil
			}
			// string → 自定义结构体（JSON 反序列化，与 []byte→struct 分支对称）
			dst := reflect.New(targetType)
			if err := json.Unmarshal([]byte(val.String()), dst.Interface()); err != nil {
				return fmt.Errorf("%w: cannot unmarshal JSON to struct: %w", ErrScanConvert, err)
			}
			setFinalValue(dst.Elem())
			return nil
		case reflect.Bool:
			b, err := strconv.ParseBool(val.String())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to bool", ErrScanConvert, val.String())
			}
			setFinalValue(reflect.ValueOf(b))
			return nil
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			// 按目标类型位宽解析，溢出时 ParseInt 直接报错，避免 Convert 静默截断（如 "300" → int8）
			i, err := strconv.ParseInt(val.String(), 10, targetType.Bits())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to %s", ErrScanConvert, val.String(), targetKind)
			}
			setFinalValue(reflect.ValueOf(i).Convert(targetType))
			return nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			// 按目标类型位宽解析，溢出时 ParseUint 直接报错，避免 Convert 静默截断
			u, err := strconv.ParseUint(val.String(), 10, targetType.Bits())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to %s", ErrScanConvert, val.String(), targetKind)
			}
			setFinalValue(reflect.ValueOf(u).Convert(targetType))
			return nil
		case reflect.Float32, reflect.Float64:
			// 按目标位宽解析，避免 float64 窄化成 float32 时溢出为 Inf
			f, err := strconv.ParseFloat(val.String(), targetType.Bits())
			if err != nil {
				return fmt.Errorf("%w: cannot convert %q to %s", ErrScanConvert, val.String(), targetKind)
			}
			setFinalValue(reflect.ValueOf(f).Convert(targetType))
			return nil
		}
	}

	// 处理数值 → bool 的转换（SQLite 用 0/1 存储布尔值，驱动返回 int64）
	if targetKind == reflect.Bool {
		switch val.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			setFinalValue(reflect.ValueOf(val.Int() != 0))
			return nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			setFinalValue(reflect.ValueOf(val.Uint() != 0))
			return nil
		case reflect.Float32, reflect.Float64:
			setFinalValue(reflect.ValueOf(val.Float() != 0))
			return nil
		}
	}

	// 数值 → 数值：反射 Convert 对越界源值会静默回绕（int64(300) → int8(44)）
	// 或窄化成 ±Inf（float64(3.5e38) → float32），与「溢出报错」契约冲突，先做范围检查
	if isNumericKind(val.Kind()) && isNumericKind(targetKind) {
		if err := checkNumericRange(val, targetType); err != nil {
			return err
		}
	}

	// 直接类型匹配
	if val.Type().ConvertibleTo(targetType) {
		setFinalValue(val.Convert(targetType))
		return nil
	}

	return fmt.Errorf("%w: cannot convert %T to %s", ErrScanConvert, src, targetType)
}

// isNumericKind 判断 kind 是否为有符号整数、无符号整数或浮点（不含 bool/string）。
func isNumericKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

// checkNumericRange 在数值 → 数值的反射 Convert 前检查目标类型能否表示源值，
// 越界返回 ErrScanConvert。浮点 → 整数仍按 Go 语义截断小数，但 NaN/±Inf 与越界报错；
// 浮点 → 更窄浮点只拒绝「有限值窄化成 ±Inf」，±Inf/NaN 原样传递（与字符串解析路径一致）。
func checkNumericRange(val reflect.Value, targetType reflect.Type) error {
	if val.Type() == targetType {
		return nil
	}
	target := reflect.Zero(targetType)
	bits := targetType.Bits()
	overflow := false
	switch val.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		i := val.Int()
		switch targetType.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			overflow = target.OverflowInt(i)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			overflow = i < 0 || target.OverflowUint(uint64(i))
		case reflect.Float32, reflect.Float64:
			overflow = floatNarrowOverflows(float64(i), bits)
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := val.Uint()
		switch targetType.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			overflow = u > math.MaxInt64 || target.OverflowInt(int64(u))
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			overflow = target.OverflowUint(u)
		case reflect.Float32, reflect.Float64:
			overflow = floatNarrowOverflows(float64(u), bits)
		}
	case reflect.Float32, reflect.Float64:
		f := val.Float()
		switch targetType.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			// 截断向零取整，故下界取闭区间、上界取开区间
			limit := math.Exp2(float64(bits - 1))
			overflow = math.IsNaN(f) || math.IsInf(f, 0) || f >= limit || f < -limit
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			limit := math.Exp2(float64(bits))
			overflow = math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= limit
		case reflect.Float32, reflect.Float64:
			overflow = floatNarrowOverflows(f, bits)
		}
	}
	if overflow {
		return fmt.Errorf("%w: cannot convert %v to %s: value out of range", ErrScanConvert, val.Interface(), targetType)
	}
	return nil
}

// floatNarrowOverflows 判断 float64 值窄化到 bits 位浮点后是否溢出成 ±Inf。
func floatNarrowOverflows(f float64, bits int) bool {
	if bits == 64 || math.IsInf(f, 0) || math.IsNaN(f) {
		return false
	}
	return math.IsInf(float64(float32(f)), 0)
}
