package integration

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buexplain/zckg/zctask"
	"github.com/redis/go-redis/v9"
)

// TestCrossProcessesShareQueue 用测试二进制自身启动两个独立消费者进程，验证跨进程取任务无丢失、无重复租约。
func TestCrossProcessesShareQueue(t *testing.T) {
	client := testRedis(t)
	prefix := uniquePrefix(t)
	t.Cleanup(func() {
		if err := client.Del(context.Background(), tqKeys(prefix)...).Err(); err != nil {
			t.Errorf("清理跨进程测试 key: %v", err)
		}
	})
	q, err := zctask.New(client, prefix)
	if err != nil {
		t.Fatal(err)
	}
	const total = 40
	for i := 0; i < total; i++ {
		if _, err := q.Enqueue(context.Background(), &integrationTask{pattern: "e2e:multiprocess", payload: fmt.Sprintf("payload-%d", i)}); err != nil {
			t.Fatal(err)
		}
	}

	resultDir := t.TempDir()
	commands := make([]*exec.Cmd, 2)
	outputs := make([]bytes.Buffer, 2)
	cancels := make([]context.CancelFunc, 2)
	for i := range commands {
		resultPath := resultPath(resultDir, i)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cancels[i] = cancel
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrossProcessConsumerHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"ZCTASK_TEST_REDIS_ADDR="+redisAddr(),
			"ZCTASK_CROSS_PROCESS_PREFIX="+prefix,
			"ZCTASK_CROSS_PROCESS_RESULT="+resultPath,
			"ZCTASK_CROSS_PROCESS_READY="+resultPath+".ready",
			"ZCTASK_CROSS_PROCESS_GATE="+resultDir+"/start",
		)
		cmd.Stdout = &outputs[i]
		cmd.Stderr = &outputs[i]
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatalf("启动消费者子进程 %d 失败: %v", i, err)
		}
		commands[i] = cmd
	}
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
	})
	for i := range commands {
		waitFor(t, 10*time.Second, func() bool {
			_, err := os.Stat(resultPath(resultDir, i) + ".ready")
			return err == nil
		})
	}
	if err := os.WriteFile(resultDir+"/start", []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			cancels[i]()
			t.Fatalf("消费者子进程 %d 失败: %v\n%s", i, err, outputs[i].String())
		}
		cancels[i]()
	}

	seen := make(map[string]int)
	for i := 0; i < 2; i++ {
		content, err := os.ReadFile(resultPath(resultDir, i))
		if err != nil {
			t.Fatalf("读取子进程 %d 结果: %v", i, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
			if line != "" {
				seen[line]++
			}
		}
	}
	if len(seen) != total {
		t.Fatalf("跨进程消费应覆盖 %d 个不同任务，实际 %d", total, len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("任务 %s 被重复消费 %d 次", id, n)
		}
	}
	if !queueEmpty(client, prefix) {
		t.Fatal("跨进程消费完成后队列应清空")
	}
}

func resultPath(dir string, index int) string {
	return dir + fmt.Sprintf("/consumer-%d.txt", index)
}

// TestCrossProcessConsumerHelper 仅由父测试通过环境变量启动；普通 go test 运行时直接返回。
func TestCrossProcessConsumerHelper(t *testing.T) {
	prefix := os.Getenv("ZCTASK_CROSS_PROCESS_PREFIX")
	resultPath := os.Getenv("ZCTASK_CROSS_PROCESS_RESULT")
	if prefix == "" || resultPath == "" {
		return
	}
	client := redis.NewClient(&redis.Options{Addr: redisAddr(), ContextTimeoutEnabled: true})
	defer func() { _ = client.Close() }()
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}
	q, err := zctask.New(client, prefix,
		zctask.WithConcurrency(4),
		zctask.WithPollInterval(10*time.Millisecond),
		zctask.WithLease(time.Second),
		zctask.WithShutdownTimeout(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	ids := make([]string, 0)
	if err := q.Handle(&integrationTask{pattern: "e2e:multiprocess", handle: func(_ context.Context, info zctask.TaskInfo) error {
		mu.Lock()
		ids = append(ids, string(info.ID))
		mu.Unlock()
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("ZCTASK_CROSS_PROCESS_READY"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	gateDeadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(os.Getenv("ZCTASK_CROSS_PROCESS_GATE")); err == nil {
			break
		}
		if time.Now().After(gateDeadline) {
			t.Fatal("等待父进程启动信号超时")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- q.Run(ctx) }()
	emptySince := time.Time{}
	for {
		if queueEmpty(client, prefix) {
			if emptySince.IsZero() {
				emptySince = time.Now()
			} else if time.Since(emptySince) >= 200*time.Millisecond {
				break
			}
		} else {
			emptySince = time.Time{}
		}
		select {
		case err := <-done:
			t.Fatalf("消费者在队列排空前退出: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("消费者未退出")
	}
	mu.Lock()
	content := strings.Join(ids, "\n")
	mu.Unlock()
	if err := os.WriteFile(resultPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
