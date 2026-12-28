package integration

// 本地 TCP 故障代理：按命令类型注入挂起/延迟，只对目标连接生效，
// 对齐 zccorn/integration 的 faultproxy 做法（9.1「故障注入隔离」）。
// 故障注入用例禁用 t.Parallel()、使用独立 keyPrefix，不对共用实例执行全局 CLIENT PAUSE。

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type faultProxy struct {
	ln       net.Listener
	target   string
	delayCmd string
	delay    time.Duration
}

func startFaultProxy(t *testing.T, target, delayCmd string, delay time.Duration) *faultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动故障代理: %v", err)
	}
	p := &faultProxy{ln: ln, target: target, delayCmd: strings.ToUpper(delayCmd), delay: delay}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

func (p *faultProxy) addr() string { return p.ln.Addr().String() }

func (p *faultProxy) handle(client net.Conn) {
	upstream, err := net.Dial("tcp", p.target)
	if err != nil {
		_ = client.Close()
		return
	}
	defer func() {
		_ = upstream.Close()
		_ = client.Close()
	}()
	go func() { _, _ = io.Copy(client, upstream) }()

	r := bufio.NewReader(client)
	for {
		raw, name, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if name == p.delayCmd {
			time.Sleep(p.delay)
		}
		if _, err := upstream.Write(raw); err != nil {
			return
		}
	}
}

// readRESPCommand 读出一个完整 RESP 请求并返回原始字节与命令名。
func readRESPCommand(r *bufio.Reader) ([]byte, string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, "", err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, "", io.ErrUnexpectedEOF
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 1 || n > 1024 {
		return nil, "", io.ErrUnexpectedEOF
	}
	raw := append([]byte(nil), line...)
	name := ""
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, "", err
		}
		raw = append(raw, hdr...)
		if !strings.HasPrefix(hdr, "$") {
			return nil, "", io.ErrUnexpectedEOF
		}
		size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if err != nil || size < 0 || size > 1<<24 {
			return nil, "", io.ErrUnexpectedEOF
		}
		arg := make([]byte, size+2)
		if _, err := io.ReadFull(r, arg); err != nil {
			return nil, "", err
		}
		raw = append(raw, arg...)
		if i == 0 {
			name = strings.ToUpper(string(arg[:size]))
		}
	}
	return raw, name, nil
}

// TestFaultProxyDelaysByCommand 验证设施本身：只有目标命令被延迟，其他命令不受影响。
func TestFaultProxyDelaysByCommand(t *testing.T) {
	testRedis(t) // 真 Redis 守卫
	p := startFaultProxy(t, redisAddr(), "SET", 250*time.Millisecond)
	client := redis.NewClient(&redis.Options{Addr: p.addr(), ContextTimeoutEnabled: true})
	defer func() { _ = client.Close() }()

	start := time.Now()
	if err := client.Set(context.Background(), "zctask:it:proxy", "v", 0).Err(); err != nil {
		t.Fatalf("经代理 SET 失败: %v", err)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("SET 应被延迟 >=250ms，实际 %v", d)
	}
	start = time.Now()
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("经代理 PING 失败: %v", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("非目标命令不应被延迟，实际 %v", d)
	}
}
