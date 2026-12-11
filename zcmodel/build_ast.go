package zcmodel

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
)

// genKind 标识骨架中的生成声明种类（Entity/DO 结构体、ToDO 方法），
// 其枚举顺序即生成声明的标准排列顺序。
type genKind int

const (
	genEntType genKind = iota // Entity 结构体
	genToDO                   // Entity 上的 ToDO 方法
	genDoType                 // DO 结构体
)

// splitGeneratedCode 把生成代码块拆成结构体声明段与方法声明段，后者可能为空：
// 结构体段为名为 structName 的 type 声明（含其 Doc 注释），方法段为名为 methodName 的函数声明（含其 Doc 注释）。
// methodName 为空串时只提取结构体段（DO 生成代码不携带方法）。
// 之所以要拆分，是因为骨架保持式合并按「逐声明独立槽位」替换——Entity 结构体与 ToDO 方法、
// DO 结构体在原文件中各自占一个槽位，必须能分别原位替换。
// 生成代码本身非法时返回错误（落盘前还有 go/format 全量自校验兜底）。
func splitGeneratedCode(code, structName, methodName string) (structText, methodText string, err error) {
	src := "package p\n\n" + code + "\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return "", "", err
	}
	tf := fset.File(f.Pos())
	off := func(p token.Pos) int { return tf.Offset(p) }
	for _, decl := range f.Decls {
		start := off(decl.Pos())
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Doc != nil {
				start = off(d.Doc.Pos())
			}
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == structName {
					structText = src[start:off(decl.End())]
				}
			}
		case *ast.FuncDecl:
			if d.Doc != nil {
				start = off(d.Doc.Pos())
			}
			if d.Name.Name == methodName {
				methodText = src[start:off(decl.End())]
			}
		}
	}
	return structText, methodText, nil
}

// structSpecText 去掉生成结构体声明中的 type 关键字，得到可放入 type (...) 块的 Spec 形态文本
// （保留其 Doc 注释）。关键字与类型名由 AST 定位，避免 Doc 注释或 tag 值中出现
// 「type <结构体名>」字样时按子串搜索截错位置——那会把注释删成半截、把关键字留在块内，
// 使落盘自校验报语法错误。declText 为空或无法解析时原样返回
// （生成代码此前已由 splitGeneratedCode 解析校验，正常不会走到解析失败分支）。
func structSpecText(declText, name string) string {
	if declText == "" {
		return ""
	}
	const prefix = "package p\n\n"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", prefix+declText+"\n", parser.ParseComments)
	if err != nil {
		return declText
	}
	tf := fset.File(file.Pos())
	base := len(prefix)
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != name {
				continue
			}
			// gd.Pos() 为 type 关键字位置，spec.Pos() 为类型名位置；两者的源码偏移差即
			// 「type」及其后空白，删掉后块内只剩「Name struct {...}」与前置 Doc 注释。
			kw, nm := tf.Offset(gd.Pos())-base, tf.Offset(spec.Pos())-base
			if kw >= 0 && nm > kw && nm <= len(declText) {
				return declText[:kw] + declText[nm:]
			}
		}
	}
	return declText
}

// generatedTypeKind 判断 TypeSpec 是否为生成的结构体声明，并返回其种类：
// Entity 结构体（genEntType）或 DO 结构体（genDoType）；非生成类型返回 false。
func generatedTypeKind(spec ast.Spec, entityName, doName string) (genKind, bool) {
	typeSpec, ok := spec.(*ast.TypeSpec)
	if !ok {
		return 0, false
	}
	switch typeSpec.Name.Name {
	case entityName:
		return genEntType, true
	case doName:
		return genDoType, true
	}
	return 0, false
}

// validateGeneratedTypeParams 拒绝泛型生成骨架，避免非泛型新声明与保留的泛型方法不兼容。
func validateGeneratedTypeParams(file *ast.File, entityName, doName string) error {
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			typeSpec, ok := spec.(*ast.TypeSpec)
			if !ok || typeSpec.TypeParams == nil || len(typeSpec.TypeParams.List) == 0 {
				continue
			}
			if _, generated := generatedTypeKind(spec, entityName, doName); generated {
				return fmt.Errorf("已有生成类型 %s 带类型参数，zcmodel 不支持泛型生成骨架；请先移除类型参数后再生成", typeSpec.Name.Name)
			}
		}
	}
	return nil
}

// isGeneratedTypeSpec 判断 TypeSpec 是否为生成的结构体声明（Entity/DO）。
func isGeneratedTypeSpec(spec ast.Spec, entityName, doName string) bool {
	_, ok := generatedTypeKind(spec, entityName, doName)
	return ok
}

func unwrapParen(expr ast.Expr) ast.Expr {
	for {
		p, ok := expr.(*ast.ParenExpr)
		if !ok {
			return expr
		}
		expr = p.X
	}
}

// receiverTypeName 返回方法接收者的类型名：指针接收者 (*Name) 与值接收者 (Name) 均返回 Name，
// 括号包裹的接收者（如 (Name)、((Name))、*(Name)）先解包再判定；无接收者或接收者为其他类型
// （如泛型、选择器表达式）时返回空串。
func receiverTypeName(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return ""
	}
	switch t := unwrapParen(decl.Recv.List[0].Type).(type) {
	case *ast.StarExpr:
		if ident, ok := unwrapParen(t.X).(*ast.Ident); ok {
			return ident.Name
		}
	case *ast.Ident:
		return t.Name
	}
	return ""
}

// isGeneratedMethod 判断方法是否为生成代码（需被移除并重新生成）。
// 同时识别指针接收者 (*EntityName) 与值接收者 (EntityName)：用户手写的值接收者
// ToDO 视为对生成方法的覆盖，一并移除，避免同名方法共存导致编译失败。
// DO 上的任何方法（含用户手写的 ToEntity）都属用户代码，不在生成区。
func isGeneratedMethod(decl *ast.FuncDecl, entityName string) bool {
	return receiverTypeName(decl) == entityName && decl.Name.Name == "ToDO"
}

func collectRegenerationRefs(file *ast.File, entityName, entityCode, doName, doCode string) (map[string]bool, map[string]bool, error) {
	// oldGenRefs 为旧生成代码的引用，usedRefs 为新生成代码与保留的用户代码的引用。
	oldGenRefs := make(map[string]bool)
	usedRefs := make(map[string]bool)
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			if d.Tok == token.TYPE {
				for _, spec := range d.Specs {
					if isGeneratedTypeSpec(spec, entityName, doName) {
						collectSelectorRefs(spec, oldGenRefs)
					} else {
						collectSelectorRefs(spec, usedRefs)
					}
				}
				continue
			}
			collectSelectorRefs(d, usedRefs)
		case *ast.FuncDecl:
			if isGeneratedMethod(d, entityName) {
				collectSelectorRefs(d, oldGenRefs)
			} else {
				collectSelectorRefs(d, usedRefs)
			}
		default:
			collectSelectorRefs(decl, usedRefs)
		}
	}
	genFile, err := parser.ParseFile(token.NewFileSet(), "", "package p\n\n"+entityCode+"\n\n"+doCode+"\n", 0)
	if err != nil {
		return nil, nil, fmt.Errorf("生成代码存在语法错误: %v", err)
	}
	collectSelectorRefs(genFile, usedRefs)
	return oldGenRefs, usedRefs, nil
}

// checkFieldMethodConflicts 检查既有文件中 Entity/DO 上的方法是否与待生成字段同名。
// Go 不允许结构体字段与方法同名（编译期错误），而落盘前只做 go/format 语法自校验，
// 因此必须在写入前判定并返回错误，保持原文件不变。
// 存量文件里的用户方法（含遗留的 ToEntity）不会被生成器移除，一旦与新字段同名产物即不可编译。
// 文件不存在、为空或解析失败时不做判定（解析失败由 writeOrReplaceStruct 统一报错）。
func checkFieldMethodConflicts(filePath, entityName, doName string, fieldNames []string) error {
	content, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(string(content)) == "" {
		return nil
	}
	file, err := parser.ParseFile(token.NewFileSet(), filePath, content, parser.ParseComments)
	if err != nil {
		return nil
	}
	fields := make(map[string]bool, len(fieldNames))
	for _, name := range fieldNames {
		fields[name] = true
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil {
			continue
		}
		recv := receiverTypeName(fn)
		if recv != entityName && recv != doName {
			continue
		}
		if fields[fn.Name.Name] {
			return fmt.Errorf("既有文件 %s 中 %s 上的方法 %s 与待生成的字段同名，产物无法编译；请先改名或删除该方法",
				filePath, recv, fn.Name.Name)
		}
	}
	return nil
}
