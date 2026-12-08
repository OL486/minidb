package db

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustExec(t *testing.T, d *DB, sql string) {
	t.Helper()
	if _, err := d.Exec(sql); err != nil {
		t.Fatalf("Exec(%q) failed: %v", sql, err)
	}
}

func mustCount(t *testing.T, d *DB, table string) int64 {
	t.Helper()
	rows, _, err := d.Query(fmt.Sprintf("SELECT COUNT(*) FROM %s", table))
	if err != nil {
		t.Fatalf("COUNT query failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("COUNT returned %d rows, want 1", len(rows))
	}
	return rows[0][0].Int
}

func TestPersistenceReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "persist.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, d, "CREATE TABLE users (id INT, name TEXT, age INT)")
	mustExec(t, d, "INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25), (3, 'Carol', NULL)")
	mustExec(t, d, "CREATE TABLE empty_t (x INT)")
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer d2.Close()
	if got := mustCount(t, d2, "users"); got != 3 {
		t.Errorf("COUNT after reopen = %d, want 3", got)
	}
	rows, cols, err := d2.Query("SELECT name FROM users WHERE id = 2")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0].Str != "Bob" {
		t.Errorf("point query after reopen = %v (cols %v), want [[Bob]]", rows, cols)
	}
	if tables := d2.Tables(); len(tables) != 2 {
		t.Errorf("Tables() after reopen = %v, want 2 tables", tables)
	}
	if cols, ok := d2.Schema("users"); !ok || len(cols) != 3 || cols[1].Name != "name" {
		t.Errorf("Schema after reopen = %v, %v", cols, ok)
	}
	// 重开后继续插入：行号不能与已有行冲突（nextID 已落盘恢复）。
	mustExec(t, d2, "INSERT INTO users VALUES (4, 'Dave', 40)")
	if got := mustCount(t, d2, "users"); got != 4 {
		t.Errorf("COUNT after post-reopen insert = %d, want 4", got)
	}
	rows, _, err = d2.Query("SELECT id FROM users ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range rows {
		if r[0].Int != int64(i+1) {
			t.Errorf("row %d id = %d, want %d", i, r[0].Int, i+1)
		}
	}
}

func TestPersistenceSecondReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "twice.db")
	for round := 0; round < 3; round++ {
		d, err := Open(path)
		if err != nil {
			t.Fatalf("round %d Open failed: %v", round, err)
		}
		if round == 0 {
			mustExec(t, d, "CREATE TABLE t (id INT, v TEXT)")
		}
		mustExec(t, d, fmt.Sprintf("INSERT INTO t VALUES (%d, 'round-%d')", round, round))
		if got := mustCount(t, d, "t"); got != int64(round+1) {
			t.Errorf("round %d COUNT = %d, want %d", round, got, round+1)
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPersistence100k 是 M2 验收测试：插入 10 万行，退出重进后
// COUNT(*) 仍为 100000，且 id=50000 的行可正确查出，
// 数据库只有一个 .db 主文件（M2 还没有 WAL）。
func TestPersistence100k(t *testing.T) {
	if testing.Short() {
		t.Skip("100k acceptance test skipped in -short mode")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "big.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, d, "CREATE TABLE big (id INT, name TEXT, score FLOAT)")
	const total = 100000
	const batch = 1000
	for start := 1; start <= total; start += batch {
		var sb strings.Builder
		sb.WriteString("INSERT INTO big VALUES ")
		for i := start; i < start+batch; i++ {
			if i > start {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "(%d, 'user-%d', %d.5)", i, i, i%100)
		}
		mustExec(t, d, sb.String())
	}
	if got := mustCount(t, d, "big"); got != total {
		t.Fatalf("COUNT before close = %d, want %d", got, total)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// M3：主文件 + WAL 文件两个文件；Close 做过 checkpoint，
	// WAL 应为空（数据已全部回写主文件）。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]int64, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		names[e.Name()] = info.Size()
	}
	if len(names) != 2 {
		t.Errorf("db dir entries = %v, want big.db + big.db.wal", entries)
	}
	if sz, ok := names["big.db.wal"]; !ok || sz != 0 {
		t.Errorf("big.db.wal size = %d (present=%v), want 0 after Close checkpoint", sz, ok)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer d2.Close()
	if got := mustCount(t, d2, "big"); got != total {
		t.Errorf("COUNT after reopen = %d, want %d", got, total)
	}
	rows, _, err := d2.Query("SELECT id, name FROM big WHERE id = 50000")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0].Int != 50000 || rows[0][1].Str != "user-50000" {
		t.Errorf("point query id=50000 = %v, want [[50000 user-50000]]", rows)
	}
	rows, _, err = d2.Query("SELECT name FROM big WHERE id = 100000")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0].Str != "user-100000" {
		t.Errorf("point query id=100000 = %v, want [[user-100000]]", rows)
	}
}

func TestOpenRejectsForeignFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope.db")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 8192)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Error("Open on foreign file should fail")
	}
}
