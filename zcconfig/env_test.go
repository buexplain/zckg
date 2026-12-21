package zcconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestLoadEnv_BasicTypes 验证基本 .env 装载与 Env 读取：双引号字符串、整数/布尔/浮点转换、
// export 前缀、空值、无引号含空格值与不存在 key 返回默认值。
func TestLoadEnv_BasicTypes(t *testing.T) {
	resetForTest(t)
	content := `
# 注释行
APP_NAME="my app"
PORT=8080
DEBUG=true
PRICE=99.99
export EXPORTED_KEY=exported_value
EMPTY_KEY=
NO_QUOTE=hello world
`
	loadTestEnv(t, content)

	// 字符串（双引号去除）
	if v := Env("APP_NAME", "default"); v != "my app" {
		t.Errorf("期望 'my app'，实际 %s", v)
	}

	// 整数
	if v := Env("PORT", 0); v != 8080 {
		t.Errorf("期望 8080，实际 %d", v)
	}

	// 布尔值
	if v := Env("DEBUG", false); v != true {
		t.Errorf("期望 true，实际 %v", v)
	}

	// 浮点数
	if v := Env("PRICE", 0.0); v != 99.99 {
		t.Errorf("期望 99.99，实际 %f", v)
	}

	// export 前缀
	if v := Env("EXPORTED_KEY", "default"); v != "exported_value" {
		t.Errorf("期望 'exported_value'，实际 %s", v)
	}

	// 空值
	if v := Env("EMPTY_KEY", "default"); v != "" {
		t.Errorf("期望空字符串，实际 %s", v)
	}

	// 无引号
	if v := Env("NO_QUOTE", "default"); v != "hello world" {
		t.Errorf("期望 'hello world'，实际 %s", v)
	}

	// 不存在的 key，返回默认值
	if v := Env("NOT_EXIST", 12345); v != 12345 {
		t.Errorf("期望默认值 12345，实际 %d", v)
	}
}

// 超长单行（2MB，远超旧实现的 1MB 上限）应能正常加载：改造后取消单行长度限制。
func TestLoadEnv_LongLine(t *testing.T) {
	resetForTest(t)
	longVal := strings.Repeat("a", 2*1024*1024)
	loadTestEnv(t, "LONG_KEY="+longVal+"\n")

	if v := Env("LONG_KEY", "fallback"); v != longVal {
		t.Errorf("期望长值完整读回（长度 %d），实际长度 %d", len(longVal), len(v))
	}
}

// export 前缀识别：只识别小写 export，兼容多个空格/Tab；
// 无空白分隔的 exportKEY/export_FOO/export.FOO 与连续 export 前缀均按普通 key 处理。
func TestLoadEnv_ExportPrefixVariants(t *testing.T) {
	resetForTest(t)
	content := "export KEY=v1\nexport  KEY2=v2\nexport\tKEY3=v3\nexportKEY=v5\nexport_FOO=v6\nexport.FOO=v7\nexport exportFoo=v8\n"
	loadTestEnv(t, content)

	want := map[string]string{
		"KEY":        "v1",
		"KEY2":       "v2",
		"KEY3":       "v3",
		"exportKEY":  "v5",
		"export_FOO": "v6",
		"export.FOO": "v7",
		"exportFoo":  "v8",
	}
	assertEnvAll(t, want)
}

// TestLoadEnv_MergeMultipleFiles 验证多次 LoadEnv 合并：各自新增 key 保留，同名 key 由后加载文件覆盖。
func TestLoadEnv_MergeMultipleFiles(t *testing.T) {
	resetForTest(t)

	loadTestEnv(t, "KEY1=value1\nSHARED=from_file1")
	loadTestEnv(t, "KEY2=value2\nSHARED=from_file2")

	if v := Env("KEY1", ""); v != "value1" {
		t.Errorf("期望 'value1'，实际 %s", v)
	}
	if v := Env("KEY2", ""); v != "value2" {
		t.Errorf("期望 'value2'，实际 %s", v)
	}
	// 后加载的覆盖先前的
	if v := Env("SHARED", ""); v != "from_file2" {
		t.Errorf("期望 'from_file2'，实际 %s", v)
	}
}

// TestEnv_TypeConversion 验证 .env 文本经 Env 读取为 int / int64 / float64 / bool；
// 类型不符时 panic *TypeMismatchError。
func TestEnv_TypeConversion(t *testing.T) {
	resetForTest(t)
	content := `
INT_VAL=42
FLOAT_VAL=3.14
BOOL_VAL=true
STR_VAL=hello
`
	loadTestEnv(t, content)

	// string -> int
	if v := Env("INT_VAL", 0); v != 42 {
		t.Errorf("期望 42，实际 %d", v)
	}

	// string -> int64
	if v := Env("INT_VAL", int64(0)); v != 42 {
		t.Errorf("期望 42，实际 %d", v)
	}

	// string -> float64
	if v := Env("FLOAT_VAL", 0.0); v != 3.14 {
		t.Errorf("期望 3.14，实际 %f", v)
	}

	// string -> bool
	if v := Env("BOOL_VAL", false); v != true {
		t.Errorf("期望 true，实际 %v", v)
	}

	// 无法转换时 panic：key 存在但值类型不符，不再静默返回默认值
	assertTypeMismatchPanic(t, "STR_VAL", reflect.TypeFor[int](), reflect.TypeFor[string](), func() {
		Env("STR_VAL", 0)
	})
}

// TestEnv_OsEnvFallback 验证 .env 无对应 key 时回退 OS 环境变量；
// 通过嵌套 t.Setenv 同时锁定子测试结束后父测试环境值自动恢复。
func TestEnv_OsEnvFallback(t *testing.T) {
	const key = "MY_TEST_OS_ENV"
	t.Setenv(key, "parent_value")

	t.Run("fallback", func(t *testing.T) {
		resetForTest(t)
		t.Setenv(key, "os_value")
		if v := Env(key, "default"); v != "os_value" {
			t.Errorf("期望 'os_value'，实际 %s", v)
		}
	})

	if got, ok := os.LookupEnv(key); !ok || got != "parent_value" {
		t.Fatalf("子测试结束后父测试环境值应自动恢复为 parent_value，实际存在=%v 值=%q", ok, got)
	}
}

// TestEnv_OsEnvFallbackConversion 验证 OS 环境变量恒为 string，但宽松转换规则仍然生效：
// "8080"/"true"/"10s" 可解析为 int/bool/time.Duration；无法解析时按 key 存在但类型不符 panic。
func TestEnv_OsEnvFallbackConversion(t *testing.T) {
	t.Run("int", func(t *testing.T) {
		resetForTest(t)
		t.Setenv("ZCCONFIG_OS_PORT", "8080")
		if got := Env("ZCCONFIG_OS_PORT", 0); got != 8080 {
			t.Errorf("OS 字符串 8080 转 int 期望 8080，实际 %d", got)
		}
	})
	t.Run("bool", func(t *testing.T) {
		resetForTest(t)
		t.Setenv("ZCCONFIG_OS_DEBUG", "true")
		if got := Env("ZCCONFIG_OS_DEBUG", false); got != true {
			t.Errorf("OS 字符串 true 转 bool 期望 true，实际 %v", got)
		}
	})
	t.Run("duration", func(t *testing.T) {
		resetForTest(t)
		t.Setenv("ZCCONFIG_OS_TIMEOUT", "10s")
		if got := Env("ZCCONFIG_OS_TIMEOUT", time.Second); got != 10*time.Second {
			t.Errorf("OS 字符串 10s 转 Duration 期望 10s，实际 %v", got)
		}
	})
	t.Run("mismatch_panics", func(t *testing.T) {
		resetForTest(t)
		t.Setenv("ZCCONFIG_OS_BAD_PORT", "abc")
		assertTypeMismatchPanic(t, "ZCCONFIG_OS_BAD_PORT", reflect.TypeFor[int](), reflect.TypeFor[string](), func() {
			Env("ZCCONFIG_OS_BAD_PORT", 0)
		})
	})
}

// TestEnvAll 验证零拷贝返回的是内部存储（map[string]string），
// 装载阶段不做类型推断，数字字面量保留为原文。
func TestEnvAll(t *testing.T) {
	resetForTest(t)
	content := "A=1\nB=hello\n"
	loadTestEnv(t, content)

	all := EnvAll()
	if len(all) != 2 {
		t.Errorf("期望 2 个 key，实际 %d", len(all))
	}
	if v, ok := all["A"]; !ok || v != "1" {
		t.Errorf("期望 A=\"1\"（原文），实际 %v", v)
	}
	if v, ok := all["B"]; !ok || v != "hello" {
		t.Errorf("期望 B=\"hello\"，实际 %v", v)
	}

	// 零拷贝契约：通过 EnvAll 返回的 map 写入后，Env 必须立即读到新值。
	const probeKey = "ZCCONFIG_TEST_ENVALL_WRITE_THROUGH"
	all[probeKey] = "changed"
	if got := Env(probeKey, "default"); got != "changed" {
		t.Errorf("EnvAll 返回副本而非内部存储：写入后 Env 读到 %q", got)
	}
}

// TestEnv_BoolFromLiteralOneZero 验证 .env 中 "1"/"0" 作为文本由 strconv.ParseBool 解析为 bool，
// 与 OS 通道同一条解析路径（装载阶段不再把 1/0 推断为 int）。
func TestEnv_BoolFromLiteralOneZero(t *testing.T) {
	resetForTest(t)
	content := "BOOL_ONE=1\nBOOL_ZERO=0\n"
	loadTestEnv(t, content)

	if v := Env("BOOL_ONE", false); v != true {
		t.Errorf(".env 中 BOOL_ONE=1 期望 true，实际 %v", v)
	}
	if v := Env("BOOL_ZERO", true); v != false {
		t.Errorf(".env 中 BOOL_ZERO=0 期望 false，实际 %v", v)
	}
}

// 并发读写压力测试：并发 LoadEnv + Env + EnvAll 不应产生数据竞争（需以 `go test -race` 运行验证）
func TestConcurrent_LoadEnvAndEnv(t *testing.T) {
	resetForTest(t)
	path := writeTestFile(t, "KEY=value\n")
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := LoadEnv(path); err != nil {
				t.Errorf("LoadEnv 失败: %v", err)
			}
			if v := Env("KEY", ""); v != "value" {
				t.Errorf("Env(KEY) 期望 'value'，实际 %q", v)
			}
			_ = EnvAll()
		}()
	}
	wg.Wait()
	// EnvAll 返回内部零拷贝引用，在 goroutine 内遍历其内容会与 LoadEnv 的写入
	// 构成数据竞争，因此内容断言统一放在 wg.Wait() 之后
	all := EnvAll()
	if v, ok := all["KEY"]; !ok || v != "value" {
		t.Errorf("EnvAll 期望 KEY=value，实际 %v（全部内容 %v）", v, all)
	}
}

// TestLoadEnv_FileNotFound 验证加载不存在的文件返回错误，且错误信息包含文件路径。
func TestLoadEnv_FileNotFound(t *testing.T) {
	resetForTest(t)
	path := filepath.Join(t.TempDir(), "not_exist.env")
	err := LoadEnv(path)
	if err == nil {
		t.Fatalf("加载不存在的文件期望返回错误")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("错误信息期望包含文件路径 %q，实际 %q", path, err.Error())
	}
}

// TestLoadEnv_ReadDirectoryError 验证路径指向目录（读取失败）时返回错误，错误信息包含文件路径。
func TestLoadEnv_ReadDirectoryError(t *testing.T) {
	resetForTest(t)
	dir := t.TempDir()
	err := LoadEnv(dir)
	if err == nil {
		t.Fatalf("加载目录路径期望返回错误")
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("错误信息期望包含文件路径 %q，实际 %q", dir, err.Error())
	}
	if !strings.Contains(err.Error(), "打开 .env 文件失败") {
		t.Errorf("错误信息期望包含打开失败前缀，实际 %q", err.Error())
	}
}

// TestLoadEnv_InvalidInputs 验证非法配置 fail-fast：返回错误、错误含文件路径与解析原因，
// 且不污染已有 envData（旧值不变、新 key 不泄漏）。
func TestLoadEnv_InvalidInputs(t *testing.T) {
	for _, tt := range []struct {
		name       string
		content    string
		wantSubstr string
	}{
		{"no_delimiter_eof", "INVALID LINE", "key 不能为空"},
		{"no_delimiter_with_newline", "INVALID LINE\n", "unexpected character"},
		{"empty_key", "=empty_key\n", "key 不能为空"},
		{"hyphen_key", "BAD-KEY=value\n", `unexpected character "-"`},
		{"export_only_space_eof", "export ", "zero length string"},
		{"space_key", "BAD KEY=value\n", `key "BAD KEY" 含非法字符 ' '`},
		{"uppercase_export", "EXPORT KEY=value\n", `key "EXPORT KEY" 含非法字符 ' '`},
		{"unterminated_quote", "KEY=\"unterminated\n", "unterminated quoted value"},
		{"trailing_junk", "KEY=\"value\" junk\n", "unexpected character"},
		{"trailing_junk_eof", "KEY=\"value\" junk", "key 不能为空"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			seedPath := writeTestFile(t, "OLD_KEY=old\n")
			if err := LoadEnv(seedPath); err != nil {
				t.Fatalf("加载基线文件失败: %v", err)
			}

			badPath := writeTestFile(t, tt.content)
			err := LoadEnv(badPath)
			if err == nil {
				t.Fatalf("非法输入 %q 期望返回错误，实际为 nil", tt.content)
			}
			if !strings.Contains(err.Error(), badPath) {
				t.Errorf("错误信息期望包含文件路径 %q，实际 %q", badPath, err.Error())
			}
			if !strings.Contains(err.Error(), "解析 .env 文件失败") {
				t.Errorf("错误信息期望包含解析失败前缀，实际 %q", err.Error())
			}
			if !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Errorf("错误信息期望包含 %q，实际 %q", tt.wantSubstr, err.Error())
			}
			assertEnvAll(t, map[string]string{"OLD_KEY": "old"})
		})
	}
}

// TestLoadEnv_ErrorDoesNotLeakSensitiveValue 验证解析错误经过脱敏，不携带原始行或 value 片段，
// 避免密码、令牌等敏感配置写入日志；同时确认失败不会把解析中的半份数据写入 envData。
func TestLoadEnv_ErrorDoesNotLeakSensitiveValue(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		secret  string
	}{
		{"unterminated_double_quote", "PASSWORD=\"s3cr3t-token\n", "s3cr3t-token"},
		{"unterminated_single_quote", "PASSWORD='s3cr3t-token\n", "s3cr3t-token"},
		{"bad_key_character", "BAD-KEY=s3cr3t-token\n", "s3cr3t-token"},
		{"trailing_junk", "PASSWORD=\"value\" junk-secret\n", "junk-secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			badPath := writeTestFile(t, tt.content)
			err := LoadEnv(badPath)
			if err == nil {
				t.Fatalf("非法输入期望返回错误")
			}
			if !strings.Contains(err.Error(), badPath) {
				t.Errorf("错误信息期望包含文件路径 %q，实际 %q", badPath, err.Error())
			}
			if strings.Contains(err.Error(), tt.secret) {
				t.Errorf("错误信息泄漏了敏感片段 %q：%q", tt.secret, err.Error())
			}
			if got := EnvAll(); len(got) != 0 {
				t.Errorf("加载失败后 envData 期望为空，实际 %v", got)
			}
		})
	}
}

// 加载失败不污染已有数据：失败文件在非法行前包含会覆盖旧 key 和新增 key 的有效行，
// 失败后旧值不得改变、新 key 不得泄漏，锁死整文件解析成功后才合并的原子性。
func TestLoadEnv_FailureDoesNotPollute(t *testing.T) {
	resetForTest(t)
	goodPath := writeTestFile(t, "GOOD_KEY=good_value\nOLD_KEY=old\n")
	if err := LoadEnv(goodPath); err != nil {
		t.Fatalf("LoadEnv 合法文件失败: %v", err)
	}

	badPath := writeTestFile(t, "OLD_KEY=changed\nNEW_BEFORE_ERROR=must_not_leak\nBAD-KEY=value\n")
	err := LoadEnv(badPath)
	if err == nil {
		t.Fatalf("LoadEnv 含非法 key 的文件期望返回错误")
	}
	if !strings.Contains(err.Error(), badPath) {
		t.Errorf("错误信息期望包含文件路径 %q，实际 %q", badPath, err.Error())
	}
	if !strings.Contains(err.Error(), `unexpected character "-"`) {
		t.Errorf("错误信息期望包含非法字符描述，实际 %q", err.Error())
	}

	if v := Env("GOOD_KEY", "fallback"); v != "good_value" {
		t.Errorf("加载失败后期望先前 key 仍可读 'good_value'，实际 %q", v)
	}
	if v := Env("OLD_KEY", "fallback"); v != "old" {
		t.Errorf("加载失败后期望旧值保持 'old'，实际 %q", v)
	}
	if v := Env("NEW_BEFORE_ERROR", "fallback"); v != "fallback" {
		t.Errorf("加载失败后期望非法行前的有效新 key 不泄漏，实际 %q", v)
	}
	if got := EnvAll(); len(got) != 2 {
		t.Errorf("加载失败后 envData 期望保持 2 个 key，实际 %d：%v", len(got), got)
	}
}

// TestLoadEnv_BasicAssignment 覆盖基本赋值、空白裁剪、空值、多等号、无末尾换行与重复 key（最后生效）。
func TestLoadEnv_BasicAssignment(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"basic", "KEY=value\n", map[string]string{"KEY": "value"}},
		{"spaces_around_equals", "KEY = value\n", map[string]string{"KEY": "value"}},
		{"leading_indent", "  KEY=value\n", map[string]string{"KEY": "value"}},
		{"trailing_key_spaces", "KEY   =value\n", map[string]string{"KEY": "value"}},
		{"trailing_value_spaces", "KEY=value   \n", map[string]string{"KEY": "value"}},
		{"internal_spaces", "KEY=value with spaces\n", map[string]string{"KEY": "value with spaces"}},
		{"empty_value", "KEY=\n", map[string]string{"KEY": ""}},
		{"empty_value_eof", "KEY=", map[string]string{"KEY": ""}},
		{"single_quoted_empty", "KEY=''\n", map[string]string{"KEY": ""}},
		{"double_quoted_empty", "KEY=\"\"\n", map[string]string{"KEY": ""}},
		{"value_contains_equals", "KEY=a=b=c\n", map[string]string{"KEY": "a=b=c"}},
		{"no_trailing_newline", "KEY=value", map[string]string{"KEY": "value"}},
		{"duplicate_key_last_wins", "KEY=first\nKEY=second\n", map[string]string{"KEY": "second"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_Comments 覆盖整行注释、行尾注释与 # 作为字面量的边界（# 前需有空白才算注释）。
func TestLoadEnv_Comments(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"full_line_comment", "# comment\nKEY=value\n", map[string]string{"KEY": "value"}},
		{"indented_comment", "  # comment\nKEY=value\n", map[string]string{"KEY": "value"}},
		{"trailing_comment", "KEY=value # comment\n", map[string]string{"KEY": "value"}},
		{"hash_without_space_is_literal", "KEY=value#literal\n", map[string]string{"KEY": "value#literal"}},
		{"leading_hash_is_literal", "KEY=#literal\n", map[string]string{"KEY": "#literal"}},
		{"double_quoted_hash", "KEY=\"value#literal\"\n", map[string]string{"KEY": "value#literal"}},
		{"single_quoted_hash", "KEY='value#literal'\n", map[string]string{"KEY": "value#literal"}},
		{"double_quoted_then_comment", "KEY=\"value#literal\" # comment\n", map[string]string{"KEY": "value#literal"}},
		{"single_quoted_then_comment", "KEY='value#literal' # comment\n", map[string]string{"KEY": "value#literal"}},
		{"comment_only_eof", "# trailing comment without newline", map[string]string{}},
		{"quoted_comment_without_space", "KEY=\"value\"#comment\n", map[string]string{"KEY": "value"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_QuotesAndMultiline 覆盖单/双引号、引号嵌套、未加引号值中的引号与跨行引号值。
func TestLoadEnv_QuotesAndMultiline(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"double_quoted", "KEY=\"value\"\n", map[string]string{"KEY": "value"}},
		{"single_quoted", "KEY='value'\n", map[string]string{"KEY": "value"}},
		{"double_quotes_around_single", "KEY=\"'value'\"\n", map[string]string{"KEY": "'value'"}},
		{"single_quotes_around_double", "KEY='\"value\"'\n", map[string]string{"KEY": `"value"`}},
		{"unquoted_with_quotes", "KEY=abc\"def\"\n", map[string]string{"KEY": "abc\"def\""}},
		{"single_quoted_multiline", "KEY='line1\nline2'\n", map[string]string{"KEY": "line1\nline2"}},
		{"double_quoted_multiline", "KEY=\"line1\nline2\"\n", map[string]string{"KEY": "line1\nline2"}},
		{"double_quoted_escape_newline", "KEY=\"line1\\nline2\"\n", map[string]string{"KEY": "line1\nline2"}},
		{"quoted_trailing_comment", "KEY=\"value\" # comment\n", map[string]string{"KEY": "value"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_DoubleQuoteEscapes 覆盖双引号转义规则；单引号不做转义，未知转义去掉反斜杠。
func TestLoadEnv_DoubleQuoteEscapes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"newline", "KEY=\"a\\nb\"\n", map[string]string{"KEY": "a\nb"}},
		{"carriage_return", "KEY=\"a\\rb\"\n", map[string]string{"KEY": "a\rb"}},
		{"backslash", "KEY=\"a\\\\b\"\n", map[string]string{"KEY": "a\\b"}},
		{"double_quote", "KEY=\"a\\\"b\"\n", map[string]string{"KEY": "a\"b"}},
		{"dollar", "KEY=\"a\\$b\"\n", map[string]string{"KEY": "a$b"}},
		{"unknown_escape", "KEY=\"a\\qb\"\n", map[string]string{"KEY": "aqb"}},
		{"single_quoted_backslash_n", "KEY='a\\nb'\n", map[string]string{"KEY": "a\\nb"}},
		{"single_quoted_escaped_quote", "KEY='a\\'b'\n", map[string]string{"KEY": "a\\'b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_VariableExpansion 覆盖 $VAR/${VAR} 展开、未定义变量、引号与转义对展开的影响，
// 以及仅识别大写变量名、只使用当前文件已解析 key 的规则。
func TestLoadEnv_VariableExpansion(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"simple_var", "BASE=file\nPATH=$BASE/x\n", map[string]string{"BASE": "file", "PATH": "file/x"}},
		{"braced_var", "BASE=file\nPATH=${BASE}/x\n", map[string]string{"BASE": "file", "PATH": "file/x"}},
		{"undefined_var", "PATH=$MISSING/x\n", map[string]string{"PATH": "/x"}},
		{"double_quoted", "BASE=file\nPATH=\"$BASE/x\"\n", map[string]string{"BASE": "file", "PATH": "file/x"}},
		{"single_quoted_literal", "BASE=file\nPATH='$BASE/x'\n", map[string]string{"BASE": "file", "PATH": "$BASE/x"}},
		{"escaped_dollar_unquoted", "PATH=\\$BASE/x\n", map[string]string{"PATH": "$BASE/x"}},
		{"escaped_braces_unquoted", "PATH=\\${BASE}/x\n", map[string]string{"PATH": "${BASE}/x"}},
		{"lowercase_not_expanded", "base=file\nPATH=$base\n", map[string]string{"base": "file", "PATH": "$base"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_ExpansionIgnoresOSEnv 验证变量展开来源不含 OS 环境变量：仅能使用当前文件已解析的 key。
func TestLoadEnv_ExpansionIgnoresOSEnv(t *testing.T) {
	resetForTest(t)
	t.Setenv("ZCCONFIG_EXPAND_OS_ONLY", "from_os")
	loadTestEnv(t, "DERIVED=$ZCCONFIG_EXPAND_OS_ONLY/x\n")

	if got := Env("DERIVED", "fallback"); got != "/x" {
		t.Errorf("展开不应读取 OS 环境变量：期望 \"/x\"，实际 %q", got)
	}
}

// TestLoadEnv_KeySyntaxAndDelimiters 覆盖合法 key 字符与 = / : 分隔符；只按首个分隔符切分。
func TestLoadEnv_KeySyntaxAndDelimiters(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"letters_digits_underscore", "KEY_1=value\n", map[string]string{"KEY_1": "value"}},
		{"unicode_letters", "配置=value\n", map[string]string{"配置": "value"}},
		{"dot_key", "FOO.BAR=value\n", map[string]string{"FOO.BAR": "value"}},
		{"export_equals_plain_key", "export=value\n", map[string]string{"export": "value"}},
		{"colon_separator", "KEY: value\n", map[string]string{"KEY": "value"}},
		{"colon_without_space", "KEY:value\n", map[string]string{"KEY": "value"}},
		{"colon_value_with_equals", "KEY: a=b\n", map[string]string{"KEY": "a=b"}},
		{"numeric_key", "123=value\n", map[string]string{"123": "value"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_LineEndings 覆盖 LF、CRLF、单独 CR 与文件末尾无换行。
func TestLoadEnv_LineEndings(t *testing.T) {
	for _, tt := range []struct {
		name    string
		content string
		want    map[string]string
	}{
		{"lf", "A=1\nB=2\n", map[string]string{"A": "1", "B": "2"}},
		{"crlf", "A=1\r\nB=2\r\n", map[string]string{"A": "1", "B": "2"}},
		{"cr_only", "A=1\rB=2\r", map[string]string{"A": "1", "B": "2"}},
		{"no_trailing_newline", "A=1\nB=2", map[string]string{"A": "1", "B": "2"}},
		{"blank_only", "\n  \t \n", map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			loadTestEnv(t, tt.content)
			assertEnvAll(t, tt.want)
		})
	}
}

// TestLoadEnv_ValidCorpus 用完整有效语料校验解析结果与显式期望 map 完全一致，
// 确认 EnvAll 返回解析后文本而非原始字节，且不写入进程环境变量。
func TestLoadEnv_ValidCorpus(t *testing.T) {
	resetForTest(t)
	const corpus = "# basic\n" +
		"APP_NAME=demo\n" +
		"APP_PORT = 8080\n" +
		"EMPTY=\n" +
		"QUOTED_EMPTY=\"\"\n" +
		"\n" +
		"# comments\n" +
		"HASH=value#literal\n" +
		"COMMENTED=value # comment\n" +
		"QUOTED_HASH=\"value#literal\" # comment\n" +
		"\n" +
		"# quotes and escapes\n" +
		"SINGLE='line1\nline2'\n" +
		"DOUBLE=\"line1\\nline2\"\n" +
		"ESCAPED=\"a\\\"b\\\\c\"\n" +
		"\n" +
		"# expansion\n" +
		"BASE=file\n" +
		"DERIVED=${BASE}/child\n" +
		"LITERAL='$BASE'\n" +
		"ESCAPED_DOLLAR=\\$BASE\n" +
		"\n" +
		"# yaml-ish\n" +
		"COLON: value\n" +
		"COLON_EQUALS: a=b\n" +
		"\n" +
		"# extra compatibility\n" +
		"export EXPORTED_KEY=exported\n" +
		"ESCAPED_BRACES=\\${BASE}/y\n" +
		"UNKNOWN_ESCAPE=\"a\\qb\"\n" +
		"SINGLE_BACKSLASH='a\\nb'\n" +
		"SINGLE_ESCAPED_QUOTE='a\\'b'\n" +
		"LEADING_HASH=#literal\n" +
		"MULTILINE_DOUBLE=\"line1\nline2\"\n"

	want := map[string]string{
		"APP_NAME":             "demo",
		"APP_PORT":             "8080",
		"EMPTY":                "",
		"QUOTED_EMPTY":         "",
		"HASH":                 "value#literal",
		"COMMENTED":            "value",
		"QUOTED_HASH":          "value#literal",
		"SINGLE":               "line1\nline2",
		"DOUBLE":               "line1\nline2",
		"ESCAPED":              "a\"b\\c",
		"BASE":                 "file",
		"DERIVED":              "file/child",
		"LITERAL":              "$BASE",
		"ESCAPED_DOLLAR":       "$BASE",
		"COLON":                "value",
		"COLON_EQUALS":         "a=b",
		"EXPORTED_KEY":         "exported",
		"ESCAPED_BRACES":       "${BASE}/y",
		"UNKNOWN_ESCAPE":       "aqb",
		"SINGLE_BACKSLASH":     "a\\nb",
		"SINGLE_ESCAPED_QUOTE": "a\\'b",
		"LEADING_HASH":         "#literal",
		"MULTILINE_DOUBLE":     "line1\nline2",
	}

	before := make(map[string]struct {
		val string
		ok  bool
	}, len(want))
	for key := range want {
		val, ok := os.LookupEnv(key)
		before[key] = struct {
			val string
			ok  bool
		}{val: val, ok: ok}
	}

	loadTestEnv(t, corpus)
	if got := EnvAll(); !reflect.DeepEqual(got, want) {
		t.Errorf("LoadEnv 解析结果与期望不一致：\n got=%#v\nwant=%#v", got, want)
	}
	// EnvAll 返回的是解析后的文本：行尾注释已移除、变量已展开。
	if got := Env("COMMENTED", "fallback"); got != "value" {
		t.Errorf("Env(COMMENTED) 期望解析后文本 %q，实际 %q", "value", got)
	}
	// LoadEnv 只写内部 envData，不调用 os.Setenv。
	for key := range want {
		val, ok := os.LookupEnv(key)
		if ok != before[key].ok || val != before[key].val {
			t.Errorf("LoadEnv 改动了进程环境变量 %q：之前 (%q,%v)，之后 (%q,%v)", key, before[key].val, before[key].ok, val, ok)
		}
	}
}

// TestLoadEnv_MigrationRisks 锁死迁移风险语义：未加引号 $VAR 展开、单引号与 \$ 保留字面量、
// 双引号 \n 变真实换行、单引号 \n 保持字面量、行尾注释移除、value#literal 保留 #。
func TestLoadEnv_MigrationRisks(t *testing.T) {
	resetForTest(t)
	loadTestEnv(t, "BASE=file\n"+
		"UNQUOTED=$BASE\n"+
		"SINGLE='$BASE'\n"+
		"ESCAPED=\\$BASE\n"+
		"DOUBLE=\"a\\nb\"\n"+
		"SINGLE_NEWLINE='a\\nb'\n"+
		"COMMENTED=value # comment\n"+
		"HASH=value#literal\n")

	assertEnvAll(t, map[string]string{
		"BASE":           "file",
		"UNQUOTED":       "file",
		"SINGLE":         "$BASE",
		"ESCAPED":        "$BASE",
		"DOUBLE":         "a\nb",
		"SINGLE_NEWLINE": "a\\nb",
		"COMMENTED":      "value",
		"HASH":           "value#literal",
	})
}

// TestEnv_DotEnvOverridesOSEnv 验证查找优先级不变：同一 key 在 .env 与 OS 中都存在时，
// .env 内部存储优先（包括空值 KEY=，不会回退到 OS 环境变量）。
func TestEnv_DotEnvOverridesOSEnv(t *testing.T) {
	for _, tt := range []struct {
		name    string
		fileVal string
		want    string
	}{
		{"non_empty_value", "from_file", "from_file"},
		{"empty_value", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			const key = "ZCCONFIG_ENV_PRIORITY"
			t.Setenv(key, "from_os")
			loadTestEnv(t, key+"="+tt.fileVal+"\n")

			if got := Env(key, "fallback"); got != tt.want {
				t.Errorf("Env 优先级期望 .env 值 %q，实际 %q", tt.want, got)
			}
		})
	}
}

// TestLoadEnv_Utf8Bom 验证首行 UTF-8 BOM 被剥离后 key 可正常读取，覆盖带换行与单行无换行文件。
func TestLoadEnv_Utf8Bom(t *testing.T) {
	t.Run("with_newline", func(t *testing.T) {
		resetForTest(t)
		loadTestEnv(t, "\ufeffAPP_NAME=bom_app\nOTHER_KEY=v\n")

		assertEnvAll(t, map[string]string{"APP_NAME": "bom_app", "OTHER_KEY": "v"})
	})

	t.Run("single_line_without_newline", func(t *testing.T) {
		resetForTest(t)
		loadTestEnv(t, "\ufeffAPP_NAME=bom_app")

		assertEnvAll(t, map[string]string{"APP_NAME": "bom_app"})
	})
}

// TestLoadEnv_BOMIndentedFirstLine 验证 BOM 后缩进的 export、含等号注释、普通键与空行，并保留 BOM 前空白的兼容性。
func TestLoadEnv_BOMIndentedFirstLine(t *testing.T) {
	for _, leading := range []struct {
		name  string
		value string
	}{
		{"bom_first", ""},
		{"whitespace_before_bom", " \t"},
	} {
		for _, indent := range []struct {
			name  string
			value string
		}{
			{"spaces", "  "},
			{"tabs", "\t\t"},
		} {
			for _, tt := range []struct {
				name  string
				first string
				want  map[string]string
			}{
				{"export", "export \tFIRST=ok", map[string]string{"FIRST": "ok", "SECOND": "kept"}},
				{"comment", "# COMMENT=must_not_load", map[string]string{"SECOND": "kept"}},
				{"key", "FIRST=ok", map[string]string{"FIRST": "ok", "SECOND": "kept"}},
				{"blank", "", map[string]string{"SECOND": "kept"}},
			} {
				t.Run(leading.name+"/"+indent.name+"/"+tt.name, func(t *testing.T) {
					resetForTest(t)
					loadTestEnv(t, leading.value+"\ufeff"+indent.value+tt.first+"\n \texport SECOND=kept\n")
					if got := EnvAll(); !reflect.DeepEqual(got, tt.want) {
						t.Errorf("EnvAll 完整键值集合不一致：期望 %#v，实际 %#v", tt.want, got)
					}
				})
			}
		}
	}
}

// TestEnv_NilInterfaceDefKeyExistsPanics 验证键存在、目标为接口类型且默认值为 nil 时，
// 值未实现该接口属于类型不符：panic 的期望类型报接口本身；绕过 LoadEnv 直接写 envData
// 是为了构造 LoadEnv 无法产生的 any 类型值（string 写入后以 error 接口读取）。
func TestEnv_NilInterfaceDefKeyExistsPanics(t *testing.T) {
	resetForTest(t)
	envMu.Lock()
	envData["SOME_KEY"] = "some-value"
	envMu.Unlock()

	assertTypeMismatchPanic(t, "SOME_KEY", reflect.TypeFor[error](), reflect.TypeFor[string](), func() {
		Env[error]("SOME_KEY", nil)
	})
}

// TestEnv_NamedBoolConversion 验证 .env 文本与 OS 字符串均可转换为具名 bool。
func TestEnv_NamedBoolConversion(t *testing.T) {
	type Flag bool
	for _, source := range []string{"file", "os"} {
		for _, tt := range []struct {
			input string
			want  Flag
		}{
			{"0", false},
			{"1", true},
			{"false", false},
			{"true", true},
		} {
			t.Run(source+"/"+tt.input, func(t *testing.T) {
				resetForTest(t)
				const key = "ZCCONFIG_NAMED_BOOL"
				if source == "file" {
					loadTestEnv(t, key+"="+tt.input+"\n")
				} else {
					t.Setenv(key, tt.input)
				}
				if got := Env(key, !tt.want); got != tt.want {
					t.Errorf("Env(%q, %v) 期望 %T(%v)，实际 %T(%v)", key, !tt.want, tt.want, tt.want, got, got)
				}
			})
		}
	}
}

// TestEnv_NamedStringConversion 验证 .env 和 OS 来源的字符串可读取为具名 string。
func TestEnv_NamedStringConversion(t *testing.T) {
	type Label string
	for _, source := range []string{"file", "os"} {
		t.Run(source, func(t *testing.T) {
			resetForTest(t)
			const key = "ZCCONFIG_NAMED_STRING"
			if source == "file" {
				loadTestEnv(t, key+"=hello\n")
			} else {
				t.Setenv(key, "hello")
			}
			if got := Env(key, Label("fallback")); got != Label("hello") {
				t.Errorf("Env 期望 Label(hello)，实际 %T(%q)", got, got)
			}
		})
	}
}

// TestEnv_DurationUnits 验证 .env 文本必须带时间单位才能读取为 time.Duration：
// "30s" 得到 30 秒；裸数字 "30"（含带引号形式）缺少单位，属类型不符 panic，
// 不会像改动前那样被推断为 int 后静默转成 30ns。
func TestEnv_DurationUnits(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
	}{
		{"raw_number", "30"},
		{"double_quoted_number", `"30"`},
		{"single_quoted_number", "'30'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetForTest(t)
			const key = "ZCCONFIG_DURATION_UNITS"
			loadTestEnv(t, key+"="+tt.input+"\n")
			assertTypeMismatchPanic(t, key, reflect.TypeFor[time.Duration](), reflect.TypeFor[string](), func() {
				Env(key, 5*time.Second)
			})
		})
	}

	t.Run("explicit_seconds", func(t *testing.T) {
		resetForTest(t)
		const key = "ZCCONFIG_DURATION_UNITS"
		loadTestEnv(t, key+"=30s\n")
		if got := Env(key, 5*time.Second); got != 30*time.Second {
			t.Errorf("Env 值 %q 配默认 5s 期望 30s，实际 %v", "30s", got)
		}
	})
}

// --- 装载侧不做类型推断：原文保留、通道差分、有损字面量 fail-fast ---

// envReadResult 描述一次 Env[T] 读取的可比较结果：成功值，或 panic 的 *TypeMismatchError 诊断类型。
// 不比较错误消息，因为消息内含 key，而差分用例的两条通道使用不同 key。
type envReadResult struct {
	value    string
	panicked bool
	expected reflect.Type
	actual   reflect.Type
}

// readEnvOutcome 执行一次读取并归一为 envReadResult，供两条通道逐项比对。
func readEnvOutcome[T any](f func() T) (res envReadResult) {
	defer func() {
		if r := recover(); r != nil {
			res.panicked = true
			var mismatch *TypeMismatchError
			if err, ok := r.(error); ok && errors.As(err, &mismatch) {
				res.expected = mismatch.Expected
				res.actual = mismatch.Actual
			}
		}
	}()
	res.value = fmt.Sprint(f())
	return res
}

// assertEnvChannelParity 断言同一字面量经 .env 与 OS 环境变量两条通道读取为 T 时结果完全一致
// （同成功且值相等，或同 panic 且期望/实际类型相等）。
func assertEnvChannelParity[T any](t *testing.T, fileKey, osKey string, def T) {
	t.Helper()
	fileRes := readEnvOutcome(func() T { return Env(fileKey, def) })
	osRes := readEnvOutcome(func() T { return Env(osKey, def) })
	if fileRes != osRes {
		t.Errorf("key %q/%q 通道不一致：.env=%+v，OS=%+v", fileKey, osKey, fileRes, osRes)
	}
}

// TestEnv_ChannelParity 是本模块的权威差分用例：同一字面量分别经 .env 文件与 OS 环境变量作为存储来源，
// 对每个目标类型的读取结果（成功值或 panic 的诊断类型）必须完全一致。
// 权威依据：两条通道的存储值都是文本，Env[T] 只在读取侧解析；os.LookupEnv 天然提供纯文本源。
// .env 通道一次性加载全部字面量；OS 通道用 t.Setenv（含 t.Setenv 的用例不得 t.Parallel）。
func TestEnv_ChannelParity(t *testing.T) {
	resetForTest(t)
	literals := []string{
		"123", "-1", "200", "99.99", "1e3", "007", "+5", "true", "2", "1", "0",
		"10s", "1h30m", "abc", "hello", "1.0", "99999999999999999999",
	}

	var content strings.Builder
	for i, literal := range literals {
		fmt.Fprintf(&content, "ZCCONFIG_PARITY_FILE_%d=%s\n", i, literal)
	}
	loadTestEnv(t, content.String())
	for i, literal := range literals {
		t.Setenv(fmt.Sprintf("ZCCONFIG_PARITY_OS_%d", i), literal)
	}

	for i, literal := range literals {
		fileKey := fmt.Sprintf("ZCCONFIG_PARITY_FILE_%d", i)
		osKey := fmt.Sprintf("ZCCONFIG_PARITY_OS_%d", i)
		t.Run(fmt.Sprintf("literal_%d_%s", i, literal), func(t *testing.T) {
			assertEnvChannelParity(t, fileKey, osKey, "")
			assertEnvChannelParity(t, fileKey, osKey, 0)
			assertEnvChannelParity(t, fileKey, osKey, int8(0))
			assertEnvChannelParity(t, fileKey, osKey, int64(0))
			assertEnvChannelParity(t, fileKey, osKey, uint(0))
			assertEnvChannelParity(t, fileKey, osKey, float32(0))
			assertEnvChannelParity(t, fileKey, osKey, 0.0)
			assertEnvChannelParity(t, fileKey, osKey, false)
			assertEnvChannelParity(t, fileKey, osKey, time.Duration(0))
		})
	}
}

// TestEnv_RawTextPreserved 验证装载阶段不再推断类型：数字/布尔字面量以 string 读取时返回文件原文
// （含前导零、尾随零、指数、大写布尔、正负号），且 EnvAll 的 value 全部为 string。
func TestEnv_RawTextPreserved(t *testing.T) {
	resetForTest(t)
	loadTestEnv(t, "ZERO_PAD=007\nTRAIL_ZERO=1.50\nEXPONENT=1e3\nUPPER_TRUE=TRUE\nPLUS=+5\nNEG_ZERO=-0\nQUOTED=\"123\"\n")

	want := map[string]string{
		"ZERO_PAD":   "007",
		"TRAIL_ZERO": "1.50",
		"EXPONENT":   "1e3",
		"UPPER_TRUE": "TRUE",
		"PLUS":       "+5",
		"NEG_ZERO":   "-0",
		"QUOTED":     "123",
	}
	for key, wantVal := range want {
		// 默认值带不可能出现的空格，防止“返回默认值”被误判为读取成功
		if got := Env(key, " fallback "); got != wantVal {
			t.Errorf("Env(%q, string) 期望原文 %q，实际 %q", key, wantVal, got)
		}
	}

	all := EnvAll()
	if len(all) != len(want) {
		t.Fatalf("EnvAll 期望 %d 个 key，实际 %d：%v", len(want), len(all), all)
	}
	for key, wantVal := range want {
		got, ok := all[key]
		if !ok {
			t.Errorf("EnvAll 缺少 key %q", key)
			continue
		}
		if got != wantVal {
			t.Errorf("EnvAll[%q] 期望原文 %q，实际 %q", key, wantVal, got)
		}
	}
}

// TestEnv_LossyLiteralFailFast 验证改动前因装载侧类型推断而被静默接受的字面量，
// 现在一律 panic(*TypeMismatchError)：窄化溢出、无符号负数、float→int 截断、
// 裸数字当作 time.Duration、非法 bool 字面量。改动前这些行分别得到 -56 / 18446744073709551615 / 99 / 30ns / true。
func TestEnv_LossyLiteralFailFast(t *testing.T) {
	resetForTest(t)
	loadTestEnv(t, "OUT_OF_RANGE=200\nNEGATIVE=-1\nFRACTION=99.99\nNO_UNIT=30\nBOOL_TWO=2\n")

	assertTypeMismatchPanic(t, "OUT_OF_RANGE", reflect.TypeFor[int8](), reflect.TypeFor[string](), func() {
		Env("OUT_OF_RANGE", int8(0))
	})
	assertTypeMismatchPanic(t, "NEGATIVE", reflect.TypeFor[uint](), reflect.TypeFor[string](), func() {
		Env("NEGATIVE", uint(0))
	})
	assertTypeMismatchPanic(t, "FRACTION", reflect.TypeFor[int](), reflect.TypeFor[string](), func() {
		Env("FRACTION", 0)
	})
	assertTypeMismatchPanic(t, "NO_UNIT", reflect.TypeFor[time.Duration](), reflect.TypeFor[string](), func() {
		Env("NO_UNIT", time.Second)
	})
	assertTypeMismatchPanic(t, "BOOL_TWO", reflect.TypeFor[bool](), reflect.TypeFor[string](), func() {
		Env("BOOL_TWO", false)
	})
}

// TestEnv_LargeIntegerText 验证超出 int64 的整数不再被推断或截断：
// 文本读取完整保留（与 OS 通道一致），整数读取按 strconv 规则失败并 panic。
func TestEnv_LargeIntegerText(t *testing.T) {
	resetForTest(t)
	const literal = "99999999999999999999"
	loadTestEnv(t, "BIG="+literal+"\n")

	if got := Env("BIG", ""); got != literal {
		t.Errorf("Env(BIG, string) 期望原文 %q，实际 %q", literal, got)
	}
	assertTypeMismatchPanic(t, "BIG", reflect.TypeFor[int](), reflect.TypeFor[string](), func() {
		Env("BIG", 0)
	})
}
