package zcconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeTestFile 将 content 写入临时目录下的 .env 文件并返回其路径。
func writeTestFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	return path
}

// resetForTest 前置清空 env 与业务配置存储，并注册 t.Cleanup 在测试结束后再次清空，
// 保证单个测试的注册数据不泄漏到包内后续测试。
func resetForTest(t *testing.T) {
	t.Helper()
	reset()
	t.Cleanup(reset)
}

// loadTestEnv 将 content 写入临时 .env 文件并加载，失败时 t.Fatalf 终止用例。
// 仅用于成功加载路径；需要断言 LoadEnv 错误的用例请直接使用 writeTestFile。
func loadTestEnv(t *testing.T, content string) string {
	t.Helper()
	path := writeTestFile(t, content)
	if err := LoadEnv(path); err != nil {
		t.Fatalf("LoadEnv 失败: %v", err)
	}
	return path
}

// assertEnvAll 断言 EnvAll 返回的完整键值集合与 want 完全一致（含空值 key）。
func assertEnvAll(t *testing.T, want map[string]string) {
	t.Helper()
	if got := EnvAll(); !reflect.DeepEqual(got, want) {
		t.Errorf("EnvAll 完整键值集合不一致：期望 %#v，实际 %#v", want, got)
	}
}

// assertTypeMismatchPanic 断言 fn panic 出 *TypeMismatchError，且 Key / Expected / Actual
// 与错误消息三要素（key、期望类型、实际类型）均符合预期。
func assertTypeMismatchPanic(t *testing.T, key string, expected, actual reflect.Type, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("期望 panic(*TypeMismatchError)，实际正常返回")
		}
		err, ok := r.(error)
		if !ok {
			t.Fatalf("panic 值期望实现 error，实际 %T(%v)", r, r)
		}
		var mismatch *TypeMismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("panic 值期望可 errors.As 为 *TypeMismatchError，实际 %T(%v)", err, err)
		}
		if mismatch.Key != key {
			t.Errorf("Key 期望 %q，实际 %q", key, mismatch.Key)
		}
		if mismatch.Expected != expected {
			t.Errorf("Expected 期望 %v，实际 %v", expected, mismatch.Expected)
		}
		if mismatch.Actual != actual {
			t.Errorf("Actual 期望 %v，实际 %v", actual, mismatch.Actual)
		}
		msg := mismatch.Error()
		actualName := "<nil>"
		if actual != nil {
			actualName = actual.String()
		}
		for _, want := range []string{"zcconfig: key", fmt.Sprintf("%q", key), expected.String(), actualName} {
			if !strings.Contains(msg, want) {
				t.Errorf("错误消息 %q 期望包含 %q", msg, want)
			}
		}
	}()
	fn()
}
