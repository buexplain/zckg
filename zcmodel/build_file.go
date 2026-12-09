package zcmodel

import (
	"bytes"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
)

// buildFileContent 组装新建文件的完整内容：package + imports + Entity 生成代码 + DO 生成代码。
func buildFileContent(pkgName, entityCode, doCode string, neededImports []neededImport) string {
	var buf bytes.Buffer
	buf.WriteString(fmt.Sprintf("package %s\n", pkgName))
	if imp := buildImportDecl(neededImports); imp != "" {
		buf.WriteString("\n")
		buf.WriteString(imp)
		buf.WriteString("\n")
	}
	buf.WriteString("\n")
	buf.WriteString(entityCode)
	buf.WriteString("\n\n")
	buf.WriteString(doCode)
	buf.WriteString("\n")
	return buf.String()
}

// atomicFileOps 是 writeFileAtomic 的窄内部文件操作 seam，仅用于单元测试注入
// Write/Chmod/Close 等标准库无法稳定模拟的故障；生产路径始终使用 defaultAtomicFileOps。
type atomicFileOps struct {
	createTemp func(dir, pattern string) (*os.File, error)
	write      func(f *os.File, b []byte) (int, error)
	chmod      func(f *os.File, mode os.FileMode) error
	close      func(f *os.File) error
	rename     func(oldPath, newPath string) error
}

var defaultAtomicFileOps = atomicFileOps{
	createTemp: os.CreateTemp,
	write:      (*os.File).Write,
	chmod:      (*os.File).Chmod,
	close:      (*os.File).Close,
	rename:     os.Rename,
}

// writeFileAtomic 原子写入：同目录创建临时文件，写入并应用权限位后 rename 覆盖目标，
// 避免进程中断/磁盘满时留下截断的半文件；目标文件已存在时保留其原权限位，不存在时使用 0644。
func writeFileAtomic(filePath string, content []byte) error {
	return writeFileAtomicWithOps(filePath, content, defaultAtomicFileOps)
}

func writeFileAtomicWithOps(filePath string, content []byte, ops atomicFileOps) error {
	dir := filepath.Dir(filePath)
	mode := os.FileMode(0644)
	if info, err := os.Stat(filePath); err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := ops.createTemp(dir, filepath.Base(filePath)+".tmp*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %v", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()
	if _, err := ops.write(tmp, content); err != nil {
		return fmt.Errorf("写入临时文件失败: %v", err)
	}
	if err := ops.chmod(tmp, mode); err != nil {
		return fmt.Errorf("设置文件权限失败: %v", err)
	}
	if err := ops.close(tmp); err != nil {
		return fmt.Errorf("关闭临时文件失败: %v", err)
	}
	// Go 在 Windows 上使用 MOVEFILE_REPLACE_EXISTING，rename 可直接覆盖已存在的目标文件
	if err := ops.rename(tmpName, filePath); err != nil {
		return fmt.Errorf("替换目标文件失败: %v", err)
	}
	return nil
}

// writeGeneratedFile 落盘前的最终防线：对完整文件内容执行 go/parser 自校验（go/format.Source
// 内部解析失败即返回错误），任何语法非法的产物都不写出；通过后以 gofmt 标准格式原子写入，
// 顺带解决多字节列名的对齐、import 分组、空行等格式问题。
func writeGeneratedFile(filePath string, content []byte) error {
	formatted, err := format.Source(content)
	if err != nil {
		return fmt.Errorf("生成代码存在语法错误: %v", err)
	}
	return writeFileAtomic(filePath, formatted)
}

// packageNameOf 推导新建文件的 Go 包名：取输出文件所在目录的绝对路径末级目录名，
// 使相对路径 "." 也能解析为当前目录的实际名称；无法推导（Abs 失败、位于根目录）时回退为 "main"。
func packageNameOf(filePath string) string {
	dir, err := filepath.Abs(filepath.Dir(filePath))
	if err != nil {
		return "main"
	}
	name := filepath.Base(dir)
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "main"
	}
	return name
}
