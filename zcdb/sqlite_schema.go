package zcdb

import (
	"context"
	"database/sql"
	"sort"
	"strings"
)

// SQLiteSchemaInspector SQLite 数据库元数据查询。
// SQLite 不支持表注释和字段注释，Comment 字段始终为空。
type SQLiteSchemaInspector struct {
	dao *DBDao
}

// Tables 查询所有用户表（注释始终为空）。
// 内部表过滤用字面前缀比较而非 LIKE：LIKE 的 '_' 是单字符通配符，
// 'sqlite_%' 会连 sqlitex_audit 这类合法用户表一起排除。
// lower() 对齐 SQLite 自身对 "sqlite_" 前缀的大小写不敏感保留规则。
func (s *SQLiteSchemaInspector) Tables(ctx context.Context) ([]TableInfo, error) {
	query := `SELECT "name", '' FROM "sqlite_master" WHERE "type" = 'table' AND lower(substr("name", 1, 7)) <> 'sqlite_' ORDER BY "name"`
	rows, err := s.dao.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	return scanTableInfo(rows)
}

// Columns 通过 PRAGMA table_info 查询字段信息（注释始终为空，EXTRA 恒为空）。
// 表名通过 WrapTable 引用后拼接到 SQL，防止注入。pk 列为联合主键时的列序（1,2,3…，0 为非主键），
// 此处仅用于判定是否主键；AUTOINCREMENT 关键字不在 table_info 中。
//
// Nullable 修正：SQLite 的 INTEGER PRIMARY KEY 是 rowid 别名，PRAGMA table_info 中 notnull=0，
// 但该列实际不能存 NULL（插入 NULL 会自动生成 rowid）。因此当主键恰为一个 INTEGER 列、且
// index_list 中没有 origin='pk' 的索引时，Nullable 记为 false——rowid 别名不建主键索引，而
// INTEGER PRIMARY KEY DESC、非 INTEGER 主键、联合主键与 WITHOUT ROWID 主键都会建 origin='pk' 索引
// （WITHOUT ROWID 的 notnull 本就为 1）。rowid 表的非 INTEGER 主键允许 NULL（SQLite 历史行为），
// 按元数据保持 Nullable=true。
func (s *SQLiteSchemaInspector) Columns(ctx context.Context, table string) ([]ColumnInfo, error) {
	wrappedTable := s.dao.grammar.WrapTable(table)
	query := "PRAGMA table_info(" + wrappedTable + ")"
	rows, err := s.dao.Query(ctx, query)
	if err != nil {
		return nil, err
	}

	var columns []ColumnInfo
	type pkColumn struct {
		name     string
		declType string
	}
	var pkColumns []pkColumn
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue *string
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			_ = rows.Close()
			return nil, err
		}
		columns = append(columns, ColumnInfo{
			Name:       name,
			Type:       colType,
			Comment:    "",
			Nullable:   notNull == 0,
			Default:    dfltValue,
			PrimaryKey: pk > 0,
		})
		if pk > 0 {
			pkColumns = append(pkColumns, pkColumn{name: name, declType: colType})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	// 结果集必须在发起下一个 PRAGMA 前关闭：连接池 MaxOpenConns 为 1 时嵌套查询会互相等待。
	if err := rows.Close(); err != nil {
		return nil, err
	}

	if len(pkColumns) == 1 && sqliteIsRowidAliasType(pkColumns[0].declType) {
		entries, err := s.sqliteIndexList(ctx, wrappedTable)
		if err != nil {
			return nil, err
		}
		hasPKIndex := false
		for _, entry := range entries {
			if entry.origin == "pk" {
				hasPKIndex = true
				break
			}
		}
		if !hasPKIndex {
			for i := range columns {
				if columns[i].Name == pkColumns[0].name {
					columns[i].Nullable = false
				}
			}
		}
	}
	return columns, nil
}

// sqliteIsRowidAliasType 判断列声明类型能否构成 rowid 别名：SQLite 只认恰好 INTEGER（大小写不敏感）。
// 类型名允许被引号或方括号包裹（如 "INTEGER"、[INTEGER]），PRAGMA 会原样返回这些符号；
// 带长度/精度的 INTEGER(8) 不是别名。
func sqliteIsRowidAliasType(declType string) bool {
	t := strings.TrimSpace(declType)
	t = strings.Trim(t, "\"'`[]")
	return strings.EqualFold(t, "INTEGER")
}

// sqliteIndexEntry 是 PRAGMA index_list 的一行（seq 由结果集顺序隐含）。
type sqliteIndexEntry struct {
	name   string
	unique bool
	origin string
}

// sqlitePrimaryIndex 从 PRAGMA table_info 的 pk 序合成主键索引行（无主键表返回 nil）：
// rowid 表的 INTEGER PRIMARY KEY（含 AUTOINCREMENT）是 rowid 别名、无需二级索引，
// index_list 中本就没有对应行，故主键行只能由此合成；TEXT 主键、联合主键与 WITHOUT ROWID 表
// 的主键会以 origin='pk' 的 sqlite_autoindex_* 出现在 index_list 中，由 Indexes 跳过以免重复。
// 合成行的 Name 取 PRIMARY（与 MySQL 一致），Columns 按 pk 值升序给出主键列序。
func (s *SQLiteSchemaInspector) sqlitePrimaryIndex(ctx context.Context, wrappedTable string) (*IndexInfo, error) {
	rows, err := s.dao.Query(ctx, "PRAGMA table_info("+wrappedTable+")")
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	type primaryColumn struct {
		name string
		pk   int
	}
	var pkColumns []primaryColumn
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue *string
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return nil, err
		}
		if pk > 0 {
			pkColumns = append(pkColumns, primaryColumn{name: name, pk: pk})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(pkColumns) == 0 {
		return nil, nil
	}
	sort.Slice(pkColumns, func(i, j int) bool { return pkColumns[i].pk < pkColumns[j].pk })
	cols := make([]string, 0, len(pkColumns))
	for _, c := range pkColumns {
		cols = append(cols, c.name)
	}
	return &IndexInfo{Name: mysqlPrimaryIndexName, Columns: cols, Unique: true, Primary: true}, nil
}

// sqliteIndexList 读取 PRAGMA index_list（seq/name/unique/origin/partial）。
// partial（部分索引）v1 忽略：其谓词不在基础元数据中，索引行按普通索引呈现。
func (s *SQLiteSchemaInspector) sqliteIndexList(ctx context.Context, wrappedTable string) ([]sqliteIndexEntry, error) {
	rows, err := s.dao.Query(ctx, "PRAGMA index_list("+wrappedTable+")")
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	var entries []sqliteIndexEntry
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			return nil, err
		}
		entries = append(entries, sqliteIndexEntry{name: name, unique: unique == 1, origin: origin})
	}
	return entries, rows.Err()
}

// sqliteIndexColumns 读取 PRAGMA index_info 的列清单，按 seqno 顺序返回。
// 表达式列的 name 为 NULL（cid 为负，实测 -2）：以 name 是否为空为权威判定，
// 不按 cid 的具体负值匹配，统一以 #expr 占位。
func (s *SQLiteSchemaInspector) sqliteIndexColumns(ctx context.Context, wrappedIndex string) ([]string, error) {
	rows, err := s.dao.Query(ctx, "PRAGMA index_info("+wrappedIndex+")")
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) {
		_ = rows.Close()
	}(rows)

	var cols []string
	for rows.Next() {
		var seqno, cid int
		var name sql.NullString
		if err := rows.Scan(&seqno, &cid, &name); err != nil {
			return nil, err
		}
		col := exprColumnPlaceholder
		if name.Valid {
			col = name.String
		}
		cols = append(cols, col)
	}
	return cols, rows.Err()
}

// Indexes 查询指定表的索引信息（主键、唯一、普通索引）。
// 两段式实现：主键行由 table_info 的 pk 序合成，其余索引走 index_list + 逐索引 index_info。
// 索引名经 WrapTable 同款包裹后拼接，防止注入。
// 注意：每个 PRAGMA 查询都在独立 helper 内关闭结果集，避免在结果集未关闭时发起下一个查询
// （连接池 MaxOpenConns 为 1 时嵌套查询会互相等待）。
func (s *SQLiteSchemaInspector) Indexes(ctx context.Context, table string) ([]IndexInfo, error) {
	wrappedTable := s.dao.grammar.WrapTable(table)

	primary, err := s.sqlitePrimaryIndex(ctx, wrappedTable)
	if err != nil {
		return nil, err
	}
	entries, err := s.sqliteIndexList(ctx, wrappedTable)
	if err != nil {
		return nil, err
	}

	var indexes []IndexInfo
	if primary != nil {
		indexes = append(indexes, *primary)
	}
	for _, entry := range entries {
		// origin='pk' 的自动索引：其信息已由合成的主键行覆盖
		if entry.origin == "pk" {
			continue
		}
		cols, err := s.sqliteIndexColumns(ctx, s.dao.grammar.WrapTable(entry.name))
		if err != nil {
			return nil, err
		}
		indexes = append(indexes, IndexInfo{Name: entry.name, Columns: cols, Unique: entry.unique})
	}
	return indexes, nil
}
