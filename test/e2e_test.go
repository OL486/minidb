// Package test 是 minidb 的端到端测试：用公开的 db API
// 跑 examples/ 下的示例 SQL，断言每条查询的结果。
package test

import (
	"os"
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/db"
	"github.com/OL486/minidb/internal/sql"
)

// TestBasicSQL 跑 examples/basic.sql，断言 5 条查询的结果。
func TestBasicSQL(t *testing.T) {
	data, err := os.ReadFile("../examples/basic.sql")
	if err != nil {
		t.Fatalf("read examples/basic.sql: %v", err)
	}
	d := db.New()
	var selects [][][]sql.Value
	for _, stmt := range sql.SplitStatements(string(data)) {
		trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(stmt), ";"))
		if trimmed == "" {
			continue
		}
		if sql.IsSelect(trimmed) {
			rows, _, err := d.Query(trimmed)
			if err != nil {
				t.Fatalf("Query(%q) failed: %v", trimmed, err)
			}
			selects = append(selects, rows)
			continue
		}
		if _, err := d.Exec(trimmed); err != nil {
			t.Fatalf("Exec(%q) failed: %v", trimmed, err)
		}
	}
	if len(selects) != 5 {
		t.Fatalf("got %d SELECT results, want 5", len(selects))
	}
	want := [][][]sql.Value{
		{
			{sql.IntVal(1), sql.StrVal("Alice"), sql.IntVal(30)},
			{sql.IntVal(2), sql.StrVal("Bob"), sql.IntVal(25)},
			{sql.IntVal(3), sql.StrVal("Carol"), sql.Null()},
			{sql.IntVal(4), sql.StrVal("Dave"), sql.IntVal(40)},
		},
		{
			{sql.StrVal("Dave"), sql.IntVal(40)},
			{sql.StrVal("Alice"), sql.IntVal(30)},
		},
		{{sql.IntVal(4)}},
		{{sql.IntVal(3)}},
		{{sql.StrVal("Carol")}},
	}
	for i := range want {
		if len(selects[i]) != len(want[i]) {
			t.Fatalf("query %d: got %d rows, want %d", i, len(selects[i]), len(want[i]))
		}
		for j := range want[i] {
			for k := range want[i][j] {
				if sql.Compare(selects[i][j][k], want[i][j][k]) != 0 {
					t.Errorf("query %d row %d col %d: got %v, want %v",
						i, j, k, selects[i][j][k], want[i][j][k])
				}
			}
		}
	}
}

// TestIndexSQL 跑 examples/index.sql（M4）：断言 EXPLAIN 输出走
// IndexScan / IndexOrderedScan，且索引路径的查询结果正确。
func TestIndexSQL(t *testing.T) {
	data, err := os.ReadFile("../examples/index.sql")
	if err != nil {
		t.Fatalf("read examples/index.sql: %v", err)
	}
	d := db.New()
	var plans []string
	var selects [][][]sql.Value
	for _, stmt := range sql.SplitStatements(string(data)) {
		trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(stmt), ";"))
		if trimmed == "" {
			continue
		}
		switch {
		case sql.IsExplain(trimmed):
			plan, err := d.Explain(trimmed)
			if err != nil {
				t.Fatalf("Explain(%q) failed: %v", trimmed, err)
			}
			plans = append(plans, plan)
		case sql.IsSelect(trimmed):
			rows, _, err := d.Query(trimmed)
			if err != nil {
				t.Fatalf("Query(%q) failed: %v", trimmed, err)
			}
			selects = append(selects, rows)
		default:
			if _, err := d.Exec(trimmed); err != nil {
				t.Fatalf("Exec(%q) failed: %v", trimmed, err)
			}
		}
	}
	if len(plans) != 3 {
		t.Fatalf("got %d EXPLAIN plans, want 3: %v", len(plans), plans)
	}
	if !strings.Contains(plans[0], "IndexScan(table=users, index=idx_age, key=30)") {
		t.Errorf("plan[0] = %q, want IndexScan on idx_age", plans[0])
	}
	if !strings.Contains(plans[1], "IndexOrderedScan(table=users, index=idx_age)") {
		t.Errorf("plan[1] = %q, want IndexOrderedScan", plans[1])
	}
	if !strings.Contains(plans[2], "SeqScan") {
		t.Errorf("plan[2] = %q, want SeqScan for unindexed column", plans[2])
	}
	want := [][][]sql.Value{
		{{sql.StrVal("Alice")}, {sql.StrVal("Dave")}},
		{
			{sql.StrVal("Carol"), sql.Null()},
			{sql.StrVal("Bob"), sql.IntVal(25)},
			{sql.StrVal("Alice"), sql.IntVal(30)},
			{sql.StrVal("Dave"), sql.IntVal(30)},
		},
		{{sql.IntVal(2)}},
	}
	if len(selects) != len(want) {
		t.Fatalf("got %d SELECT results, want %d", len(selects), len(want))
	}
	for i := range want {
		if len(selects[i]) != len(want[i]) {
			t.Fatalf("query %d: got %d rows, want %d", i, len(selects[i]), len(want[i]))
		}
		for j := range want[i] {
			for k := range want[i][j] {
				if sql.Compare(selects[i][j][k], want[i][j][k]) != 0 {
					t.Errorf("query %d row %d col %d: got %v, want %v", i, j, k, selects[i][j][k], want[i][j][k])
				}
			}
		}
	}
}

// TestJoinSQL 跑 examples/join.sql（M5）：断言连接结果、
// EXPLAIN 的下推形状与连接上计数。
func TestJoinSQL(t *testing.T) {
	data, err := os.ReadFile("../examples/join.sql")
	if err != nil {
		t.Fatalf("read examples/join.sql: %v", err)
	}
	d := db.New()
	var plans []string
	var selects [][][]sql.Value
	for _, stmt := range sql.SplitStatements(string(data)) {
		trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(stmt), ";"))
		if trimmed == "" {
			continue
		}
		switch {
		case sql.IsExplain(trimmed):
			plan, err := d.Explain(trimmed)
			if err != nil {
				t.Fatalf("Explain(%q) failed: %v", trimmed, err)
			}
			plans = append(plans, plan)
		case sql.IsSelect(trimmed):
			rows, _, err := d.Query(trimmed)
			if err != nil {
				t.Fatalf("Query(%q) failed: %v", trimmed, err)
			}
			selects = append(selects, rows)
		default:
			if _, err := d.Exec(trimmed); err != nil {
				t.Fatalf("Exec(%q) failed: %v", trimmed, err)
			}
		}
	}
	if len(plans) != 1 || !strings.Contains(plans[0], "Filter((users.age > 20)) -> HashJoin(") {
		t.Fatalf("plans = %v, want WHERE pushed below HashJoin", plans)
	}
	want := [][][]sql.Value{
		{
			{sql.StrVal("Alice"), sql.FloatVal(9.5)},
			{sql.StrVal("Carol"), sql.FloatVal(7)},
			{sql.StrVal("Alice"), sql.FloatVal(2.25)},
		},
		{
			{sql.StrVal("Alice"), sql.IntVal(10)},
			{sql.StrVal("Alice"), sql.IntVal(11)},
		},
		{{sql.IntVal(3), sql.IntVal(2)}},
		{
			{sql.IntVal(10), sql.IntVal(1), sql.FloatVal(9.5)},
			{sql.IntVal(11), sql.IntVal(1), sql.FloatVal(2.25)},
			{sql.IntVal(12), sql.IntVal(3), sql.FloatVal(7)},
		},
	}
	if len(selects) != len(want) {
		t.Fatalf("got %d SELECT results, want %d", len(selects), len(want))
	}
	for i := range want {
		if len(selects[i]) != len(want[i]) {
			t.Fatalf("query %d: got %d rows, want %d", i, len(selects[i]), len(want[i]))
		}
		for j := range want[i] {
			for k := range want[i][j] {
				if sql.Compare(selects[i][j][k], want[i][j][k]) != 0 {
					t.Errorf("query %d row %d col %d: got %v, want %v", i, j, k, selects[i][j][k], want[i][j][k])
				}
			}
		}
	}
}
