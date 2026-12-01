package zcdb

import (
	"errors"
	"testing"
)

// TestBuilder_CompileEntriesCyclicGuard 验证各编译入口（ToDelete/ToDeleteJoin/ToCount/
// ToExists/ToAggregate/ToIncrement/ToDecrement/ToInsertOrIgnoreUsing）的 validateAcyclic 错误分支：
// 自引用子查询在这些入口同样返回 ErrCyclicQuery 而非递归崩溃。
func TestBuilder_CompileEntriesCyclicGuard(t *testing.T) {
	g := NewMySQLGrammar()

	t.Run("ToDelete", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.JoinSub(b, "x", nil)
		if _, _, err := b.ToDelete(); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToDeleteJoin", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.JoinSub(b, "x", nil)
		if _, _, err := b.ToDeleteJoin(); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToCount", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.TableSub(b, "x")
		if _, _, err := b.ToCount(); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToExists", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.TableSub(b, "x")
		if _, _, err := b.ToExists(); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToAggregate", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.TableSub(b, "x")
		if _, _, err := b.ToAggregate("MAX", "id"); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToIncrement", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.JoinSub(b, "x", nil)
		if _, _, err := b.ToIncrement([]string{"age"}, []any{1}); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToDecrement", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("users")
		b.JoinSub(b, "x", nil)
		if _, _, err := b.ToDecrement([]string{"age"}, []any{1}); !errors.Is(err, ErrCyclicQuery) {
			t.Fatalf("expected ErrCyclicQuery, got %v", err)
		}
	})
	t.Run("ToInsertOrIgnoreUsing_empty_sub", func(t *testing.T) {
		b := newTestBuilder(g, nil).Table("dst")
		_, _, err := b.ToInsertOrIgnoreUsing([]string{"a"}, func(sub *Builder) {})
		if !errors.Is(err, ErrEmptyTable) {
			t.Fatalf("expected ErrEmptyTable, got %v", err)
		}
	})
}

// TestBuilder_CompileEntryCyclicMatrix 锁定 DOC-19 的入口矩阵：环检测只覆盖「编译自身子查询图」
// 的入口，不是所有 ToXxx。同一个自引用 SelectSub 下，读/写编译入口报 ErrCyclicQuery，
// 而 ToInsert/ToInsertOrIgnore/ToUpsert/ToTruncate 不编译自身子查询图，必须照常成功。
func TestBuilder_CompileEntryCyclicMatrix(t *testing.T) {
	g := NewMySQLGrammar()
	data := struct {
		Name string `db:"name"`
	}{Name: "x"}

	cases := []struct {
		name       string
		call       func(*Builder) error
		wantCyclic bool
	}{
		{"ToSelect", func(b *Builder) error { _, _, err := b.ToSelect(); return err }, true},
		{"ToUpdate", func(b *Builder) error { _, _, err := b.ToUpdate(data); return err }, true},
		{"ToDelete", func(b *Builder) error { _, _, err := b.ToDelete(); return err }, true},
		{"ToCount", func(b *Builder) error { _, _, err := b.ToCount(); return err }, true},
		{"ToExists", func(b *Builder) error { _, _, err := b.ToExists(); return err }, true},
		{"ToAggregate", func(b *Builder) error { _, _, err := b.ToAggregate("MAX", "id"); return err }, true},
		{"ToIncrement", func(b *Builder) error { _, _, err := b.ToIncrement([]string{"age"}, []any{1}); return err }, true},
		{"ToDecrement", func(b *Builder) error { _, _, err := b.ToDecrement([]string{"age"}, []any{1}); return err }, true},
		{"ToInsert", func(b *Builder) error { _, _, err := b.ToInsert(data); return err }, false},
		{"ToInsertOrIgnore", func(b *Builder) error { _, _, err := b.ToInsertOrIgnore(data); return err }, false},
		{"ToUpsert", func(b *Builder) error { _, _, err := b.ToUpsert(data, []string{"name"}, nil); return err }, false},
		{"ToTruncate", func(b *Builder) error { _, err := b.ToTruncate(); return err }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newTestBuilder(g, nil).Table("users")
			b.SelectSub(b, "self_ref")
			err := c.call(b)
			if c.wantCyclic {
				if !errors.Is(err, ErrCyclicQuery) {
					t.Fatalf("expected ErrCyclicQuery, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("该入口不做环检测，应编译成功，实际 %v", err)
			}
		})
	}
}
