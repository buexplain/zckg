// 本文件为 dsn.go 的单元测试：MySQL DSN 的 loc 推导与按驱动名的时区选择。
package zcdb

import (
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// TestParseMySQLDSNLoc 锁定 loc 推导与 go-sql-driver 的解析规则一致：
// 参数段取「最后一个 / 之后的首个 ?」，key 区分大小写，值经 url.QueryUnescape 后交给 time.LoadLocation；
// 未指定、缺参数段、无法反转义或时区名非法时一律回退 UTC（与驱动 NewConfig 的默认 Loc 一致）。
func TestParseMySQLDSNLoc(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载 Asia/Shanghai 失败（测试环境缺少 tzdata）: %v", err)
	}
	tests := []struct {
		name string
		dsn  string
		want string
	}{
		{"无参数段", "root:root@tcp(127.0.0.1:3306)/zckg", "UTC"},
		{"无参数段但库名含问号前无参数", "root:root@tcp(127.0.0.1:3306)/zckg?", "UTC"},
		{"loc=UTC", "root:root@tcp(127.0.0.1:3306)/zckg?loc=UTC", "UTC"},
		{"loc=Local", "root:root@tcp(127.0.0.1:3306)/zckg?loc=Local", "Local"},
		{"loc 值需反转义", "root:root@tcp(127.0.0.1:3306)/zckg?loc=Asia%2FShanghai", "Asia/Shanghai"},
		{"loc 值未编码斜杠不是合法参数", "root:root@tcp(127.0.0.1:3306)/zckg?loc=Asia/Shanghai", "UTC"},
		{"loc 在其它参数之后", "root:root@tcp(127.0.0.1:3306)/zckg?parseTime=false&loc=Local", "Local"},
		{"loc 在其它参数之前", "root:root@tcp(127.0.0.1:3306)/zckg?loc=Local&parseTime=false", "Local"},
		{"密码含斜杠取最后一个斜杠", "root:pa/ss@tcp(127.0.0.1:3306)/zckg?loc=Local", "Local"},
		{"地址含斜杠取最后一个斜杠", "root:root@unix(/var/run/mysqld/mysqld.sock)/zckg?loc=Local", "Local"},
		{"key 大小写敏感", "root:root@tcp(127.0.0.1:3306)/zckg?LOC=Local", "UTC"},
		{"未知时区回退 UTC", "root:root@tcp(127.0.0.1:3306)/zckg?loc=Not/AZone", "UTC"},
		{"值无法反转义回退 UTC", "root:root@tcp(127.0.0.1:3306)/zckg?loc=%zz", "UTC"},
		{"无斜杠回退 UTC", "root:root@tcp(127.0.0.1:3306)", "UTC"},
		{"空 DSN 回退 UTC", "", "UTC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseMySQLDSNLoc(tt.dsn)
			if got.String() != tt.want {
				t.Errorf("parseMySQLDSNLoc(%q) = %q, want %q", tt.dsn, got.String(), tt.want)
			}
		})
	}
	// 反向自检：Asia/Shanghai 与 UTC 确实不同，避免上表全部退化为同一时区时空转。
	if shanghai.String() == time.UTC.String() {
		t.Fatal("Asia/Shanghai 与 UTC 不应相同，测试环境异常")
	}
}

// TestParseMySQLDSNLoc_MatchesDriver 用驱动自带的 ParseDSN 作独立 oracle：
// 自实现的 loc 推导必须与 go-sql-driver 解析出的 cfg.Loc 一致（含参数段定位、大小写敏感、
// 未编码斜杠、非法时区等边界）。驱动解析失败的 DSN 按约定回退 UTC。
func TestParseMySQLDSNLoc_MatchesDriver(t *testing.T) {
	dsns := []string{
		"root:root@tcp(127.0.0.1:3306)/zckg",
		"root:root@tcp(127.0.0.1:3306)/zckg?parseTime=true&loc=Local",
		"root:root@tcp(127.0.0.1:3306)/zckg?loc=UTC",
		"root:root@tcp(127.0.0.1:3306)/zckg?loc=Asia%2FShanghai",
		"root:root@tcp(127.0.0.1:3306)/zckg?loc=Asia/Shanghai",
		"root:pa/ss@tcp(127.0.0.1:3306)/zckg?loc=Local",
		"root:root@unix(/var/run/mysqld/mysqld.sock)/zckg?loc=Local",
		"root:root@tcp(127.0.0.1:3306)/zckg?LOC=Local",
		"root:root@tcp(127.0.0.1:3306)/zckg?loc=Not/AZone",
		"root:root@tcp(127.0.0.1:3306)",
		"",
	}
	for _, dsn := range dsns {
		want := time.UTC
		if cfg, err := mysql.ParseDSN(dsn); err == nil && cfg.Loc != nil {
			want = cfg.Loc
		}
		got := parseMySQLDSNLoc(dsn)
		if got.String() != want.String() {
			t.Errorf("parseMySQLDSNLoc(%q) = %q, 驱动解析为 %q", dsn, got.String(), want.String())
		}
	}
}

// TestScanLocFromDSN 锁定只有 MySQL 驱动按 DSN 推导时区，其余驱动固定 UTC。
func TestScanLocFromDSN(t *testing.T) {
	tests := []struct {
		name   string
		driver string
		dsn    string
		want   string
	}{
		{"mysql 取 loc", "mysql", "root:root@tcp(127.0.0.1:3306)/zckg?loc=Local", "Local"},
		{"mysql 无 loc", "mysql", "root:root@tcp(127.0.0.1:3306)/zckg", "UTC"},
		{"postgres 忽略 loc", "postgres", "host=127.0.0.1 loc=Local", "UTC"},
		{"sqlite 忽略 loc", "sqlite", "file:test.db?loc=Local", "UTC"},
		{"未知驱动", "oracle", "whatever?loc=Local", "UTC"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scanLocFromDSN(tt.driver, tt.dsn).String(); got != tt.want {
				t.Errorf("scanLocFromDSN(%q, %q) = %q, want %q", tt.driver, tt.dsn, got, tt.want)
			}
		})
	}
}

// TestParseMySQLDSNLoc_UnknownZone 覆盖「编码后的未知时区」分支：
// url.QueryUnescape 成功后 time.LoadLocation 失败，必须回退 UTC。
// 用编码形式是因为未编码的 / 会被当作库名分隔符，提前走不到该分支。
func TestParseMySQLDSNLoc_UnknownZone(t *testing.T) {
	const dsn = "root:root@tcp(127.0.0.1:3306)/zckg?loc=Not%2FAZone"
	if got := parseMySQLDSNLoc(dsn); got.String() != "UTC" {
		t.Fatalf("parseMySQLDSNLoc(%q) = %q, want UTC", dsn, got.String())
	}
}
