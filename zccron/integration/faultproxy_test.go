package integration

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 本文件是"某一步 Redis 调用卡住"的现场制造器：经本地 TCP 代理连真 Redis，
// 按命令类型决定是否转发。被卡住的命令既不转发也不回包——调用方看到的就是
// "这条命令发出去之后 Redis 再也不吭声"，而真 Redis 上没有任何副作用，
// 断言因此可复现（停掉真 Redis、或转发后再丢回包，都做不到这么干净）。
//
// 为什么必须按命令类型卡：zccron 一次触发的闸门有三步——取锁（zclock 的 EVAL 脚本）、
// 写周期标记（go-redis 的 SET ... nx）、采样 PTTL（PTTL），三步对 ctx 的服从程度不同，
// 只有分开卡才能分别证明各自的边界。

// 代理观察到的命令类型
const (
	kindLock      = "lock"      // zclock 取锁脚本（EVAL）
	kindRenew     = "renew"     // zclock 续期脚本（EVAL）
	kindDelete    = "delete"    // zclock 释放 / 清理脚本（EVAL）
	kindMarker    = "marker"    // zccron 写周期幂等标记（SET ... nx）
	kindPTTL      = "pttl"      // 采样任务锁剩余 TTL
	kindHandshake = "handshake" // 连接初始化（HELLO / CLIENT / AUTH ...）
	kindOther     = "other"

	// 代理自身的异常：出现即说明脚手架没做到"该卡住的卡住、该转发的转发"
	kindDialFailed  = "dial-failed"
	kindWriteFailed = "write-failed"
	kindParseError  = "parse-error"
)

// proxyEvent 代理观察到的一条命令
type proxyEvent struct {
	kind string
	at   time.Time
}

// faultProxy 按命令类型制造"卡住"的 TCP 代理
type faultProxy struct {
	target string
	ln     net.Listener
	hang   func(kind string) bool

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	events []proxyEvent
}

// newFaultProxy 起一个连 target 的代理；hang 返回 true 的命令既不转发也不回包
func newFaultProxy(t *testing.T, target string, hang func(kind string) bool) *faultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起故障代理监听失败: %v", err)
	}
	p := &faultProxy{target: target, ln: ln, hang: hang, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(p.close)
	return p
}

func (p *faultProxy) addr() string { return p.ln.Addr().String() }

func (p *faultProxy) serve() {
	for {
		down, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.track(down)
		go p.handle(down)
	}
}

func (p *faultProxy) handle(down net.Conn) {
	defer p.drop(down)

	// 上游按需拨号：被卡住的命令根本不需要上游；上游连不上或写失败时**不关下游**，
	// 否则客户端那条命令会变成"连接被关"的错误而不是"Redis 不吭声"，
	// 现场就失真了（表现为告警早于任何被记录的命令）
	var up net.Conn
	upBroken := false
	dialUp := func() net.Conn {
		if up != nil || upBroken {
			return up
		}
		c, err := net.DialTimeout("tcp", p.target, 5*time.Second)
		if err != nil {
			upBroken = true
			p.record(kindDialFailed)
			return nil
		}
		up = c
		p.track(up)
		go func() {
			_, _ = io.Copy(down, up)
			p.drop(up)
			_ = down.Close()
		}()
		return up
	}

	var buf []byte
	chunk := make([]byte, 4096)
	for {
		n, readErr := down.Read(chunk)
		if n > 0 {
			buf = append(buf, chunk[:n]...)
			cmds, rest, parseErr := parseRESPCommands(buf)
			if parseErr != nil {
				// 协议帧对不上：不能丢缓冲（里面可能有一条完整命令），
				// 原样转发给真 Redis 让它自己回错误，连接协议保持同步
				p.record(kindParseError)
				if conn := dialUp(); conn != nil {
					_, _ = conn.Write(buf)
				}
				buf = nil
			} else {
				buf = rest
				for _, cmd := range cmds {
					kind := classifyCommand(cmd.args)
					p.record(kind)
					if p.hang != nil && p.hang(kind) {
						continue
					}
					conn := dialUp()
					if conn == nil {
						continue
					}
					if _, err := conn.Write(cmd.raw); err != nil {
						upBroken = true
						p.record(kindWriteFailed)
						p.drop(up)
						up = nil
					}
				}
			}
		}
		if readErr != nil {
			p.drop(up)
			return
		}
	}
}

func (p *faultProxy) track(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conns[c] = struct{}{}
}

func (p *faultProxy) drop(c net.Conn) {
	p.mu.Lock()
	_, tracked := p.conns[c]
	delete(p.conns, c)
	p.mu.Unlock()
	if tracked {
		_ = c.Close()
	}
}

func (p *faultProxy) close() {
	_ = p.ln.Close()
	p.mu.Lock()
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (p *faultProxy) record(kind string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, proxyEvent{kind: kind, at: time.Now()})
}

func (p *faultProxy) snapshot() []proxyEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]proxyEvent(nil), p.events...)
}

// waitKind 等到某类命令第一次出现，返回它的时刻
func (p *faultProxy) waitKind(t *testing.T, kind string, d time.Duration) time.Time {
	t.Helper()
	var at time.Time
	waitFor(t, d, "代理观察到 "+kind+" 命令", func() bool {
		for _, e := range p.snapshot() {
			if e.kind == kind {
				at = e.at
				return true
			}
		}
		return false
	})
	return at
}

func (p *faultProxy) countKind(kind string) int {
	n := 0
	for _, e := range p.snapshot() {
		if e.kind == kind {
			n++
		}
	}
	return n
}

// respCommand 一条完整的 RESP 命令：参数与原始字节（转发要按原始字节发）
type respCommand struct {
	args [][]byte
	raw  []byte
}

// parseRESPCommands 从 buf 里解析出所有完整命令，返回剩余未解析的字节。
// 不完整就原样留着等下一次读，解析失败返回 error 让调用方丢弃缓冲
func parseRESPCommands(buf []byte) ([]respCommand, []byte, error) {
	var cmds []respCommand
	i := 0
	for i < len(buf) {
		if buf[i] != '*' {
			// 行内命令：go-redis 不发，兜底按行吞掉，免得解析器卡死
			idx := bytes.IndexByte(buf[i:], '\n')
			if idx < 0 {
				return cmds, buf[i:], nil
			}
			i += idx + 1
			continue
		}
		head, next, ok := respLine(buf, i)
		if !ok {
			return cmds, buf[i:], nil
		}
		n, err := strconv.Atoi(string(bytes.TrimSpace(head[1:])))
		if err != nil || n < 0 {
			return cmds, nil, fmt.Errorf("RESP 数组长度非法: %q", head)
		}
		start := i
		j := next
		var args [][]byte
		complete := true
		for range n {
			if j >= len(buf) || buf[j] != '$' {
				complete = false
				break
			}
			bulkHead, afterHead, ok := respLine(buf, j)
			if !ok {
				complete = false
				break
			}
			size, err := strconv.Atoi(string(bytes.TrimSpace(bulkHead[1:])))
			if err != nil || size < 0 {
				return cmds, nil, fmt.Errorf("RESP 批量长度非法: %q", bulkHead)
			}
			end := afterHead + size
			if end+2 > len(buf) {
				complete = false
				break
			}
			args = append(args, buf[afterHead:end])
			j = end + 2
		}
		if !complete {
			return cmds, buf[start:], nil
		}
		cmds = append(cmds, respCommand{args: args, raw: buf[start:j]})
		i = j
	}
	return cmds, buf[i:], nil
}

// respLine 读一行以 CRLF 结尾的协议头，返回不含 CRLF 的内容与下一处下标
func respLine(buf []byte, from int) (line []byte, next int, ok bool) {
	idx := bytes.Index(buf[from:], []byte("\r\n"))
	if idx < 0 {
		return nil, 0, false
	}
	return buf[from : from+idx], from + idx + 2, true
}

// classifyCommand 按命令与脚本内容判定它属于闸门的哪一步。
// 三个脚本靠内容区分：取锁脚本带 "NX"，释放脚本带 "DEL"，续期脚本两者都没有
func classifyCommand(args [][]byte) string {
	if len(args) == 0 {
		return kindOther
	}
	switch strings.ToUpper(string(args[0])) {
	case "EVAL", "EVALSHA":
		if len(args) < 2 {
			return kindOther
		}
		script := string(args[1])
		switch {
		case strings.Contains(script, `"DEL"`):
			return kindDelete
		case strings.Contains(script, `"NX"`):
			return kindLock
		default:
			return kindRenew
		}
	case "SET":
		for _, a := range args[1:] {
			if strings.EqualFold(string(a), "nx") {
				return kindMarker
			}
		}
		return kindOther
	case "PTTL":
		return kindPTTL
	case "HELLO", "AUTH", "CLIENT", "SELECT", "PING", "COMMAND", "INFO":
		return kindHandshake
	default:
		return kindOther
	}
}
