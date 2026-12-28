package zctask_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// docExample 表示文档中的一个完整 Go 示例程序。
// 文档约定：usage.md 的 go 块必须是自带 package/import/func main 的完整程序；
// 索引与维护者文档里的代码片段使用 text 块，避免被误当成可编译示例。
type docExample struct {
	name   string // 「文档名 第 N 段」，供失败信息定位
	source string
}

var docGoBlock = regexp.MustCompile("(?ms)^```go\n(.*?)^```[ \t]*$")

// zctaskDocExamples 直接读取正式文档并按出现顺序返回全部 go 代码块，
// 避免把示例复制进测试后与 Markdown 失去同步。
func zctaskDocExamples(t *testing.T, doc string) []docExample {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("docs", doc))
	if err != nil {
		t.Fatalf("读取 docs/%s: %v", doc, err)
	}
	matches := docGoBlock.FindAllStringSubmatch(strings.ReplaceAll(string(content), "\r\n", "\n"), -1)
	examples := make([]docExample, 0, len(matches))
	for i, match := range matches {
		examples = append(examples, docExample{name: fmt.Sprintf("%s 第 %d 段", doc, i+1), source: match[1]})
	}
	return examples
}

// TestDocExamples_CompletePrograms 锁死文档约定：usage.md 的每个 go 块都是完整程序，
// 必须自带 package main、import 声明与 func main。用 AST 判定，不绑定具体排版。
func TestDocExamples_CompletePrograms(t *testing.T) {
	examples := zctaskDocExamples(t, "usage.md")
	if len(examples) == 0 {
		t.Fatal("usage.md 应至少包含 1 段完整 Go 示例")
	}
	for _, example := range examples {
		t.Run(example.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), example.name+".go", example.source, 0)
			if err != nil {
				t.Fatalf("示例应为可解析的 Go 程序: %v\n%.4096s", err, example.source)
			}
			if file.Name.Name != "main" {
				t.Fatalf("示例包名应为 main，实际 %q", file.Name.Name)
			}
			if len(file.Imports) == 0 {
				t.Fatal("示例必须包含 import 声明")
			}
			hasMain := false
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if ok && fn.Recv == nil && fn.Name.Name == "main" {
					hasMain = true
					break
				}
			}
			if !hasMain {
				t.Fatal("示例必须包含 func main()")
			}
		})
	}
}

// TestDocExamples_Compile 在仓库模块内用 overlay 编译文档示例：
// 示例源码与 overlay 描述都写在 t.TempDir()，产物也写到临时目录，不落盘仓库。
func TestDocExamples_Compile(t *testing.T) {
	examples := zctaskDocExamples(t, "usage.md")
	if len(examples) == 0 {
		t.Fatal("usage.md 应至少包含 1 段完整 Go 示例")
	}
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("解析仓库路径: %v", err)
	}
	dir := t.TempDir()
	for i, example := range examples {
		t.Run(example.name, func(t *testing.T) {
			source := filepath.Join(dir, fmt.Sprintf("main%d.go", i))
			if err := os.WriteFile(source, []byte(example.source), 0o600); err != nil {
				t.Fatalf("写入示例源码: %v", err)
			}
			pkg := fmt.Sprintf("docexample%d", i)
			target := filepath.ToSlash(filepath.Join(root, "zctask", pkg, "main.go"))
			body, err := json.Marshal(map[string]map[string]string{
				"Replace": {target: filepath.ToSlash(source)},
			})
			if err != nil {
				t.Fatalf("生成 overlay 描述: %v", err)
			}
			overlay := filepath.Join(dir, fmt.Sprintf("overlay%d.json", i))
			if err := os.WriteFile(overlay, body, 0o600); err != nil {
				t.Fatalf("写入 overlay 描述: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			binary := filepath.Join(dir, fmt.Sprintf("example%d.exe", i))
			cmd := exec.CommandContext(ctx, "go", "build", "-overlay", overlay, "-o", binary, "./zctask/"+pkg)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "GOWORK=off")
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("文档示例编译失败: %v (context=%v)\n%.4096s", err, ctx.Err(), output)
			}
		})
	}
}

// TestDocExamples_FragmentsUseTextFence 锁死片段约定：索引与维护者文档不得出现 go 块，
// 否则会被误当成可编译的完整程序。maintainers.md 尚未落地时跳过。
func TestDocExamples_FragmentsUseTextFence(t *testing.T) {
	for _, doc := range []string{"README.md", "maintainers.md"} {
		if _, err := os.Stat(filepath.Join("docs", doc)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if examples := zctaskDocExamples(t, doc); len(examples) != 0 {
			t.Fatalf("%s 不应包含 go 代码块（片段请用 text 块），实际 %d 段", doc, len(examples))
		}
	}
}
