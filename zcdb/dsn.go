package zcdb

import (
	"net/url"
	"strings"
	"time"
)

// scanLocFromDSN 按驱动名推导「无时区时间文本」的解释位置。
// 只有 MySQL 的 DSN 携带 loc 参数（go-sql-driver 用它解释 parseTime=true 的日期时间文本），
// 其余驱动（PostgreSQL 的 lib/pq、SQLite 的 modernc.org/sqlite）不携带该语义，固定按 UTC。
// 从库 DSN 不参与推导：扫描路径无法区分结果集来自主库还是从库，
// 读写分离部署应保持主从 DSN 的 loc 一致。
func scanLocFromDSN(driverName, dsn string) *time.Location {
	if driverName != "mysql" {
		return time.UTC
	}
	return parseMySQLDSNLoc(dsn)
}

// parseMySQLDSNLoc 自行解析 MySQL DSN 的 loc 参数（zcdb 核心不依赖任何驱动包）。
//
// DSN 形态：[user[:password]@][net[(addr)]]/dbname[?param1=value1&paramN=valueN]
// 参数段从「最后一个 / 之后的首个 ?」开始（密码或地址里可能含 /，故取最后一个 /）；
// 参数按 & 切分、首个 = 左侧为 key（区分大小写，与驱动一致），loc 的值经 url.QueryUnescape
// 后交给 time.LoadLocation。
//
// 未指定 loc、DSN 不含参数段、值无法反转义或时区名非法时一律返回 time.UTC——
// 与驱动 NewConfig 的默认 Loc 一致；连接本身是否合法仍由驱动在 sql.Open 时判定，
// 本函数只负责推导时区，不参与连接建立。
func parseMySQLDSNLoc(dsn string) *time.Location {
	slash := strings.LastIndexByte(dsn, '/')
	if slash < 0 {
		return time.UTC
	}
	rest := dsn[slash+1:]
	q := strings.IndexByte(rest, '?')
	if q < 0 {
		return time.UTC
	}
	for _, param := range strings.Split(rest[q+1:], "&") {
		key, value, found := strings.Cut(param, "=")
		if !found || key != "loc" {
			continue
		}
		unescaped, err := url.QueryUnescape(value)
		if err != nil {
			return time.UTC
		}
		loc, err := time.LoadLocation(unescaped)
		if err != nil {
			return time.UTC
		}
		return loc
	}
	return time.UTC
}
