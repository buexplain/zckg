package integration

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// faultProxy 按命令名或请求内容定向注入延迟/挂起，只对目标连接生效。
// gate 非 nil 时，命中请求先等待 gate 关闭；用于验证 C 窗口取消后确认 goroutine 能退出。
type faultProxy struct {
	ln     net.Listener
	target string
	match  func(name string, raw []byte) bool
	delay  time.Duration
	gate   <-chan struct{}
	wg     sync.WaitGroup
}

func startFaultProxy(t *testing.T, target, delayCmd string, delay time.Duration) *faultProxy {
	t.Helper()
	name := strings.ToUpper(delayCmd)
	return startFaultProxyMatch(t, target, func(cmd string, _ []byte) bool { return cmd == name }, delay, nil)
}

func startFaultProxyMatch(t *testing.T, target string, match func(name string, raw []byte) bool, delay time.Duration, gate <-chan struct{}) *faultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动故障代理: %v", err)
	}
	p := &faultProxy{ln: ln, target: target, match: match, delay: delay, gate: gate}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go p.handle(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		p.wg.Wait()
	})
	return p
}

func (p *faultProxy) addr() string { return p.ln.Addr().String() }

func (p *faultProxy) handle(client net.Conn) {
	defer p.wg.Done()
	upstream, err := net.Dial("tcp", p.target)
	if err != nil {
		_ = client.Close()
		return
	}
	copyDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(client, upstream)
		close(copyDone)
	}()
	defer func() {
		_ = client.Close()
		_ = upstream.Close()
		<-copyDone
	}()

	r := bufio.NewReader(client)
	for {
		raw, name, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if p.match != nil && p.match(name, raw) {
			if p.gate != nil {
				<-p.gate
			}
			if p.delay > 0 {
				time.Sleep(p.delay)
			}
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

// TestFaultProxyMatchesLuaScript 验证可按 EVAL 请求体中的脚本注释定向挂起，
// 避免把 reserve/renew 等无关命令一起延迟。
func TestFaultProxyMatchesLuaScript(t *testing.T) {
	testRedis(t)
	gate := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate) }) }
	defer release()
	p := startFaultProxyMatch(t, redisAddr(), func(name string, raw []byte) bool {
		return name == "EVAL" && strings.Contains(string(raw), "-- ack：")
	}, 0, gate)
	client := redis.NewClient(&redis.Options{Addr: p.addr(), ContextTimeoutEnabled: true})
	defer func() { _ = client.Close() }()

	pingDone := make(chan error, 1)
	go func() { pingDone <- client.Ping(context.Background()).Err() }()
	select {
	case err := <-pingDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("未命中的 Ping 不应被脚本 gate 阻塞")
	}

	ackDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ackDone <- client.Eval(ctx, ackScriptSourceForProxy,
			[]string{"{zctask:proxy}:ready", "{zctask:proxy}:delayed", "{zctask:proxy}:processing", "{zctask:proxy}:dead", "{zctask:proxy}:tasks"},
			"missing", "token").Err()
	}()
	select {
	case err := <-ackDone:
		t.Fatalf("命中的 ack 在 gate 关闭前不应返回: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-ackDone:
		if err != nil {
			t.Fatalf("gate 关闭后 ack 应正常执行: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gate 关闭后 ack 未返回")
	}
}

// 含脚本首行注释即可触发代理匹配；执行时因 token 不匹配返回 false，不依赖真实队列状态。
const ackScriptSourceForProxy = `-- ack：成功确认
if redis.call("HGET", KEYS[5], ARGV[1] .. ":token") == ARGV[2] and redis.call("ZSCORE", KEYS[3], ARGV[1]) then
    redis.call("ZREM", KEYS[3], ARGV[1])
    redis.call("HDEL", KEYS[5], ARGV[1] .. ":type", ARGV[1] .. ":payload", ARGV[1] .. ":attempts", ARGV[1] .. ":max_attempts", ARGV[1] .. ":created_at", ARGV[1] .. ":run_at", ARGV[1] .. ":token", ARGV[1] .. ":last_error", ARGV[1] .. ":failed_at")
    return 1
end
return 0`
