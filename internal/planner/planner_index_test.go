package planner

import (
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/storage"
)

func mustIndexedStore(t *testing.T) *storage.Store {
	t.Helper()
	s := mustStore(t)
	if err := s.CreateIndex("idx_age", "users", "age", false); err != nil {
		t.Fatal(err)
	}
	return s
}

func explain(t *testing.T, s *storage.Store, q string) string {
	t.Helper()
	node, _, err := Plan(mustParse(t, q), s)
	if err != nil {
		t.Fatalf("Plan(%q) failed: %v", q, err)
	}
	return Explain(node)
}

func TestPlanIndexEqualityPushdown(t *testing.T) {
	s := mustIndexedStore(t)
	plan := explain(t, s, "SELECT name FROM users WHERE age = 30")
	if !strings.Contains(plan, "IndexScan(table=users, index=idx_age, key=30)") {
		t.Errorf("plan = %q, want IndexScan on idx_age", plan)
	}
	if strings.Contains(plan, "Filter") {
		t.Errorf("plan = %q, consumed conjunct should leave no Filter", plan)
	}
	if strings.Contains(plan, "SeqScan") {
		t.Errorf("plan = %q, should not SeqScan", plan)
	}
}

func TestPlanIndexPushdownKeepsResidualFilter(t *testing.T) {
	s := mustIndexedStore(t)
	plan := explain(t, s, "SELECT name FROM users WHERE age = 30 AND id > 1")
	if !strings.Contains(plan, "IndexScan") {
		t.Fatalf("plan = %q, want IndexScan", plan)
	}
	if !strings.Contains(plan, "Filter((id > 1))") {
		t.Errorf("plan = %q, want residual Filter((id > 1))", plan)
	}
	if strings.Contains(plan, "age = 30") {
		t.Errorf("plan = %q, consumed conjunct should be gone from Filter", plan)
	}
}

func TestPlanIndexLiteralOnLeftAndNegative(t *testing.T) {
	s := mustIndexedStore(t)
	plan := explain(t, s, "SELECT name FROM users WHERE 30 = age")
	if !strings.Contains(plan, "IndexScan") || !strings.Contains(plan, "key=30") {
		t.Errorf("plan = %q, want IndexScan key=30", plan)
	}
	plan = explain(t, s, "SELECT name FROM users WHERE age = -5")
	if !strings.Contains(plan, "IndexScan") || !strings.Contains(plan, "key=-5") {
		t.Errorf("plan = %q, want IndexScan key=-5", plan)
	}
}

func TestPlanNoPushdownCases(t *testing.T) {
	s := mustIndexedStore(t)
	cases := map[string]string{
		// 非等值比较不下推（M4 只做等值）。
		"SELECT name FROM users WHERE age > 30": "SeqScan",
		// OR 内部的等值不是顶层合取，不下推。
		"SELECT name FROM users WHERE age = 30 OR id = 1": "SeqScan",
		// 没有索引的列不下推。
		"SELECT name FROM users WHERE id = 1": "SeqScan",
		// = NULL 不下推。
		"SELECT name FROM users WHERE age = NULL": "SeqScan",
		// 右边不是字面量不下推。
		"SELECT name FROM users WHERE age = id":      "SeqScan",
		"SELECT name FROM users WHERE age = 20 + 10": "SeqScan",
		// != 不下推。
		"SELECT name FROM users WHERE age != 30": "SeqScan",
	}
	for q, want := range cases {
		plan := explain(t, s, q)
		if !strings.Contains(plan, want) || strings.Contains(plan, "IndexScan") {
			t.Errorf("Plan(%q) = %q, want %s without IndexScan", q, plan, want)
		}
	}
}

func TestPlanOrderByUsesIndex(t *testing.T) {
	s := mustIndexedStore(t)
	plan := explain(t, s, "SELECT name FROM users ORDER BY age")
	if !strings.Contains(plan, "IndexOrderedScan(table=users, index=idx_age)") {
		t.Errorf("plan = %q, want IndexOrderedScan", plan)
	}
	if strings.Contains(plan, "Sort") {
		t.Errorf("plan = %q, index order should skip Sort", plan)
	}
	// DESC 仍走 Sort（M4 不做逆序索引扫描）。
	plan = explain(t, s, "SELECT name FROM users ORDER BY age DESC")
	if !strings.Contains(plan, "Sort(age DESC)") || strings.Contains(plan, "IndexOrderedScan") {
		t.Errorf("plan = %q, want Sort for DESC", plan)
	}
	// 多键 ORDER BY 仍走 Sort。
	plan = explain(t, s, "SELECT name FROM users ORDER BY age, id")
	if !strings.Contains(plan, "Sort") {
		t.Errorf("plan = %q, want Sort for multi-key", plan)
	}
	// 无索引列的 ORDER BY 仍走 Sort。
	plan = explain(t, s, "SELECT name FROM users ORDER BY id")
	if !strings.Contains(plan, "Sort(id)") {
		t.Errorf("plan = %q, want Sort(id)", plan)
	}
}

func TestPlanEqualityPlusOrderBySameColumn(t *testing.T) {
	s := mustIndexedStore(t)
	// 等值扫描 + 同列 ASC 排序：输出天然有序，省 Sort。
	plan := explain(t, s, "SELECT name FROM users WHERE age = 30 ORDER BY age")
	if !strings.Contains(plan, "IndexScan") || strings.Contains(plan, "Sort") {
		t.Errorf("plan = %q, want IndexScan without Sort", plan)
	}
	// 等值扫描 + 异列排序：保留 Sort。
	plan = explain(t, s, "SELECT name FROM users WHERE age = 30 ORDER BY id")
	if !strings.Contains(plan, "IndexScan") || !strings.Contains(plan, "Sort(id)") {
		t.Errorf("plan = %q, want IndexScan with Sort(id)", plan)
	}
	// 有序扫描 + Filter：Filter 不破坏顺序，仍省 Sort。
	plan = explain(t, s, "SELECT name FROM users WHERE id > 1 ORDER BY age")
	if !strings.Contains(plan, "IndexOrderedScan") || strings.Contains(plan, "Sort") {
		t.Errorf("plan = %q, want IndexOrderedScan without Sort", plan)
	}
}

func TestPlanCountOverIndex(t *testing.T) {
	s := mustIndexedStore(t)
	plan := explain(t, s, "SELECT COUNT(*) FROM users WHERE age = 30")
	if !strings.Contains(plan, "IndexScan") || !strings.Contains(plan, "COUNT(*)") {
		t.Errorf("plan = %q, want IndexScan feeding COUNT", plan)
	}
}

func TestPlanStringKeyExplain(t *testing.T) {
	s := mustStore(t)
	if err := s.CreateIndex("idx_name", "users", "name", true); err != nil {
		t.Fatal(err)
	}
	plan := explain(t, s, "SELECT id FROM users WHERE name = 'O''Brien'")
	if !strings.Contains(plan, "key='O''Brien'") {
		t.Errorf("plan = %q, want quoted string key", plan)
	}
}
