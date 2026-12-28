package zctask

import "unicode/utf8"

// 固定内部常量用包内 var（9.1「测试 seam 约定」）：对调用方不可通过 Option 调整，
// 对同包测试可替换，也支持 go test -overlay 注入单点变异。
var (
	maxLastErrorBytes = 1024
	maxPayloadBytes   = 1 << 20 // 1MB
)

// truncateLastError 按 UTF-8 rune 边界截断到不超过 maxLastErrorBytes 字节，
// 不切开多字节字符；非法字节序列被跳过，保证结果始终是合法 UTF-8。
// last_error 的所有来源（handler error / Permanent / Decode 失败 / 未注册 Pattern /
// reclaimReason）都经此函数在 Go 侧截断后作 ARGV 传入，Lua 只做 HSET。
func truncateLastError(s string) string {
	buf := make([]byte, 0, min(len(s), maxLastErrorBytes))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i += size // 跳过非法字节，保证输出合法 UTF-8
			continue
		}
		if len(buf)+size > maxLastErrorBytes {
			break
		}
		buf = append(buf, s[i:i+size]...)
		i += size
	}
	return string(buf)
}
