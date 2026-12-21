package zcconfig

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

var (
	envMu   sync.RWMutex
	envData = make(map[string]string)
)

// LoadEnv 读取 .env 文件，将键值对以文本形式存入 env 存储。
// 装载阶段不推断类型：值的类型由读取方（Env[T]）决定，Env 在读取时把文本解析为 T。
//
// 解析规则支持常用 .env 语法：
//   - 基本赋值与冒号分隔：KEY=value、KEY: value
//   - 小写 export 前缀：export KEY=value（仅小写，兼容多个空格/Tab）
//   - 注释：整行 # 注释、未加引号值的行尾注释（# 前需有空白）、引号内 # 按字面量保留
//   - 引号与多行值：单引号字面量（不转义、不展开变量）、双引号（转义与变量展开）、跨行值
//   - 双引号转义：\n \r \\ \" \$，未知转义 \x 去掉反斜杠
//   - 变量展开：$VAR 与 ${VAR} 展开为当前文件已解析 key 的值，未定义展开为空串；
//     只识别大写字母、数字与下划线组成的变量名；单引号内与转义 \$ 不展开
//   - 重复 key 最后一个生效；key 允许 Unicode 字母、数字、_ 与 .
//   - 文件换行支持 LF、CRLF 与单独 CR，末尾可以没有换行
//
// 非法配置 fail-fast 并返回错误，不合并任何部分结果：无 = 或 : 的行、空 key、
// 含非法字符（含空白、连字符等）的 key、未闭合引号、引号后跟非法内容等。
// 为了不泄漏敏感配置，解析错误不会携带原始行或 value 片段。
//
// 行为约定：
//   - 只写入内部 envData，不写入进程环境变量（不调用 os.Setenv）；
//   - 多次调用 LoadEnv 时后加载覆盖先加载；
//   - Env[T] 查找顺序为 envData 优先于 OS 环境变量；
//   - 首行 UTF-8 BOM（\uFEFF，含 BOM 前有空白的情况）会被自动剥离，兼容 Windows 记事本；
//   - 空 key、key 内部空白一律报错；
//   - key 按 Unicode 字符校验，支持 Unicode 字母；
//   - 不限制单行长度（无 1MB 上限），也不新增文件总大小限制。
//
// 值的文本是解析后的结果（去掉引号、转义处理、注释移除与变量展开后），
// 不再是原始文件字节：空值（KEY=）存为空字符串，键仍然存在。
// 先解析并校验到局部 map，整个文件成功后才加锁合并到全局存储，
// 因此加载失败（文件不存在、读取失败、语法错误、非法 key）不会修改已有数据。
// 错误信息包含文件路径，便于多文件加载场景定位问题。
func LoadEnv(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("打开 .env 文件失败: %s: %w", path, err)
	}

	values := make(map[string]string)
	if err := parseEnv(string(stripFirstLineBOM(string(data))), values); err != nil {
		return fmt.Errorf("解析 .env 文件失败: %s: %w", path, err)
	}
	if err := validateEnvKeys(values); err != nil {
		return fmt.Errorf("解析 .env 文件失败: %s: %w", path, err)
	}

	envMu.Lock()
	for k, v := range values {
		envData[k] = v
	}
	envMu.Unlock()

	return nil
}

// stripFirstLineBOM 剥离首行首个非空白位置的 UTF-8 BOM。
// Windows 记事本默认带 BOM 保存；BOM 前存在空白、BOM 后存在缩进的情况也一并兼容。
// 只处理首行（到第一个 CR/LF 之前），后续行内的 BOM 不做处理。
func stripFirstLineBOM(content string) string {
	end := strings.IndexAny(content, "\r\n")
	if end < 0 {
		end = len(content)
	}
	firstLine := content[:end]
	trimmed := strings.TrimLeftFunc(firstLine, unicode.IsSpace)
	if !strings.HasPrefix(trimmed, "\ufeff") {
		return content
	}
	idx := len(firstLine) - len(trimmed)
	return content[:idx] + content[idx+len("\ufeff"):]
}

var (
	escapeRegex        = regexp.MustCompile(`\\.`)
	expandVarRegex     = regexp.MustCompile(`(\\)?(\$)(\()?\{?([A-Z0-9_]+)?\}?`)
	unescapeCharsRegex = regexp.MustCompile(`\\([^$])`)
)

// parseEnv 解析 .env 内容并写入 out。
// 解析器在本包内自研；key 扫描与校验按 Unicode rune 进行，错误信息不含原始输入片段。
func parseEnv(content string, out map[string]string) error {
	src := strings.ReplaceAll(content, "\r\n", "\n")
	for {
		src = envStatementStart(src)
		if src == "" {
			return nil
		}

		key, left, err := envLocateKeyName(src)
		if err != nil {
			return err
		}

		value, left, err := envExtractVarValue(left, out)
		if err != nil {
			return err
		}

		out[key] = value
		src = left
	}
}

// envStatementStart 跳过空白与整行注释，返回下一条语句的起始位置；无剩余内容时返回空串。
func envStatementStart(src string) string {
	trimmed := strings.TrimLeftFunc(src, unicode.IsSpace)
	if trimmed == "" {
		return ""
	}
	if trimmed[0] != '#' {
		return trimmed
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return ""
	}
	return envStatementStart(trimmed[nl:])
}

// envIsSpace 是语句解析使用的空白定义：不包含换行符，避免跨行误判。
func envIsSpace(r rune) bool {
	switch r {
	case '\t', '\v', '\f', '\r', ' ', 0x85, 0xA0:
		return true
	}
	return false
}

// envLocateKeyName 解析 key 与分隔符（= 或 :），返回剩余的 value 起始内容。
func envLocateKeyName(src string) (key, cutset string, err error) {
	src = strings.TrimLeftFunc(src, envIsSpace)
	if strings.HasPrefix(src, "export") {
		trimmed := strings.TrimPrefix(src, "export")
		if trimmed != "" {
			if r, _ := utf8.DecodeRuneInString(trimmed); envIsSpace(r) {
				src = strings.TrimLeftFunc(trimmed, envIsSpace)
			}
		}
	}

	runes := []rune(src)
	if len(runes) == 0 {
		return "", "", errors.New("zero length string")
	}
	offset := 0
	for i, r := range runes {
		if envIsSpace(r) {
			continue
		}
		switch r {
		case '=', ':':
			key = string(runes[:i])
			offset = i + 1
		case '_':
		default:
			if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '.' {
				continue
			}
			return "", "", fmt.Errorf("unexpected character %q in variable name", string(r))
		}
		if offset != 0 {
			break
		}
	}

	key = strings.TrimRightFunc(key, unicode.IsSpace)
	cutset = strings.TrimLeftFunc(string(runes[offset:]), envIsSpace)
	return key, cutset, nil
}

// envExtractVarValue 解析 value：未加引号值读取到行尾并处理行尾注释与变量展开；
// 引号值支持跨行，双引号额外处理转义，单引号保持字面量。
func envExtractVarValue(src string, vars map[string]string) (value, rest string, err error) {
	if src == "" {
		return "", "", nil
	}

	quote := src[0]
	if quote != '"' && quote != '\'' {
		endOfLine := strings.IndexAny(src, "\n\r")
		if endOfLine < 0 {
			endOfLine = len(src)
		}
		line := []rune(src[:endOfLine])
		endOfVar := len(line)
		for i := endOfVar - 1; i > 0; i-- {
			if line[i] == '#' && envIsSpace(line[i-1]) {
				endOfVar = i
				break
			}
		}
		trimmed := strings.TrimFunc(string(line[:endOfVar]), envIsSpace)
		return expandEnvVariables(trimmed, vars), src[endOfLine:], nil
	}

	for i := 1; i < len(src); i++ {
		if src[i] != quote {
			continue
		}
		if src[i-1] == '\\' {
			continue
		}
		value = src[1:i]
		if quote == '"' {
			value = expandEnvVariables(expandEnvEscapes(value), vars)
		}
		return value, src[i+1:], nil
	}
	return "", "", errors.New("unterminated quoted value")
}

// expandEnvEscapes 处理双引号内的转义：\n、\r 转成对应控制字符，
// 其余 \x 去掉反斜杠（\$ 保留给变量展开阶段处理）。
func expandEnvEscapes(str string) string {
	out := escapeRegex.ReplaceAllStringFunc(str, func(match string) string {
		switch strings.TrimPrefix(match, `\`) {
		case "n":
			return "\n"
		case "r":
			return "\r"
		default:
			return match
		}
	})
	return unescapeCharsRegex.ReplaceAllString(out, "$1")
}

// expandEnvVariables 展开 $VAR / ${VAR}：只识别大写字母、数字与下划线；
// 转义 \$ 保留字面量美元符号；未定义的变量展开为空字符串。
func expandEnvVariables(v string, vars map[string]string) string {
	return expandVarRegex.ReplaceAllStringFunc(v, func(s string) string {
		submatch := expandVarRegex.FindStringSubmatch(s)
		if submatch[1] == "\\" {
			return submatch[0][1:]
		}
		if submatch[4] != "" {
			return vars[submatch[4]]
		}
		return s
	})
}

// validateEnvKeys 校验解析出的 key：
// 允许 Unicode 字母、数字、_ 与 .；空 key、含空白或其他字符的 key 一律报错。
// 按 key 排序后校验，保证多个非法 key 并存时错误信息稳定可复现。
func validateEnvKeys(values map[string]string) error {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == "" {
			return errors.New("key 不能为空")
		}
		for _, r := range k {
			if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '.' {
				continue
			}
			return fmt.Errorf("key %q 含非法字符 %q", k, r)
		}
	}
	return nil
}

// Env 从 env 存储中按 key 查找值，转换为 T 类型返回。
// 查找顺序：先查 LoadEnv 加载的数据，再回退到操作系统环境变量。
// 两条通道的存储值都是文本，因此同一 key、同一字面量在两条通道下的转换结果与失败边界完全一致。
//
// 行为约定：
//   - key 不存在（.env 与 OS 环境变量都没有该 key）时返回默认值 def；
//   - key 存在但文本无法转换为 T 时 panic(*TypeMismatchError)，消息携带 key、期望类型与实际类型（Actual 恒为 string）；
//   - 目标为 string / 具名 string 时恒成功，返回 .env 解析后的文本（如 "007"、"1e3"、"1.50"）。
func Env[T any](key string, def T) T {
	envMu.RLock()
	v, ok := envData[key]
	envMu.RUnlock()
	if ok {
		return castOrPanic(key, v, def)
	}

	// 回退到操作系统环境变量
	if s, ok := os.LookupEnv(key); ok {
		return castOrPanic(key, s, def)
	}

	return def
}

// EnvAll 返回内部 env 存储的直接引用（零拷贝，不做任何拷贝）。
// 存储值为 .env 解析后的文本（已去引号、处理转义、移除行尾注释并展开变量），
// 不含操作系统环境变量，也不含任何类型推断结果。
// 注意：返回值不是原始文件字节（解析会去除引号、行尾注释、处理转义并展开变量）。
//
// 警示：
//  1. 返回值与内部存储共享同一份数据，任何写操作都会污染全局配置；
//  2. 写操作与并发读取（Env/LoadEnv）会产生数据竞争，可能导致程序崩溃；
//  3. 仅限只读场景（调试输出、配置导出等）。
func EnvAll() map[string]string {
	envMu.RLock()
	defer envMu.RUnlock()
	return envData
}
