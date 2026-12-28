package zctask

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 文档-代码偏离审查（9.1 必落地）：
// ① AST 比对 docs/README.md 的 text 块签名与实现符号；
// ② 结构校验 6.2「ARGV 契约」表 ↔ scripts.go 的 embed 文件名与 wrapper 入参。
// 610 行设计稿里的 text 块全部是片段，骨架/实现改动后必须在此暴露漂移。

func readDesignDoc(t *testing.T) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("docs", "README.md"))
	if err != nil {
		t.Fatalf("读取设计稿: %v", err)
	}
	return strings.ReplaceAll(string(content), "\r\n", "\n")
}

func docTextBlocks(t *testing.T) []string {
	t.Helper()
	re := regexp.MustCompile("(?ms)^```text\n(.*?)^```[ \t]*$")
	matches := re.FindAllStringSubmatch(readDesignDoc(t), -1)
	blocks := make([]string, 0, len(matches))
	for _, m := range matches {
		blocks = append(blocks, m[1])
	}
	if len(blocks) < 5 {
		t.Fatalf("设计稿应至少含 5 个 text 片段块，实际 %d", len(blocks))
	}
	return blocks
}

// packageSymbolNames 用 AST 收集本包（非测试文件）的顶层符号与方法名。
func packageSymbolNames(t *testing.T) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("解析包源码: %v", err)
	}
	out := make(map[string]bool)
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					out[d.Name.Name] = true
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							out[s.Name.Name] = true
						case *ast.ValueSpec:
							for _, n := range s.Names {
								out[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
	return out
}

func TestDocReview_TextBlocksSignaturesExist(t *testing.T) {
	symbols := packageSymbolNames(t)
	declRe := regexp.MustCompile(`^(?:func (?:\([^)]*\) )?([A-Za-z_][A-Za-z0-9_]*)|type ([A-Za-z_][A-Za-z0-9_]*)|var ([A-Za-z_][A-Za-z0-9_]*))`)
	checked := 0
	for _, block := range docTextBlocks(t) {
		for _, line := range strings.Split(block, "\n") {
			m := declRe.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			name := m[1] + m[2] + m[3]
			if !symbols[name] {
				t.Fatalf("设计稿 text 块声明 %q 在实现中不存在（文档偏离）: %s", name, line)
			}
			checked++
		}
	}
	if checked < 15 {
		t.Fatalf("应至少校验 15 个文档声明，实际 %d", checked)
	}
}

func TestDocReview_EmbedFilesMatchContracts(t *testing.T) {
	body, err := os.ReadFile("scripts.go")
	if err != nil {
		t.Fatalf("读取 scripts.go: %v", err)
	}
	re := regexp.MustCompile(`//go:embed (\w+Script\.lua)`)
	matches := re.FindAllStringSubmatch(string(body), -1)
	got := make(map[string]bool)
	for _, m := range matches {
		got[m[1]] = true
	}
	if len(got) != len(scriptContracts) {
		t.Fatalf("embed 文件数应为 %d，实际 %d", len(scriptContracts), len(got))
	}
	for _, c := range scriptContracts {
		if !got[c.name+"Script.lua"] {
			t.Fatalf("缺少 %sScript.lua 的 go:embed 声明", c.name)
		}
	}
	if len(scriptSources()) != len(scriptContracts) {
		t.Fatal("scriptSources() 与契约表数量不一致")
	}
}

// TestDocReview_ARGVContractTable 把 6.2 的「ARGV 契约」表与契约副本、wrapper 入参三方对齐。
func TestDocReview_ARGVContractTable(t *testing.T) {
	doc := readDesignDoc(t)
	start := strings.Index(doc, "**ARGV 契约**")
	if start < 0 {
		t.Fatal("设计稿缺少 6.2「ARGV 契约」表")
	}
	section := doc[start:]
	end := strings.Index(section, "\nGo 侧 ARGV 名统一用")
	if end > 0 {
		section = section[:end]
	}
	rowRe := regexp.MustCompile("(?m)^\\| `([a-zA-Z]+)` \\| (.+) \\|$")
	tickRe := regexp.MustCompile("`([^`]+)`")
	parenRe := regexp.MustCompile("（[^）]*）")
	rows := make(map[string][]string)
	for _, m := range rowRe.FindAllStringSubmatch(section, -1) {
		args := make([]string, 0)
		tail := parenRe.ReplaceAllString(m[2], "") // 括号说明里的反引号不是 ARGV
		for _, a := range tickRe.FindAllStringSubmatch(tail, -1) {
			args = append(args, strings.SplitN(a[1], "（", 2)[0])
		}
		rows[m[1]] = args
	}
	if len(rows) != len(scriptContracts) {
		t.Fatalf("ARGV 契约表应有 %d 行，实际 %d", len(scriptContracts), len(rows))
	}
	wrappers := wrapperParamNames(t)
	for _, c := range scriptContracts {
		got, ok := rows[c.name]
		if !ok {
			t.Fatalf("ARGV 契约表缺少脚本 %s", c.name)
		}
		want := make([]string, len(c.argv))
		for i, a := range c.argv {
			want[i] = strings.SplitN(a, "（", 2)[0]
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			// 「无」行允许空切片
			if !(len(want) == 0 && (len(got) == 0 || got[0] == "无")) {
				t.Fatalf("%s 的 ARGV 契约表 %v 与脚本契约 %v 不一致", c.name, got, want)
			}
		}
		params, ok := wrappers[c.name]
		if !ok || len(params) != c.params {
			t.Fatalf("%s 的 wrapper 入参与契约表不一致: %v", c.name, params)
		}
		// wrapper 参数名应覆盖 ARGV 名（type 是 Go 关键字，实现用 pattern）。
		joined := strings.Join(params, ",")
		for _, arg := range want {
			name := arg
			if name == "type" {
				name = "pattern"
			}
			if name != "" && !strings.Contains(joined, name) {
				t.Fatalf("%s wrapper 入参 %v 未覆盖 ARGV %s", c.name, params, arg)
			}
		}
	}
}
