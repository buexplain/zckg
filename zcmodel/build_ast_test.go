package zcmodel

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestSplitGeneratedCode 验证生成代码按「结构体名 / 方法名」拆分：
// 两段各自携带其 Doc 注释；缺失声明返回空串；语法非法时返回解析错误。
func TestSplitGeneratedCode(t *testing.T) {
	t.Run("struct_and_documented_method", func(t *testing.T) {
		code := "// UserEntity 表实体\ntype UserEntity struct {\n\tID int64\n}\n\n// ToDO 转为 DO\nfunc (e *UserEntity) ToDO() UserDO {\n\treturn UserDO{}\n}"
		structText, methodText, err := splitGeneratedCode(code, "UserEntity", "ToDO")
		if err != nil {
			t.Fatalf("splitGeneratedCode() error = %v", err)
		}
		assertContains(t, structText, "// UserEntity 表实体", "结构体段应含前置 Doc 注释")
		assertContains(t, structText, "type UserEntity struct", "结构体段应含结构体声明")
		assertContains(t, methodText, "// ToDO 转为 DO", "方法段应含前置 Doc 注释")
		assertContains(t, methodText, "func (e *UserEntity) ToDO()", "方法段应含方法声明")
	})

	t.Run("missing_declarations", func(t *testing.T) {
		structText, methodText, err := splitGeneratedCode("", "UserEntity", "ToDO")
		if err != nil {
			t.Fatalf("splitGeneratedCode() error = %v", err)
		}
		if structText != "" || methodText != "" {
			t.Fatalf("空代码应返回两段空串，实际 struct=%q method=%q", structText, methodText)
		}
	})

	t.Run("syntax_error", func(t *testing.T) {
		if _, _, err := splitGeneratedCode("type UserEntity struct {", "UserEntity", "ToDO"); err == nil {
			t.Fatal("语法非法的生成代码应返回解析错误")
		}
	})
}

// TestStructSpecText 验证生成结构体文本转换为 type 块内 Spec 形态：删掉 type 关键字、保留 Doc 注释；
// 关键字与类型名按 AST 定位，Doc 注释或字段 tag 中出现「type <结构体名>」字样时不得误删；
// 空文本、语法非法文本与不匹配的类型名原样返回。
func TestStructSpecText(t *testing.T) {
	tests := []struct {
		name     string
		declText string
		want     string
	}{
		{
			"无 Doc 的独立声明",
			"type UserEntity struct {\n\tID int64\n}",
			"UserEntity struct {\n\tID int64\n}",
		},
		{
			"带 Doc 的声明",
			"// UserEntity 表实体\ntype UserEntity struct {\n\tID int64\n}",
			"// UserEntity 表实体\nUserEntity struct {\n\tID int64\n}",
		},
		{
			"Doc 中出现同名字样",
			"// UserEntity 说明：type UserEntity 只是注释里的字样\ntype UserEntity struct {\n\tID int64\n}",
			"// UserEntity 说明：type UserEntity 只是注释里的字样\nUserEntity struct {\n\tID int64\n}",
		},
		{"字段 tag 中出现同名字样",
			"type UserEntity struct {\n\tID int64 `description:\"type UserEntity 出现于 tag\"`\n}",
			"UserEntity struct {\n\tID int64 `description:\"type UserEntity 出现于 tag\"`\n}",
		},
		{
			"其他声明在前",
			"const C = 1\ntype UserEntity struct{}",
			"const C = 1\nUserEntity struct{}",
		},
		{"空文本", "", ""},
		{"语法非法原样返回", "type UserEntity struct {", "type UserEntity struct {"},
		{"类型名不匹配原样返回", "type OtherEntity struct{}", "type OtherEntity struct{}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := structSpecText(tt.declText, "UserEntity"); got != tt.want {
				t.Errorf("structSpecText() = %q, want %q", got, tt.want)
			}
		})
	}
}

// genDeclSpecsOf 按声明顺序收集文件中全部 GenDecl 的 spec（type/const/var），
// 用于逐 spec 断言生成类型识别，不依赖具体声明种类。
func genDeclSpecsOf(f *ast.File) []ast.Spec {
	var specs []ast.Spec
	for _, decl := range f.Decls {
		if gd, ok := decl.(*ast.GenDecl); ok {
			specs = append(specs, gd.Specs...)
		}
	}
	return specs
}

// specNameOf 返回 spec 的首个声明名，仅用于失败信息定位。
func specNameOf(spec ast.Spec) string {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return s.Name.Name
	case *ast.ValueSpec:
		if len(s.Names) > 0 {
			return s.Names[0].Name
		}
	}
	return "?"
}

// parseFuncDeclForTest 解析只含一个顶层函数声明的源码并返回该 FuncDecl，
// 逐条独立解析可避免多条声明间的顺序耦合。
func parseFuncDeclForTest(t *testing.T, decl string) *ast.FuncDecl {
	t.Helper()
	f := parseTestFile(t, "package p\n\n"+decl+"\n")
	if len(f.Decls) != 1 {
		t.Fatalf("应解析出 1 个顶层声明，实际 %d 个", len(f.Decls))
	}
	fd, ok := f.Decls[0].(*ast.FuncDecl)
	if !ok {
		t.Fatalf("顶层声明应为 FuncDecl，实际 %T", f.Decls[0])
	}
	return fd
}

// TestGeneratedTypeKind 验证生成类型识别：Entity 声明返回 (genEntType, true)、DO 声明返回 (genDoType, true)，
// 其它类型名与非 TypeSpec（const/var 的 ValueSpec）返回 (0, false)；
// entityName 与 doName 相同时按 Entity 判定（switch 首个匹配分支）。
func TestGeneratedTypeKind(t *testing.T) {
	src := "package p\n\n" +
		"type (\n\tUserEntity struct{ ID int64 }\n\tUserDO struct{ ID any }\n\tOther struct{}\n)\n\n" +
		"const C = 1\n\nvar V = 2\n"
	specs := genDeclSpecsOf(parseTestFile(t, src))
	tests := []struct {
		name string
		kind genKind
		ok   bool
	}{
		{"UserEntity", genEntType, true},
		{"UserDO", genDoType, true},
		{"Other", 0, false},
		{"C", 0, false},
		{"V", 0, false},
	}
	if len(specs) != len(tests) {
		t.Fatalf("应收集到 %d 个 spec，实际 %d 个", len(tests), len(specs))
	}
	for i, tt := range tests {
		if got := specNameOf(specs[i]); got != tt.name {
			t.Fatalf("spec[%d] 名称期望 %q，实际 %q", i, tt.name, got)
		}
		kind, ok := generatedTypeKind(specs[i], "UserEntity", "UserDO")
		if kind != tt.kind || ok != tt.ok {
			t.Errorf("generatedTypeKind(%s) = (%d, %v), want (%d, %v)", tt.name, kind, ok, tt.kind, tt.ok)
		}
	}

	t.Run("Entity 与 DO 同名时按 Entity 判定", func(t *testing.T) {
		same := genDeclSpecsOf(parseTestFile(t, "package p\n\ntype Same struct{}\n"))
		kind, ok := generatedTypeKind(same[0], "Same", "Same")
		if kind != genEntType || !ok {
			t.Errorf("generatedTypeKind(Same) = (%d, %v), want (%d, true)", kind, ok, genEntType)
		}
	})
}

// TestIsGeneratedTypeSpec 验证 isGeneratedTypeSpec 的判定与 generatedTypeKind 的 ok 位一致：
// Entity/DO 返回 true，其它类型名与非 TypeSpec 返回 false。
func TestIsGeneratedTypeSpec(t *testing.T) {
	src := "package p\n\n" +
		"type (\n\tUserEntity struct{}\n\tUserDO struct{}\n\tOther struct{}\n)\n\n" +
		"const C = 1\n"
	specs := genDeclSpecsOf(parseTestFile(t, src))
	want := []bool{true, true, false, false}
	if len(specs) != len(want) {
		t.Fatalf("应收集到 %d 个 spec，实际 %d 个", len(want), len(specs))
	}
	for i, w := range want {
		if got := isGeneratedTypeSpec(specs[i], "UserEntity", "UserDO"); got != w {
			t.Errorf("isGeneratedTypeSpec(spec[%d]=%s) = %v, want %v", i, specNameOf(specs[i]), got, w)
		}
	}
}

// TestReceiverTypeName 验证接收者类型名提取：指针接收者、值接收者与括号包裹（含多层、括号内指针）
// 均返回类型名；无接收者、泛型接收者、选择器接收者与指针指向非标识符时返回空串。
func TestReceiverTypeName(t *testing.T) {
	tests := []struct {
		name string
		decl string
		want string
	}{
		{"指针接收者", "func (e *UserEntity) ToDO() {}", "UserEntity"},
		{"值接收者", "func (e UserEntity) ToDO() {}", "UserEntity"},
		{"括号值接收者", "func (e (UserEntity)) ToDO() {}", "UserEntity"},
		{"括号指针接收者", "func (e *(UserEntity)) ToDO() {}", "UserEntity"},
		{"多层括号指针接收者", "func (e *((UserEntity))) ToDO() {}", "UserEntity"},
		{"DO 类型", "func (d *UserDO) ToEntity() {}", "UserDO"},
		{"无接收者", "func ToDO() {}", ""},
		{"泛型接收者", "func (e *UserEntity[T]) ToDO() {}", ""},
		{"选择器接收者", "func (e *pkg.UserEntity) ToDO() {}", ""},
		{"指针指向非标识符", "func (e *[]UserEntity) ToDO() {}", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := receiverTypeName(parseFuncDeclForTest(t, tt.decl)); got != tt.want {
				t.Errorf("receiverTypeName(%s) = %q, want %q", tt.decl, got, tt.want)
			}
		})
	}
}

// TestIsGeneratedMethod 验证生成方法识别：Entity 的 ToDO 在指针/值/括号接收者下均为 true；
// 方法名或接收者类型不匹配、无接收者、泛型与选择器接收者均为 false；
// DO 上的方法（含 ToEntity）一律属用户代码。
func TestIsGeneratedMethod(t *testing.T) {
	tests := []struct {
		name string
		decl string
		want bool
	}{
		{"Entity 指针 ToDO", "func (e *UserEntity) ToDO() {}", true},
		{"Entity 值 ToDO", "func (e UserEntity) ToDO() {}", true},
		{"Entity 括号 ToDO", "func (e (UserEntity)) ToDO() {}", true},
		{"Entity 括号指针 ToDO", "func (e *(UserEntity)) ToDO() {}", true},
		{"DO 指针 ToEntity", "func (d *UserDO) ToEntity() {}", false},
		{"DO 值 ToEntity", "func (d UserDO) ToEntity() {}", false},
		{"Entity 的其它方法", "func (e *UserEntity) Custom() {}", false},
		{"DO 的 ToDO", "func (d *UserDO) ToDO() {}", false},
		{"Entity 的 ToEntity", "func (e *UserEntity) ToEntity() {}", false},
		{"其它类型的 ToDO", "func (o *Other) ToDO() {}", false},
		{"无接收者函数", "func ToDO() {}", false},
		{"泛型接收者", "func (e *UserEntity[T]) ToDO() {}", false},
		{"选择器接收者", "func (e *pkg.UserEntity) ToDO() {}", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isGeneratedMethod(parseFuncDeclForTest(t, tt.decl), "UserEntity"); got != tt.want {
				t.Errorf("isGeneratedMethod(%s) = %v, want %v", tt.decl, got, tt.want)
			}
		})
	}
}

// TestUnwrapParen 验证括号解包：单层与多层括号返回内层表达式，非括号表达式原样返回；
// 指针类型只剥外层括号、仍保留 StarExpr（解包不解引用）。
func TestUnwrapParen(t *testing.T) {
	tests := []struct {
		name     string
		expr     string
		wantType string
		wantName string
	}{
		{"单层括号", "(a)", "*ast.Ident", "a"},
		{"多层括号", "((a))", "*ast.Ident", "a"},
		{"无括号", "a", "*ast.Ident", "a"},
		{"指针外层括号", "(*T)", "*ast.StarExpr", "T"},
		{"指针多层括号", "(((*T)))", "*ast.StarExpr", "T"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expr, err := parser.ParseExpr(tt.expr)
			if err != nil {
				t.Fatalf("解析表达式 %q 失败: %v", tt.expr, err)
			}
			got := unwrapParen(expr)
			if gotType := fmt.Sprintf("%T", got); gotType != tt.wantType {
				t.Fatalf("unwrapParen(%s) 类型 = %s, want %s", tt.expr, gotType, tt.wantType)
			}
			switch want := tt.wantType; want {
			case "*ast.Ident":
				if id, ok := got.(*ast.Ident); !ok || id.Name != tt.wantName {
					t.Errorf("unwrapParen(%s) = %v, want Ident %q", tt.expr, got, tt.wantName)
				}
			case "*ast.StarExpr":
				star, ok := got.(*ast.StarExpr)
				if !ok {
					t.Fatalf("unwrapParen(%s) 应为 *ast.StarExpr，实际 %T", tt.expr, got)
				}
				if id, ok := star.X.(*ast.Ident); !ok || id.Name != tt.wantName {
					t.Errorf("unwrapParen(%s) 指针内层 = %v, want Ident %q", tt.expr, star.X, tt.wantName)
				}
			}
		})
	}
}

// TestValidateGeneratedTypeParams 验证泛型生成骨架拒绝：已存在的 Entity/DO 声明带类型参数时
// 报错并点名具体类型（独立声明与 type 块内声明均覆盖）；非生成类型的泛型声明、
// 无类型参数的生成类型与空文件均放行。
func TestValidateGeneratedTypeParams(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{"Entity 带类型参数", "type UserEntity[T any] struct{ V T }", "已有生成类型 UserEntity 带类型参数"},
		{"DO 带类型参数", "type UserDO[T any] struct{ V T }", "已有生成类型 UserDO 带类型参数"},
		{"type 块内 Entity 带类型参数", "type (\n\tOther struct{}\n\tUserEntity[T any] struct{ V T }\n)", "已有生成类型 UserEntity 带类型参数"},
		{"非生成类型带类型参数", "type Other[T any] struct{ V T }", ""},
		{"生成类型无类型参数", "type UserEntity struct{ V int }", ""},
		{"空文件", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGeneratedTypeParams(parseTestFile(t, "package p\n\n"+tt.src+"\n"), "UserEntity", "UserDO")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("应放行，实际报错: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("泛型生成骨架应被拒绝，实际未报错")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("错误应包含 %q，实际 %v", tt.wantErr, err)
			}
			if !strings.Contains(err.Error(), "zcmodel 不支持泛型生成骨架") {
				t.Errorf("错误应说明不支持泛型生成骨架，实际 %v", err)
			}
		})
	}
}

// TestCollectRegenerationRefs 验证再生成引用收集的三条边界：
// 旧生成声明（Entity/DO 类型与 ToDO 方法）的包引用计入 oldGenRefs；
// 用户声明与新生成代码的包引用计入 usedRefs；被局部变量遮蔽的同名标识符不算包引用。
// 另锁定合并解析新生成代码失败时返回错误（Entity 段无 import 而 DO 段带 import 时触发）。
func TestCollectRegenerationRefs(t *testing.T) {
	const orig = `package p

import (
	"fmt"
	"os"
	"time"
)

type UserEntity struct {
	CreatedAt time.Time
}

func (e *UserEntity) ToDO() UserDO {
	fmt.Println("x")
	return UserDO{}
}

func helper() {
	os.Exit(0)
}
`
	const plainEntity = "type UserEntity struct {\n\tID int64\n}"
	const plainDO = "type UserDO struct {\n\tID any\n}"

	t.Run("旧生成引用与用户引用分离", func(t *testing.T) {
		oldGenRefs, usedRefs, err := collectRegenerationRefs(parseTestFile(t, orig), "UserEntity", plainEntity, "UserDO", plainDO)
		if err != nil {
			t.Fatalf("collectRegenerationRefs() error = %v", err)
		}
		if got := sortedBoolKeys(oldGenRefs); !reflect.DeepEqual(got, []string{"fmt", "time"}) {
			t.Errorf("oldGenRefs = %v, want [fmt time]", got)
		}
		if got := sortedBoolKeys(usedRefs); !reflect.DeepEqual(got, []string{"os"}) {
			t.Errorf("usedRefs = %v, want [os]", got)
		}
	})

	t.Run("新生成代码的引用计入 usedRefs", func(t *testing.T) {
		entityCode := "type UserEntity struct {\n\tCreatedAt time.Time\n}"
		_, usedRefs, err := collectRegenerationRefs(parseTestFile(t, orig), "UserEntity", entityCode, "UserDO", plainDO)
		if err != nil {
			t.Fatalf("collectRegenerationRefs() error = %v", err)
		}
		if got := sortedBoolKeys(usedRefs); !reflect.DeepEqual(got, []string{"os", "time"}) {
			t.Errorf("usedRefs = %v, want [os time]", got)
		}
	})

	t.Run("type 块内生成与非生成 spec 分别归属", func(t *testing.T) {
		src := "package p\n\ntype (\n\tUserDO struct{ At time.Time }\n\tOther struct{ P os.FileMode }\n)\n"
		oldGenRefs, usedRefs, err := collectRegenerationRefs(parseTestFile(t, src), "UserEntity", plainEntity, "UserDO", plainDO)
		if err != nil {
			t.Fatalf("collectRegenerationRefs() error = %v", err)
		}
		if got := sortedBoolKeys(oldGenRefs); !reflect.DeepEqual(got, []string{"time"}) {
			t.Errorf("oldGenRefs = %v, want [time]", got)
		}
		if got := sortedBoolKeys(usedRefs); !reflect.DeepEqual(got, []string{"os"}) {
			t.Errorf("usedRefs = %v, want [os]", got)
		}
	})

	t.Run("局部变量遮蔽包名不算引用", func(t *testing.T) {
		src := "package p\n\nfunc helper() {\n\ttime := struct{ Now func() }{}\n\ttime.Now()\n}\n"
		oldGenRefs, usedRefs, err := collectRegenerationRefs(parseTestFile(t, src), "UserEntity", plainEntity, "UserDO", plainDO)
		if err != nil {
			t.Fatalf("collectRegenerationRefs() error = %v", err)
		}
		if got := sortedBoolKeys(oldGenRefs); len(got) != 0 {
			t.Errorf("无旧生成声明时 oldGenRefs 应为空，实际 %v", got)
		}
		if got := sortedBoolKeys(usedRefs); len(got) != 0 {
			t.Errorf("被局部变量遮蔽的 time 不应计入 usedRefs，实际 %v", got)
		}
	})

	t.Run("合并解析新生成代码失败返回错误", func(t *testing.T) {
		doCode := "import \"os\"\n\ntype UserDO struct {\n\tID any\n}"
		_, _, err := collectRegenerationRefs(parseTestFile(t, orig), "UserEntity", plainEntity, "UserDO", doCode)
		if err == nil {
			t.Fatal("Entity 段无 import 而 DO 段带 import 时合并解析应失败")
		}
		if !strings.Contains(err.Error(), "生成代码存在语法错误") {
			t.Errorf("错误应说明生成代码存在语法错误，实际 %v", err)
		}
		if !strings.Contains(err.Error(), "imports must appear before other declarations") {
			t.Errorf("错误应保留解析器原始原因，实际 %v", err)
		}
	})

	t.Run("非 GenDecl 与 FuncDecl 的顶层声明兜底计入 usedRefs", func(t *testing.T) {
		// 解析成功的文件顶层只可能是 GenDecl / FuncDecl，default 分支只为错误恢复产生的
		// BadDecl 兜底；这里用合成节点直接触发该分支，确认不 panic 且不影响引用收集结果。
		f := &ast.File{Decls: []ast.Decl{&ast.BadDecl{From: token.Pos(1), To: token.Pos(2)}}}
		oldGenRefs, usedRefs, err := collectRegenerationRefs(f, "UserEntity", plainEntity, "UserDO", plainDO)
		if err != nil {
			t.Fatalf("collectRegenerationRefs() error = %v", err)
		}
		if got := sortedBoolKeys(oldGenRefs); len(got) != 0 {
			t.Errorf("oldGenRefs 应为空，实际 %v", got)
		}
		if got := sortedBoolKeys(usedRefs); len(got) != 0 {
			t.Errorf("usedRefs 应为空，实际 %v", got)
		}
	})
}

// TestCheckFieldMethodConflicts 覆盖落盘前冲突检查的全部分支：
// 文件不存在 / 为空 / 解析失败 / 方法属其它类型 / 无冲突 → 放行；
// Entity 或 DO（含值接收者）上出现与待生成字段同名的方法 → 报错并指出方法名；
// 读取失败（路径为目录）必须上报而不是静默放行。
func TestCheckFieldMethodConflicts(t *testing.T) {
	const entityName, doName = "UserEntity", "UserDO"
	fieldNames := []string{"ID", "Nickname"}

	write := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "user.go")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("写入测试文件失败: %v", err)
		}
		return path
	}

	t.Run("文件不存在放行", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing.go")
		if err := checkFieldMethodConflicts(missing, entityName, doName, fieldNames); err != nil {
			t.Fatalf("文件不存在应放行，实际: %v", err)
		}
	})

	t.Run("空文件放行", func(t *testing.T) {
		path := write(t, "   ")
		if err := checkFieldMethodConflicts(path, entityName, doName, fieldNames); err != nil {
			t.Fatalf("空文件应放行，实际: %v", err)
		}
	})

	t.Run("解析失败放行", func(t *testing.T) {
		path := write(t, `package model

type {`)
		if err := checkFieldMethodConflicts(path, entityName, doName, fieldNames); err != nil {
			t.Fatalf("解析失败应由 writeOrReplaceStruct 统一报错，此处应放行，实际: %v", err)
		}
	})

	t.Run("其它类型的方法放行", func(t *testing.T) {
		path := write(t, `package model

type Other struct{}

func (o *Other) Nickname() {}
`)
		if err := checkFieldMethodConflicts(path, entityName, doName, fieldNames); err != nil {
			t.Fatalf("其它类型上的同名方法不应算冲突，实际: %v", err)
		}
	})

	t.Run("无冲突时放行", func(t *testing.T) {
		path := write(t, `package model

type UserEntity struct{}

func (e *UserEntity) ToDO() {}
`)
		if err := checkFieldMethodConflicts(path, entityName, doName, fieldNames); err != nil {
			t.Fatalf("无冲突应放行，实际: %v", err)
		}
	})

	t.Run("Entity 上冲突", func(t *testing.T) {
		path := write(t, `package model

type UserEntity struct{}

func (e *UserEntity) Nickname() {}
`)
		err := checkFieldMethodConflicts(path, entityName, doName, fieldNames)
		if err == nil || !strings.Contains(err.Error(), "Nickname") {
			t.Fatalf("Entity 冲突应报错并指出方法名，实际: %v", err)
		}
	})

	t.Run("DO 上值接收者冲突", func(t *testing.T) {
		path := write(t, `package model

type UserDO struct{}

func (d UserDO) ID() {}
`)
		err := checkFieldMethodConflicts(path, entityName, doName, fieldNames)
		if err == nil || !strings.Contains(err.Error(), "ID") {
			t.Fatalf("DO 值接收者冲突应报错并指出方法名，实际: %v", err)
		}
	})

	t.Run("读取失败上报", func(t *testing.T) {
		if err := checkFieldMethodConflicts(t.TempDir(), entityName, doName, fieldNames); err == nil {
			t.Fatal("路径为目录时读取必然失败，应上报错误")
		}
	})
}
