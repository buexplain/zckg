package zcmodel

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestImportLocalName 验证 import spec 绑定包名的判定：具名别名取别名、无别名取路径末段；
// 版本化路径按去掉版本段推导（/v2 取前一段，yaml.v3 去 .v3）；_ 与 . 导入、"C" 返回空串。
// 空串意味着包名不可知，再生成时这些 import 不会被当作未引用而移除。
func TestImportLocalName(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"无别名取末段", `"net/http"`, "http"},
		{"具名别名", `t "time"`, "t"},
		{"空白导入", `_ "time"`, ""},
		{"点导入", `. "time"`, ""},
		{"cgo", `"C"`, ""},
		{"点版本后缀", `"gopkg.in/yaml.v3"`, "yaml"},
		{"主版本后缀", `"github.com/a/b/v2"`, "b"},
		{"以 v 开头的普通包名", `"example.com/vendorx"`, "vendorx"},
		{"单字母 v", `"example.com/v"`, "v"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "", "package p\n\nimport "+tt.src+"\n", parser.ImportsOnly)
			if err != nil {
				t.Fatalf("解析 import 失败: %v", err)
			}
			if got := importLocalName(f.Imports[0]); got != tt.want {
				t.Errorf("importLocalName(%s) = %q, want %q", tt.src, got, tt.want)
			}
		})
	}

	t.Run("路径字面量无法反引号化时返回空串", func(t *testing.T) {
		// parser 产出的路径字面量必然带引号；此分支只为手写 AST 的非法字面量兜底，
		// 用合成 spec 直接触发，确认返回空串而不是 panic。
		spec := &ast.ImportSpec{Path: &ast.BasicLit{Value: "time"}}
		if got := importLocalName(spec); got != "" {
			t.Errorf("importLocalName(非法字面量) = %q, want 空串", got)
		}
	})
}

// sameStrings 比较两个已排序的字符串切片，nil 与空切片视为相同。
func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// removedImportPaths 返回被标记移除的 import spec 的路径（升序）。
func removedImportPaths(removed map[ast.Spec]bool) []string {
	paths := make([]string, 0, len(removed))
	for spec := range removed {
		imp, ok := spec.(*ast.ImportSpec)
		if !ok {
			continue
		}
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// droppedImportPaths 返回被整体丢弃的 import 声明中包含的路径（升序）。
func droppedImportPaths(dropped map[*ast.GenDecl]bool) []string {
	var paths []string
	for decl := range dropped {
		for _, spec := range decl.Specs {
			imp, ok := spec.(*ast.ImportSpec)
			if !ok {
				continue
			}
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths
}

// TestImportPathLocalName 验证路径默认包名推导：普通路径取末段；主版本后缀（vN）取前一段；
// 点版本后缀（.vN）去掉后缀；以 v 开头但非版本段的末段按普通包名处理；
// 单段版本后缀、末段非合法标识符与 cgo 的 "C" 返回空串。
func TestImportPathLocalName(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{"普通路径", "net/http", "http"},
		{"单段路径", "time", "time"},
		{"主版本后缀", "github.com/a/b/v2", "b"},
		{"点版本后缀", "gopkg.in/yaml.v3", "yaml"},
		{"单段主版本后缀", "v2", ""},
		{"版本段前一段非标识符", "example.com/v2", ""},
		{"cgo", "C", ""},
		{"以 v 开头的普通包名", "example.com/vendorx", "vendorx"},
		{"单字母 v", "example.com/v", "v"},
		{"版本后缀后含非数字", "example.com/v2x", "v2x"},
		{"空点版本后缀", "example.com/x.v", ""},
		{"末段含连字符", "example.com/foo-bar", ""},
		{"末段以数字开头", "example.com/123", ""},
		{"末段为 Unicode 标识符", "example.com/订单", "订单"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := importPathLocalName(tt.path); got != tt.want {
				t.Errorf("importPathLocalName(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// TestImportPathNeedsExplicitAlias 验证版本化路径必须显式写别名：主版本后缀（含单段）与点版本后缀为 true；
// 普通路径、单字母 v、版本后缀为空或含非数字的路径为 false。
func TestImportPathNeedsExplicitAlias(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"主版本后缀", "github.com/a/b/v2", true},
		{"单段主版本后缀", "v2", true},
		{"点版本后缀", "gopkg.in/yaml.v3", true},
		{"普通路径", "net/http", false},
		{"单段普通路径", "time", false},
		{"单字母 v", "example.com/v", false},
		{"以 v 开头的普通包名", "example.com/vendorx", false},
		{"版本后缀后含非数字", "example.com/v2x", false},
		{"点版本后缀后含非数字", "gopkg.in/yaml.v3x", false},
		{"空点版本后缀", "example.com/x.v", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := importPathNeedsExplicitAlias(tt.path); got != tt.want {
				t.Errorf("importPathNeedsExplicitAlias(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

// TestFormatNeededImport 验证单条 import spec 输出：本地名为空、或本地名等于默认包名且路径非版本化时省略别名；
// 本地名与默认包名不同、路径为版本化路径、末段无法推导包名时显式写出别名。
func TestFormatNeededImport(t *testing.T) {
	tests := []struct {
		name string
		req  neededImport
		want string
	}{
		{"本地名等于默认包名", neededImport{path: "time", local: "time"}, `"time"`},
		{"本地名为空", neededImport{path: "time", local: ""}, `"time"`},
		{"本地名与默认包名不同", neededImport{path: "time", local: "t"}, `t "time"`},
		{"主版本路径显式别名", neededImport{path: "math/rand/v2", local: "rand"}, `rand "math/rand/v2"`},
		{"主版本路径自定义别名", neededImport{path: "math/rand/v2", local: "r"}, `r "math/rand/v2"`},
		{"点版本路径显式别名", neededImport{path: "gopkg.in/yaml.v3", local: "yaml"}, `yaml "gopkg.in/yaml.v3"`},
		{"末段无法推导包名", neededImport{path: "example.com/foo-bar", local: "foobar"}, `foobar "example.com/foo-bar"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatNeededImport(tt.req); got != tt.want {
				t.Errorf("formatNeededImport(%+v) = %s, want %s", tt.req, got, tt.want)
			}
		})
	}
}

// TestBuildImportDecl 验证 import 声明组装：空列表返回空串；单条输出单行 import；
// 多条输出括号块并按「路径 + 本地名」升序；排序在副本上进行，不修改调用方切片。
func TestBuildImportDecl(t *testing.T) {
	t.Run("空列表返回空串", func(t *testing.T) {
		if got := buildImportDecl(nil); got != "" {
			t.Errorf("buildImportDecl(nil) = %q, want 空串", got)
		}
		if got := buildImportDecl([]neededImport{}); got != "" {
			t.Errorf("buildImportDecl(空切片) = %q, want 空串", got)
		}
	})

	t.Run("单条输出单行", func(t *testing.T) {
		if got := buildImportDecl([]neededImport{{path: "time", local: "time"}}); got != `import "time"` {
			t.Errorf("buildImportDecl() = %q, want %q", got, `import "time"`)
		}
	})

	t.Run("多条按路径排序", func(t *testing.T) {
		needed := []neededImport{{path: "time", local: "time"}, {path: "net/http", local: "http"}}
		want := "import (\n\t\"net/http\"\n\t\"time\"\n)"
		if got := buildImportDecl(needed); got != want {
			t.Errorf("buildImportDecl() = %q, want %q", got, want)
		}
	})

	t.Run("同路径按本地名排序", func(t *testing.T) {
		needed := []neededImport{{path: "time", local: "time"}, {path: "time", local: "t"}}
		want := "import (\n\tt \"time\"\n\t\"time\"\n)"
		if got := buildImportDecl(needed); got != want {
			t.Errorf("buildImportDecl() = %q, want %q", got, want)
		}
	})

	t.Run("不修改调用方切片", func(t *testing.T) {
		needed := []neededImport{{path: "time", local: "time"}, {path: "net/http", local: "http"}}
		_ = buildImportDecl(needed)
		if needed[0].path != "time" || needed[1].path != "net/http" {
			t.Errorf("调用方切片被修改: %+v", needed)
		}
	})
}

// TestCollectSelectorRefs 验证包引用收集：仅收集 X 为「未绑定到文件内声明的标识符」的选择器；
// 被局部变量遮蔽的同名标识符不算包引用；嵌套选择器只收集内层（外层 X 是选择器而非标识符）；
// 结果并入调用方传入的 map，不覆盖既有键。
func TestCollectSelectorRefs(t *testing.T) {
	src := "package p\n\nfunc f() {\n\ttime.Now()\n\tos.Exit(1)\n\tlocal := struct{ M func() }{}\n\tlocal.M()\n\ta.b.C()\n}\n"
	into := map[string]bool{"preset": true}
	collectSelectorRefs(parseTestFile(t, src), into)
	if got := sortedBoolKeys(into); !reflect.DeepEqual(got, []string{"a", "os", "preset", "time"}) {
		t.Errorf("collectSelectorRefs() = %v, want [a os preset time]", got)
	}
}

// TestFindUnusedGeneratedImports 验证旧生成代码遗留 import 的移除判定：
// 仅移除「旧生成代码引用过、新生成与用户代码都不再引用、且生成需求未保留该绑定」的 spec；
// 块内 spec 全部被移除时整个 import 声明一并标记丢弃，部分移除时不丢弃；
// 空白导入、点导入与 "C" 不绑定包名，永不移除；用户 import 不属于旧生成引用，也不移除。
func TestFindUnusedGeneratedImports(t *testing.T) {
	tests := []struct {
		name        string
		src         string
		needed      []neededImport
		oldGenRefs  map[string]bool
		usedRefs    map[string]bool
		wantRemoved []string
		wantDropped []string
	}{
		{
			name:        "仅移除不再引用的旧生成绑定",
			src:         "package p\n\nimport (\n\t\"os\"\n\t\"time\"\n)\n",
			oldGenRefs:  map[string]bool{"time": true},
			usedRefs:    map[string]bool{"os": true},
			wantRemoved: []string{"time"},
			wantDropped: nil,
		},
		{
			name:        "块内 spec 全部移除时丢弃整个声明",
			src:         "package p\n\nimport (\n\t\"time\"\n)\n",
			oldGenRefs:  map[string]bool{"time": true},
			wantRemoved: []string{"time"},
			wantDropped: []string{"time"},
		},
		{
			name:        "单行 import 声明整体丢弃",
			src:         "package p\n\nimport \"time\"\n",
			oldGenRefs:  map[string]bool{"time": true},
			wantRemoved: []string{"time"},
			wantDropped: []string{"time"},
		},
		{
			name:        "生成需求保留该绑定",
			src:         "package p\n\nimport \"time\"\n",
			needed:      []neededImport{{path: "time", local: "time"}},
			oldGenRefs:  map[string]bool{"time": true},
			wantRemoved: nil,
			wantDropped: nil,
		},
		{
			name:        "同路径改用其他别名时移除旧别名绑定",
			src:         "package p\n\nimport t \"time\"\n",
			needed:      []neededImport{{path: "time", local: "time"}},
			oldGenRefs:  map[string]bool{"t": true},
			wantRemoved: []string{"time"},
			wantDropped: []string{"time"},
		},
		{
			name:        "用户代码仍引用时保留",
			src:         "package p\n\nimport \"time\"\n",
			oldGenRefs:  map[string]bool{"time": true},
			usedRefs:    map[string]bool{"time": true},
			wantRemoved: nil,
			wantDropped: nil,
		},
		{
			name:        "用户 import 不移除",
			src:         "package p\n\nimport (\n\t\"os\"\n\t\"time\"\n)\n",
			oldGenRefs:  map[string]bool{"time": true},
			usedRefs:    map[string]bool{},
			wantRemoved: []string{"time"},
			wantDropped: nil,
		},
		{
			name:        "空白导入点导入与 cgo 不移除",
			src:         "package p\n\nimport (\n\t_ \"time\"\n\t. \"os\"\n\t\"C\"\n)\n",
			oldGenRefs:  map[string]bool{"time": true, "os": true, "C": true},
			wantRemoved: nil,
			wantDropped: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			removed, dropped := findUnusedGeneratedImports(parseTestFile(t, tt.src), tt.needed, tt.oldGenRefs, tt.usedRefs)
			if got := removedImportPaths(removed); !sameStrings(got, tt.wantRemoved) {
				t.Errorf("移除的 import 路径 = %v, want %v", got, tt.wantRemoved)
			}
			if got := droppedImportPaths(dropped); !sameStrings(got, tt.wantDropped) {
				t.Errorf("整体丢弃的 import 声明路径 = %v, want %v", got, tt.wantDropped)
			}
		})
	}

	t.Run("import 声明内的非 ImportSpec 被跳过", func(t *testing.T) {
		// parser 产出的 import 声明 spec 必然是 *ast.ImportSpec；此分支只为手写 AST 兜底，
		// 用合成声明直接触发，确认既不 panic 也不误标移除/丢弃。
		decl := &ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{&ast.ValueSpec{Names: []*ast.Ident{{Name: "time"}}}}}
		f := &ast.File{Decls: []ast.Decl{decl}}
		removed, dropped := findUnusedGeneratedImports(f, nil, map[string]bool{"time": true}, nil)
		if len(removed) != 0 {
			t.Errorf("非 ImportSpec 不应被标记移除，实际 %d 个", len(removed))
		}
		if len(dropped) != 0 {
			t.Errorf("非 ImportSpec 不应使声明被整体丢弃，实际 %d 个", len(dropped))
		}
	})
}

// TestFindMissingImports 验证缺失 import 判定：本地名为空时只按路径是否已存在决定；
// 本地名已绑定同路径、或路径已存在且本地名等于默认包名时视为已满足；
// 同一待补需求重复出现只补一次；本地名已绑定其他路径、或两个待补需求占用同一本地名时返回别名冲突错误。
func TestFindMissingImports(t *testing.T) {
	tests := []struct {
		name            string
		needed          []neededImport
		existingImports map[string]bool
		existingNames   map[string]string
		want            []neededImport
		wantErr         string
	}{
		{
			name: "空需求",
		},
		{
			name:            "本地名为空且路径已存在",
			needed:          []neededImport{{path: "time"}},
			existingImports: map[string]bool{"time": true},
		},
		{
			name:   "本地名为空且路径不存在",
			needed: []neededImport{{path: "time"}},
			want:   []neededImport{{path: "time"}},
		},
		{
			name:          "本地名已绑定同路径",
			needed:        []neededImport{{path: "time", local: "time"}},
			existingNames: map[string]string{"time": "time"},
		},
		{
			name:            "路径已存在且本地名等于默认包名",
			needed:          []neededImport{{path: "time", local: "time"}},
			existingImports: map[string]bool{"time": true},
			existingNames:   map[string]string{"t": "time"},
		},
		{
			name:            "路径已存在但本地名不同需补显式别名",
			needed:          []neededImport{{path: "time", local: "t"}},
			existingImports: map[string]bool{"time": true},
			want:            []neededImport{{path: "time", local: "t"}},
		},
		{
			name:          "本地名已绑定其他路径",
			needed:        []neededImport{{path: "time", local: "t"}},
			existingNames: map[string]string{"t": "os"},
			wantErr:       `import 别名冲突: 本地名 "t" 已绑定到 "os"，生成代码需要 "time"`,
		},
		{
			name:    "待补需求本地名冲突",
			needed:  []neededImport{{path: "time", local: "x"}, {path: "os", local: "x"}},
			wantErr: `import 别名冲突: 待补本地名 "x" 同时需要 "time" 与 "os"`,
		},
		{
			name:   "待补需求同本地名同路径去重",
			needed: []neededImport{{path: "time", local: "x"}, {path: "time", local: "x"}},
			want:   []neededImport{{path: "time", local: "x"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := findMissingImports(tt.needed, tt.existingImports, tt.existingNames)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("应返回别名冲突错误，实际 got=%+v", got)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("错误应包含 %q，实际 %v", tt.wantErr, err)
				}
				if got != nil {
					t.Errorf("出错时不应返回缺失列表，实际 %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("findMissingImports() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("findMissingImports() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestValidateNeededImportLocals 验证新建文件前的本地名预检：不同路径不得占用同一本地名；
// 同路径同本地名的重复需求与本地名为空的需求均不冲突。
func TestValidateNeededImportLocals(t *testing.T) {
	tests := []struct {
		name    string
		needed  []neededImport
		wantErr string
	}{
		{"空需求", nil, ""},
		{
			name:   "不同本地名不冲突",
			needed: []neededImport{{path: "time", local: "time"}, {path: "os", local: "os"}},
		},
		{
			name:   "同路径同本地名重复不冲突",
			needed: []neededImport{{path: "time", local: "time"}, {path: "time", local: "time"}},
		},
		{
			name:    "不同路径同本地名冲突",
			needed:  []neededImport{{path: "time", local: "x"}, {path: "os", local: "x"}},
			wantErr: `import 别名冲突: 待补本地名 "x" 同时需要 "time" 与 "os"`,
		},
		{
			name:   "本地名为空不参与冲突",
			needed: []neededImport{{path: "time", local: ""}, {path: "os", local: ""}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNeededImportLocals(tt.needed)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("应放行，实际报错: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应返回别名冲突错误")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("错误应包含 %q，实际 %v", tt.wantErr, err)
			}
		})
	}
}
