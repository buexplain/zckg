package zcmodel

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"sort"
	"strconv"
	"strings"
)

// formatNeededImport 输出一条 import spec：本地名与路径默认包名一致且路径非版本化时省略别名，
// 否则显式写出生成代码需要的本地名（如 rand "math/rand/v2"），确保 selector 必然可解析。
func formatNeededImport(req neededImport) string {
	spec := strconv.Quote(req.path)
	if req.local != "" && (req.local != importPathLocalName(req.path) || importPathNeedsExplicitAlias(req.path)) {
		return req.local + " " + spec
	}
	return spec
}

// buildImportDecl 将 import 需求列表组装为合法的 import 声明：
// 单条输出 import "time"，多条输出 import (…) 块；空列表返回空字符串。
// 按「路径 + 本地名」排序，保证输出稳定且符合 gofmt 风格。
func buildImportDecl(needed []neededImport) string {
	if len(needed) == 0 {
		return ""
	}
	sorted := append([]neededImport(nil), needed...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].path != sorted[j].path {
			return sorted[i].path < sorted[j].path
		}
		return sorted[i].local < sorted[j].local
	})
	if len(sorted) == 1 {
		return "import " + formatNeededImport(sorted[0])
	}
	var buf bytes.Buffer
	buf.WriteString("import (\n")
	for _, req := range sorted {
		buf.WriteString("\t")
		buf.WriteString(formatNeededImport(req))
		buf.WriteString("\n")
	}
	buf.WriteString(")")
	return buf.String()
}

// importPathLocalName 返回导入路径在未指定别名时绑定的默认包名，无法确定时返回空串：
// 路径末段为主版本后缀（vN）时取前一段，形如 yaml.vN 时去除版本后缀；
// "C" 不是可引用的包名；其余末段不是合法标识符时返回空串。
func importPathLocalName(path string) string {
	if path == "C" {
		return ""
	}
	parts := strings.Split(path, "/")
	last := parts[len(parts)-1]
	if len(last) > 1 && last[0] == 'v' && strings.Trim(last[1:], "0123456789") == "" {
		if len(parts) < 2 {
			return ""
		}
		last = parts[len(parts)-2]
	} else if base, suffix, ok := strings.Cut(last, ".v"); ok && strings.Trim(suffix, "0123456789") == "" && suffix != "" {
		last = base
	}
	if !token.IsIdentifier(last) {
		return ""
	}
	return last
}

// importPathNeedsExplicitAlias 报告版本化路径是否应显式写别名。
// 版本化路径的真实包名不能仅由路径末段可靠推断，即使推导值与 selector 本地名一致，
// 也显式写别名以确保生成代码必然可解析。
func importPathNeedsExplicitAlias(path string) bool {
	parts := strings.Split(path, "/")
	last := parts[len(parts)-1]
	if len(last) > 1 && last[0] == 'v' && strings.Trim(last[1:], "0123456789") == "" {
		return true
	}
	_, suffix, ok := strings.Cut(last, ".v")
	return ok && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

// importLocalName 返回 import spec 在文件内绑定的包名，无法确定时返回空串：
// 具名别名取别名；_ 与 . 导入不绑定可移除的包名；无别名时取路径的默认包名（见 importPathLocalName）。
func importLocalName(spec *ast.ImportSpec) string {
	if spec.Name != nil {
		if spec.Name.Name == "_" || spec.Name.Name == "." {
			return ""
		}
		return spec.Name.Name
	}
	path, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return ""
	}
	return importPathLocalName(path)
}

// collectSelectorRefs 收集节点内选择器表达式 X.Sel 中作为 X 的包引用标识符名。
// 仅收集未绑定到文件内声明的标识符（id.Obj == nil）：局部变量遮蔽包名时
// （如函数内 time := ...; time.Now），该选择器不是包引用，不能据此保留 import。
func collectSelectorRefs(node ast.Node, into map[string]bool) {
	ast.Inspect(node, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Obj == nil {
			into[id.Name] = true
		}
		return true
	})
}

func findUnusedGeneratedImports(file *ast.File, neededImports []neededImport, oldGenRefs, usedRefs map[string]bool) (map[ast.Spec]bool, map[*ast.GenDecl]bool) {
	// 同一路径改用其他别名时，旧绑定也须删除；用户代码仍引用或生成代码仍需要的绑定必须保留。
	neededBindings := make(map[string]map[string]bool, len(neededImports))
	for _, req := range neededImports {
		if neededBindings[req.path] == nil {
			neededBindings[req.path] = make(map[string]bool)
		}
		neededBindings[req.path][req.local] = true
	}
	removedSpecs := make(map[ast.Spec]bool)
	droppedImportDecls := make(map[*ast.GenDecl]bool)
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.IMPORT {
			continue
		}
		removed := 0
		for _, spec := range d.Specs {
			impSpec, ok := spec.(*ast.ImportSpec)
			if !ok {
				continue
			}
			name := importLocalName(impSpec)
			path, _ := strconv.Unquote(impSpec.Path.Value)
			keepForGeneration := neededBindings[path][name]
			if name != "" && oldGenRefs[name] && !usedRefs[name] && !keepForGeneration {
				removedSpecs[spec] = true
				removed++
			}
		}
		if removed > 0 && removed == len(d.Specs) {
			droppedImportDecls[d] = true
		}
	}
	return removedSpecs, droppedImportDecls
}

func findMissingImports(neededImports []neededImport, existingImports map[string]bool, existingImportNames map[string]string) ([]neededImport, error) {
	var missingImports []neededImport
	plannedImportNames := make(map[string]string)
	for _, req := range neededImports {
		if req.local == "" {
			if existingImports[req.path] {
				continue
			}
			missingImports = append(missingImports, req)
			continue
		}
		if existingImportNames[req.local] == req.path {
			continue
		}
		if existingImports[req.path] && req.local == importPathLocalName(req.path) {
			continue
		}
		if boundPath, ok := existingImportNames[req.local]; ok && boundPath != req.path {
			return nil, fmt.Errorf("import 别名冲突: 本地名 %q 已绑定到 %q，生成代码需要 %q", req.local, boundPath, req.path)
		}
		if boundPath, ok := plannedImportNames[req.local]; ok {
			if boundPath == req.path {
				continue
			}
			return nil, fmt.Errorf("import 别名冲突: 待补本地名 %q 同时需要 %q 与 %q", req.local, boundPath, req.path)
		}
		plannedImportNames[req.local] = req.path
		missingImports = append(missingImports, req)
	}
	return missingImports, nil
}

// validateNeededImportLocals 预检生成代码的 import 需求：不同路径不得占用同一本地名。
// 新建文件没有既有 import 可对照，必须在写文件前完成这项检查，避免输出重复声明的 import。
func validateNeededImportLocals(needed []neededImport) error {
	planned := make(map[string]string, len(needed))
	for _, req := range needed {
		if req.local == "" {
			continue
		}
		if boundPath, ok := planned[req.local]; ok && boundPath != req.path {
			return fmt.Errorf("import 别名冲突: 待补本地名 %q 同时需要 %q 与 %q", req.local, boundPath, req.path)
		}
		planned[req.local] = req.path
	}
	return nil
}
