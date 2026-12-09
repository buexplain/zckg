package zcmodel

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestWriteGeneratedFile_SyntaxError 验证落盘前语法自校验：非法产物直接报错且不写出任何文件，
// 锁定 fail-safe 红线（用户代码保护与落盘安全的最后一道防线）。
func TestWriteGeneratedFile_SyntaxError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "model")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	filePath := filepath.Join(dir, "broken.go")
	err := writeGeneratedFile(filePath, []byte("package model\n\nfunc broken( {\n"))
	if err == nil {
		t.Fatalf("语法非法内容应报错，实际为 nil")
	}
	if !strings.Contains(err.Error(), "生成代码存在语法错误") {
		t.Errorf("错误信息应为语法自校验报错，实际: %v", err)
	}
	if _, statErr := os.Stat(filePath); !os.IsNotExist(statErr) {
		t.Errorf("语法非法产物不应落盘: %v", statErr)
	}
}

// TestPackageNameOf 验证包名推导：普通目录取末级目录名；位于根目录（末级名为路径分隔符）时回退为 main。
func TestPackageNameOf(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("获取工作目录失败: %v", err)
	}
	root := filepath.VolumeName(wd) + string(filepath.Separator)
	tests := []struct {
		name     string
		filePath string
		want     string
	}{
		{"普通目录", filepath.Join(t.TempDir(), "model", "user.go"), "model"},
		{"根目录回退 main", root + "user.go", "main"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := packageNameOf(tt.filePath); got != tt.want {
				t.Errorf("packageNameOf(%q) = %q, want %q", tt.filePath, got, tt.want)
			}
		})
	}
}

// ==================== 原子写入（writeFileAtomic） ====================

// TestWriteFileAtomic_StatErrorNonNotExist 覆盖 writeFileAtomic 中
// os.Stat 返回「非 NotExist」错误时直接上报的分支（如权限错误/非法文件名）。
func TestWriteFileAtomic_StatErrorNonNotExist(t *testing.T) {
	dir := t.TempDir()

	var filePath string
	if runtime.GOOS == "windows" {
		// Windows：非法文件名字符使 CreateFile 返回 ERROR_INVALID_NAME（非 NotExist）
		filePath = filepath.Join(dir, "bad|name.go")
	} else {
		// Unix：无权限目录使 Stat 返回 EACCES（非 NotExist）
		blocked := filepath.Join(dir, "noperm")
		if err := os.MkdirAll(blocked, 0755); err != nil {
			t.Fatalf("创建目录失败: %v", err)
		}
		if err := os.Chmod(blocked, 0); err != nil {
			t.Fatalf("修改目录权限失败: %v", err)
		}
		// Cleanup 中故意忽略错误：仅恢复临时目录权限，失败不影响断言结果（测试结束即随 TempDir 删除）
		t.Cleanup(func() { _ = os.Chmod(blocked, 0755) })
		filePath = filepath.Join(blocked, "inner.go")
	}

	err := writeFileAtomic(filePath, []byte("package x"))
	if err == nil {
		t.Fatal("期望 Stat 返回非 NotExist 错误并上报，实际成功")
	}
}

// TestWriteFileAtomic_CreateTempFails 覆盖目标目录不存在时
// os.Stat 返回 NotExist（使用默认 0644）后 CreateTemp 失败的分支。
func TestWriteFileAtomic_CreateTempFails(t *testing.T) {
	root := t.TempDir()
	missingDir := filepath.Join(root, "no_such_dir")
	filePath := filepath.Join(missingDir, "a.go")
	err := writeFileAtomic(filePath, []byte("package x"))
	if err == nil || !strings.Contains(err.Error(), "创建临时文件失败") {
		t.Fatalf("期望创建临时文件失败错误，实际: %v", err)
	}
	// 不存在的父目录不应被隐式创建（writeFileAtomic 不负责建目录）
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("父目录 no_such_dir 不应被隐式创建，os.Stat 返回: %v", statErr)
	}
}

// TestWriteFileAtomic_RenameFails 覆盖 rename 替换目标失败的分支：
// 目标路径已存在且为目录时，各平台的覆盖式 rename 均失败。
func TestWriteFileAtomic_RenameFails(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "adir")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	err := writeFileAtomic(target, []byte("package x"))
	if err == nil || !strings.Contains(err.Error(), "替换目标文件失败") {
		t.Fatalf("期望替换目标文件失败错误，实际: %v", err)
	}

	// rename 失败后 defer 应清理临时文件：父目录内只应剩下目标条目
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取父目录失败: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "adir" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("rename 失败后不应有临时文件残留，父目录实际条目: %v", names)
	}
	// 目标未被破坏：仍是原来的目录
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("目标路径应仍存在: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("rename 失败后目标路径应仍为目录，不应被替换为文件")
	}
}

// TestWriteFileAtomic_WriteChmodCloseFailures 通过内部 seam 注入临时文件 Write/Chmod/Close 失败：
// 每个阶段都必须返回对应错误，目标文件保持原字节，且不残留临时文件。
func TestWriteFileAtomic_WriteChmodCloseFailures(t *testing.T) {
	injected := errors.New("injected atomic failure")
	cases := []struct {
		name    string
		mutate  func(*atomicFileOps)
		wantErr string
	}{
		{
			name: "write",
			mutate: func(ops *atomicFileOps) {
				ops.write = func(*os.File, []byte) (int, error) { return 0, injected }
			},
			wantErr: "写入临时文件失败",
		},
		{
			name: "chmod",
			mutate: func(ops *atomicFileOps) {
				ops.chmod = func(*os.File, os.FileMode) error { return injected }
			},
			wantErr: "设置文件权限失败",
		},
		{
			name: "close",
			mutate: func(ops *atomicFileOps) {
				ops.close = func(*os.File) error { return injected }
			},
			wantErr: "关闭临时文件失败",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target.go")
			orig := []byte("package model\n\nconst Keep = 1\n")
			if err := os.WriteFile(target, orig, 0644); err != nil {
				t.Fatalf("写入目标文件失败: %v", err)
			}
			ops := defaultAtomicFileOps
			tc.mutate(&ops)
			err := writeFileAtomicWithOps(target, []byte("package model\n\nconst Changed = 2\n"), ops)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), injected.Error()) {
				t.Fatalf("期望 %s 且携带注入错误，实际: %v", tc.wantErr, err)
			}
			content, readErr := os.ReadFile(target)
			if readErr != nil {
				t.Fatalf("读取目标文件失败: %v", readErr)
			}
			if !bytes.Equal(content, orig) {
				t.Fatalf("失败后目标文件不得改变\nwant:\n%s\ngot:\n%s", orig, content)
			}
			entries, readDirErr := os.ReadDir(dir)
			if readDirErr != nil {
				t.Fatalf("读取目录失败: %v", readDirErr)
			}
			if len(entries) != 1 || entries[0].Name() != "target.go" {
				t.Fatalf("失败后不应残留临时文件，目录内容: %v", entries)
			}
		})
	}
}

// TestBuildFileContent 验证新建文件内容组装：package 行 + import 声明 + Entity 段 + DO 段，
// 段间空行与结尾换行固定；无 import 需求时不输出 import 段（也不留多余空行）；
// 产物必须能被 go/parser 解析（组装阶段不得产出语法非法文本）。
func TestBuildFileContent(t *testing.T) {
	const entityCode = "type UserEntity struct {\n\tID int64\n}"
	const doCode = "type UserDO struct {\n\tID any\n}"
	tests := []struct {
		name    string
		pkgName string
		needed  []neededImport
		want    string
	}{
		{
			name:    "无 import 需求",
			pkgName: "model",
			want:    "package model\n\n" + entityCode + "\n\n" + doCode + "\n",
		},
		{
			name:    "单条 import",
			pkgName: "model",
			needed:  []neededImport{{path: "time", local: "time"}},
			want:    "package model\n\nimport \"time\"\n\n" + entityCode + "\n\n" + doCode + "\n",
		},
		{
			name:    "多条 import 块",
			pkgName: "model",
			needed:  []neededImport{{path: "time", local: "time"}, {path: "net/http", local: "http"}},
			want:    "package model\n\nimport (\n\t\"net/http\"\n\t\"time\"\n)\n\n" + entityCode + "\n\n" + doCode + "\n",
		},
		{
			name:    "包名取调用方传入值",
			pkgName: "gen",
			want:    "package gen\n\n" + entityCode + "\n\n" + doCode + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildFileContent(tt.pkgName, entityCode, doCode, tt.needed)
			if got != tt.want {
				t.Fatalf("buildFileContent() = %q, want %q", got, tt.want)
			}
			parseTestFile(t, got)
		})
	}
}
