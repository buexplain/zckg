// 本文件为 nullSafeField.Scan 的转换矩阵 fuzz：
// fuzzer 选择目标字段类型与源值类型（nil/[]byte/string/整数/浮点/bool/time.Time），
// 参考模型独立实现文档中的转换规则，校验成功值、ErrScanConvert、NULL 与指针语义。

package zcdb

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"testing"
	"time"
)

type fuzzScanNamedString string
type fuzzScanNamedBool bool
type fuzzScanNamedBytes []byte
type fuzzScanJSONValue struct {
	A int    `json:"a"`
	B string `json:"b"`
}

var fuzzScanTargetTypes = []reflect.Type{
	reflect.TypeOf(""),
	reflect.TypeOf(fuzzScanNamedString("")),
	reflect.TypeOf([]byte(nil)),
	reflect.TypeOf(fuzzScanNamedBytes(nil)),
	reflect.TypeOf(json.RawMessage(nil)),
	reflect.TypeOf(int(0)),
	reflect.TypeOf(int8(0)),
	reflect.TypeOf(int16(0)),
	reflect.TypeOf(int32(0)),
	reflect.TypeOf(int64(0)),
	reflect.TypeOf(uint(0)),
	reflect.TypeOf(uint8(0)),
	reflect.TypeOf(uint16(0)),
	reflect.TypeOf(uint32(0)),
	reflect.TypeOf(uint64(0)),
	reflect.TypeOf(float32(0)),
	reflect.TypeOf(float64(0)),
	reflect.TypeOf(false),
	reflect.TypeOf(fuzzScanNamedBool(false)),
	reflect.TypeOf(time.Time{}),
	reflect.TypeOf((*string)(nil)),
	reflect.TypeOf((*int64)(nil)),
	reflect.TypeOf((*bool)(nil)),
	reflect.TypeOf((*float32)(nil)),
	reflect.TypeOf((*time.Time)(nil)),
	reflect.TypeOf([]int(nil)),
	reflect.TypeOf([]string(nil)),
	reflect.TypeOf(map[string]any(nil)),
	reflect.TypeOf(map[string]string(nil)),
	reflect.TypeOf(fuzzScanJSONValue{}),
	reflect.TypeOf((*[]int)(nil)),
	reflect.TypeOf((*map[string]any)(nil)),
	reflect.TypeOf((*fuzzScanJSONValue)(nil)),
}

// FuzzNullSafeFieldScan 覆盖 nullSafeField.Scan 的目标类型 × 源类型 × 扫描时区矩阵：
// 0 nil、1 []byte、2 string、3 int64、4 uint64、5 float64、6 bool、7 time.Time。
// 普通 go test 只运行种子；探索命令：
//
//	go test ./zcdb -run '^$' -fuzz '^FuzzNullSafeFieldScan$' -fuzztime=30s
//
// 参考模型与实现同规格（同一格式清单、同一零日期规则），只能证明两侧自洽；
// 语义正确性由 scanner_test.go 的手写期望表与 scanner_mysql_integration_test.go 的
// 「parseTime=true 驱动路径 vs 文本路径」差分集成用例锁死。
func FuzzNullSafeFieldScan(f *testing.F) {
	type seedValue struct {
		kind uint8
		text string
		i    int64
		u    uint64
		f    float64
		b    bool
	}
	seedValues := []seedValue{
		{0, "", 0, 0, 0, false},
		{1, "123", 0, 0, 0, false},
		{1, `{"a":1,"b":"x"}`, 0, 0, 0, false},
		{1, `[1,2]`, 0, 0, 0, false},
		{1, "not-json", 0, 0, 0, false},
		{1, "3.5e38", 0, 0, 0, false},
		{2, "2026-10-17T12:00:00Z", 0, 0, 0, false},
		{2, "2026-10-17 12:00:00", 0, 0, 0, false},
		{2, "2026-10-17", 0, 0, 0, false},
		{2, "12:00:00", 0, 0, 0, false},
		{2, "12:00:00+08", 0, 0, 0, false},
		{2, "2026-10-17 12:00:00.123456+0800", 0, 0, 0, false},
		{2, "\"2026-10-17T12:00:00Z\"", 0, 0, 0, false},
		{2, "not-a-time", 0, 0, 0, false},
		{2, "null", 0, 0, 0, false},
		{2, "0000-00-00", 0, 0, 0, false},
		{2, "0000-00-00 00:00:00", 0, 0, 0, false},
		{2, "0000-00-00 00:00:00.", 0, 0, 0, false},
		{1, "0000-00-00 00:00:00.000000", 0, 0, 0, false},
		{1, "2026-10-17 12:00:00", 0, 0, 0, false},
		{2, "3.5e38", 0, 0, 0, false},
		{3, "", 300, 0, 0, false},
		{4, "", 0, 5, 0, false},
		{5, "", 0, 0, 1.5, false},
		{6, "", 0, 0, 0, true},
		{7, "", 1700000000, 0, 0, false},
		// 字符串浮点特殊值：NaN 不能直接用 == / DeepEqual 比较，必须走 NaN-aware 断言。
		{2, "NaN", 0, 0, 0, false},
		{2, "Inf", 0, 0, 0, false},
		{2, "-Inf", 0, 0, 0, false},
	}
	for targetIndex := range fuzzScanTargetTypes {
		for _, seed := range seedValues {
			for locIndex := range fuzzScanLocations {
				f.Add(uint8(targetIndex), seed.kind, seed.text, seed.i, seed.u, seed.f, seed.b, uint8(locIndex))
			}
		}
	}

	f.Fuzz(func(t *testing.T, targetIndex, sourceKind uint8, text string, i int64, u uint64, fv float64, b bool, locIndex uint8) {
		if len(text) > 4<<10 {
			return
		}
		targetType := fuzzScanTargetTypes[int(targetIndex)%len(fuzzScanTargetTypes)]
		loc := fuzzScanLocations[int(locIndex)%len(fuzzScanLocations)]

		var src any
		switch sourceKind % 8 {
		case 0:
			src = nil
		case 1:
			src = []byte(text)
		case 2:
			src = text
		case 3:
			src = i
		case 4:
			src = u
		case 5:
			src = fv
		case 6:
			src = b
		default:
			src = time.Unix(i, 0).UTC()
		}

		field := reflect.New(targetType).Elem()
		err := (&nullSafeField{field: field, loc: loc}).Scan(src)
		want, wantErr := fuzzScanExpected(src, targetType, loc)
		if (err != nil) != (wantErr != nil) {
			t.Fatalf("target=%v loc=%v src=%T(%v): err=%v, want %v", targetType, loc, src, src, err, wantErr)
		}
		if wantErr != nil {
			if !errors.Is(err, ErrScanConvert) {
				t.Fatalf("target=%v src=%T: err=%v, want errors.Is(ErrScanConvert)", targetType, src, err)
			}
			return
		}
		if !fuzzScanValuesEqual(field, want) {
			t.Fatalf("target=%v loc=%v src=%T(%v): got %#v, want %#v", targetType, loc, src, src, field.Interface(), want.Interface())
		}
	})
}

// fuzzScanLocations 是扫描时区维度：固定偏移，避免依赖宿主机 tzdata。
var fuzzScanLocations = []*time.Location{
	time.UTC,
	time.FixedZone("fuzz+08", 8*3600),
	time.FixedZone("fuzz-05", -5*3600),
}

func fuzzScanExpected(src any, targetType reflect.Type, loc *time.Location) (reflect.Value, error) {
	zero := reflect.Zero(targetType)
	if src == nil {
		return zero, nil
	}
	isPtr := targetType.Kind() == reflect.Ptr
	elemType := targetType
	if isPtr {
		elemType = targetType.Elem()
	}
	value, err := fuzzScanConvert(src, elemType, loc)
	if err != nil {
		return zero, err
	}
	if isPtr {
		ptr := reflect.New(elemType)
		ptr.Elem().Set(value)
		return ptr, nil
	}
	return value, nil
}

func fuzzScanConvert(src any, target reflect.Type, loc *time.Location) (reflect.Value, error) {
	zero := reflect.Zero(target)
	switch value := src.(type) {
	case []byte:
		return fuzzScanConvertBytes(value, target, loc)
	case string:
		return fuzzScanConvertBytes([]byte(value), target, loc)
	case time.Time:
		if target.Kind() == reflect.String {
			return reflect.ValueOf(value.Format(time.RFC3339)).Convert(target), nil
		}
		if reflect.TypeOf(value).ConvertibleTo(target) {
			return reflect.ValueOf(value).Convert(target), nil
		}
		return zero, ErrScanConvert
	}

	value := reflect.ValueOf(src)
	if target.Kind() == reflect.String {
		switch value.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return reflect.ValueOf(strconv.FormatInt(value.Int(), 10)).Convert(target), nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return reflect.ValueOf(strconv.FormatUint(value.Uint(), 10)).Convert(target), nil
		case reflect.Float32, reflect.Float64:
			return reflect.ValueOf(strconv.FormatFloat(value.Float(), 'g', -1, 64)).Convert(target), nil
		}
	}
	if target.Kind() == reflect.Bool {
		switch value.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return reflect.ValueOf(value.Int() != 0).Convert(target), nil
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return reflect.ValueOf(value.Uint() != 0).Convert(target), nil
		case reflect.Float32, reflect.Float64:
			return reflect.ValueOf(value.Float() != 0).Convert(target), nil
		}
	}
	if got, ok, err := fuzzScanNumeric(value, target); ok {
		if err != nil {
			return zero, err
		}
		return got, nil
	}
	if value.Type().ConvertibleTo(target) {
		return value.Convert(target), nil
	}
	return zero, ErrScanConvert
}

// fuzzScanNumeric 数值 → 数值的参考模型：源值格式化为十进制文本后按**目标位宽**解析，
// 与实现的 reflect 范围检查（OverflowInt/OverflowUint/浮点边界比较）互相独立。
// 浮点 → 整数先向零截断再解析（NaN/±Inf 格式化后不是合法整数，自然报错）；
// 浮点 → 浮点按目标位宽解析，有限值窄化成 ±Inf 报 ErrRange，±Inf/NaN 原样通过。
// ok=false 表示源或目标不是数值 kind，交回调用方的反射兜底。
func fuzzScanNumeric(value reflect.Value, target reflect.Type) (reflect.Value, bool, error) {
	if !fuzzScanIsNumeric(value.Kind()) || !fuzzScanIsNumeric(target.Kind()) {
		return reflect.Value{}, false, nil
	}
	targetIsFloat := target.Kind() == reflect.Float32 || target.Kind() == reflect.Float64
	var text string
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		text = strconv.FormatInt(value.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		text = strconv.FormatUint(value.Uint(), 10)
	default:
		if targetIsFloat {
			text = strconv.FormatFloat(value.Float(), 'g', -1, 64)
		} else {
			text = strconv.FormatFloat(math.Trunc(value.Float()), 'f', 0, 64)
		}
	}
	switch target.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		parsed, err := strconv.ParseInt(text, 10, target.Bits())
		if err != nil {
			return reflect.Value{}, true, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), true, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		parsed, err := strconv.ParseUint(text, 10, target.Bits())
		if err != nil {
			return reflect.Value{}, true, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), true, nil
	default:
		parsed, err := strconv.ParseFloat(text, target.Bits())
		if err != nil {
			return reflect.Value{}, true, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), true, nil
	}
}

func fuzzScanIsNumeric(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

func fuzzScanConvertBytes(value []byte, target reflect.Type, loc *time.Location) (reflect.Value, error) {
	zero := reflect.Zero(target)
	switch target.Kind() {
	case reflect.String:
		return reflect.ValueOf(string(value)).Convert(target), nil
	case reflect.Slice:
		if target.Elem().Kind() == reflect.Uint8 {
			dst := reflect.MakeSlice(target, len(value), len(value))
			reflect.Copy(dst, reflect.ValueOf(value))
			return dst, nil
		}
		return fuzzScanUnmarshalJSON(value, target)
	case reflect.Map:
		if target.Key().Kind() != reflect.String {
			return zero, ErrScanConvert
		}
		return fuzzScanUnmarshalJSON(value, target)
	case reflect.Struct:
		if fuzzScanIsTimeType(target) {
			return fuzzScanTimeText(value, target, loc)
		}
		return fuzzScanUnmarshalJSON(value, target)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		parsed, err := strconv.ParseInt(string(value), 10, target.Bits())
		if err != nil {
			return zero, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		parsed, err := strconv.ParseUint(string(value), 10, target.Bits())
		if err != nil {
			return zero, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), nil
	case reflect.Float32, reflect.Float64:
		parsed, err := strconv.ParseFloat(string(value), target.Bits())
		if err != nil {
			return zero, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), nil
	case reflect.Bool:
		parsed, err := strconv.ParseBool(string(value))
		if err != nil {
			return zero, ErrScanConvert
		}
		return reflect.ValueOf(parsed).Convert(target), nil
	default:
		return zero, ErrScanConvert
	}
}

func fuzzScanUnmarshalJSON(value []byte, target reflect.Type) (reflect.Value, error) {
	dst := reflect.New(target)
	if err := json.Unmarshal(value, dst.Interface()); err != nil {
		return reflect.Zero(target), ErrScanConvert
	}
	return dst.Elem(), nil
}

// fuzzScanTimeLayouts 是参考模型独立维护的时间文本格式清单（与实现同规格、不同代码）：
// 覆盖 RFC3339、空格分隔带时区、日期时间/日期、纯时间；无时区按 UTC。
var fuzzScanTimeLayouts = []string{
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

// fuzzScanIsTimeType 判定目标是否时间类型：time.Time 或底层与之一致的命名类型。
func fuzzScanIsTimeType(target reflect.Type) bool {
	timeType := reflect.TypeOf(time.Time{})
	if target == timeType {
		return true
	}
	return target.Kind() == reflect.Struct &&
		timeType.ConvertibleTo(target) && target.ConvertibleTo(timeType)
}

// fuzzScanTimeText 是文本 → 时间的参考模型：MySQL 零日期映射零值；
// 其余按固定格式清单在 loc 下解析，兜底只接受带引号的 JSON 字符串；均失败返回 ErrScanConvert。
func fuzzScanTimeText(value []byte, target reflect.Type, loc *time.Location) (reflect.Value, error) {
	text := string(value)
	if fuzzScanIsZeroDateTime(text) {
		return reflect.ValueOf(time.Time{}).Convert(target), nil
	}
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range fuzzScanTimeLayouts {
		if t, err := time.ParseInLocation(layout, text, loc); err == nil {
			return reflect.ValueOf(t).Convert(target), nil
		}
	}
	if len(text) >= 2 && text[0] == '"' && text[len(text)-1] == '"' {
		var t time.Time
		if err := json.Unmarshal(value, &t); err == nil {
			return reflect.ValueOf(t).Convert(target), nil
		}
	}
	return reflect.Zero(target), ErrScanConvert
}

// fuzzScanIsZeroDateTime 判定 MySQL 零日期文本：0000-00-00、
// 0000-00-00 00:00:00，以及小数秒全 0 的 0000-00-00 00:00:00.0…（1~6 位）。
// 尾随小数点但没有小数位不是合法零日期。
func fuzzScanIsZeroDateTime(text string) bool {
	const zeroDate = "0000-00-00"
	const zeroDateTime = "0000-00-00 00:00:00"
	if text == zeroDate || text == zeroDateTime {
		return true
	}
	if len(text) <= len(zeroDateTime) || text[:len(zeroDateTime)] != zeroDateTime || text[len(zeroDateTime)] != '.' {
		return false
	}
	frac := text[len(zeroDateTime)+1:]
	if len(frac) == 0 || len(frac) > 6 {
		return false
	}
	for i := 0; i < len(frac); i++ {
		if frac[i] != '0' {
			return false
		}
	}
	return true
}

// fuzzScanValuesEqual 比较实现与参考模型的转换结果。NaN 与自身不相等，
// 直接使用 reflect.DeepEqual 会把正确的 NaN 转换误报为失败；目标类型矩阵中
// 只有浮点标量（含未来可能新增的浮点指针）会产生 NaN，因此单独处理。
func fuzzScanValuesEqual(got, want reflect.Value) bool {
	if got.Kind() == reflect.Ptr || want.Kind() == reflect.Ptr {
		if got.Kind() != want.Kind() || got.IsNil() != want.IsNil() {
			return false
		}
		if got.IsNil() {
			return true
		}
		return fuzzScanValuesEqual(got.Elem(), want.Elem())
	}
	if got.Kind() == reflect.Float32 || got.Kind() == reflect.Float64 {
		g, w := got.Float(), want.Float()
		return g == w || math.IsNaN(g) && math.IsNaN(w)
	}
	return reflect.DeepEqual(got.Interface(), want.Interface())
}
