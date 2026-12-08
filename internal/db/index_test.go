package db

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/OL486/minidb/internal/sql"
)

// seedUsers 建一张 users 表并插入 n 行确定性伪随机数据
// （含 NULL、负数、重复值、浮点），返回插入的行数。
func seedUsers(t *testing.T, d *DB, n int) {
	t.Helper()
	mustExec(t, d, "CREATE TABLE users (id INT, name TEXT, age INT, score FLOAT, active BOOL)")
	rng := rand.New(rand.NewSource(99))
	names := []string{"Alice", "Bob", "Carol", "Dave", "Eve", "Frank", "Grace", "Heidi"}
	var b strings.Builder
	for i := 1; i <= n; i++ {
		if (i-1)%100 == 0 {
			if i > 1 {
				mustExec(t, d, b.String())
				b.Reset()
			}
			b.WriteString("INSERT INTO users VALUES ")
		} else {
			b.WriteString(", ")
		}
		age := fmt.Sprintf("%d", rng.Intn(90)-5)
		if rng.Intn(10) == 0 {
			age = "NULL"
		}
		score := fmt.Sprintf("%.2f", float64(rng.Intn(1000))/100)
		if rng.Intn(12) == 0 {
			score = "NULL"
		}
		active := "TRUE"
		if rng.Intn(2) == 0 {
			active = "FALSE"
		}
		fmt.Fprintf(&b, "(%d, '%s', %s, %s, %s)", i, names[rng.Intn(len(names))], age, score, active)
	}
	mustExec(t, d, b.String())
}

func queryAll(t *testing.T, d *DB, q string) [][]sql.Value {
	t.Helper()
	rows, _, err := d.Query(q)
	if err != nil {
		t.Fatalf("Query(%q) failed: %v", q, err)
	}
	return rows
}

func rowsEqual(a, b [][]sql.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			// 差分要严：Kind 一致且 Compare 为 0（-0.0 与 0.0
			// Compare 为 0、Kind 相同，视为相等）。
			if a[i][j].Kind != b[i][j].Kind || sql.Compare(a[i][j], b[i][j]) != 0 {
				return false
			}
		}
	}
	return true
}

// TestIndexDifferential 是 M4 的核心差分测试：同一份数据、同一批
// 查询，有索引与没索引的结果必须逐行一致（顺序也一致）。
// 索引只改变执行路径，不改变语义。
func TestIndexDifferential(t *testing.T) {
	plain := New()
	seedUsers(t, plain, 2000)
	indexed := New()
	seedUsers(t, indexed, 2000)
	mustExec(t, indexed, "CREATE INDEX idx_age ON users (age)")
	mustExec(t, indexed, "CREATE INDEX idx_name ON users (name)")
	mustExec(t, indexed, "CREATE INDEX idx_score ON users (score)")
	mustExec(t, indexed, "CREATE INDEX idx_active ON users (active)")

	queries := []string{
		"SELECT id, name FROM users WHERE age = 30",
		"SELECT id FROM users WHERE age = -3",
		"SELECT id FROM users WHERE 42 = age",
		"SELECT id, age FROM users WHERE age = 30 AND score > 5",
		"SELECT id FROM users WHERE age = 30 AND age < 40 AND name = 'Bob'",
		"SELECT id FROM users WHERE name = 'Alice'",
		"SELECT id FROM users WHERE name = 'Nobody'",
		"SELECT id FROM users WHERE score = 5.00",
		"SELECT id FROM users WHERE active = TRUE",
		"SELECT id FROM users WHERE active = FALSE AND age >= 0",
		"SELECT COUNT(*) FROM users WHERE age = 30",
		"SELECT COUNT(age), COUNT(*) FROM users WHERE name = 'Eve'",
		"SELECT id, age FROM users ORDER BY age",
		"SELECT id, age FROM users ORDER BY age LIMIT 17",
		"SELECT id, name FROM users ORDER BY name",
		"SELECT id, score FROM users ORDER BY score",
		"SELECT id, age FROM users WHERE age = 30 ORDER BY age",
		"SELECT id, age FROM users WHERE id > 100 ORDER BY age",
		"SELECT id, age FROM users ORDER BY age DESC",
		"SELECT id FROM users WHERE age IS NULL",
		"SELECT id FROM users WHERE age > 80 ORDER BY age",
		"SELECT id FROM users WHERE age = 30.0",
		"SELECT id FROM users WHERE score = 7",
		"SELECT id FROM users WHERE age = 'x'",
		"SELECT id FROM users WHERE name = 30",
	}
	for _, q := range queries {
		want := queryAll(t, plain, q)
		got := queryAll(t, indexed, q)
		if !rowsEqual(want, got) {
			t.Errorf("Query(%q): indexed returned %d rows, plain %d rows; first diff at %v vs %v",
				q, len(got), len(want), firstDiff(want, got), firstDiff(got, want))
		}
	}
	// 索引建好之后插入的行，差分仍然成立。
	for _, d := range []*DB{plain, indexed} {
		mustExec(t, d, "INSERT INTO users VALUES (2001, 'Zed', 30, 5.00, TRUE), (2002, 'Alice', NULL, NULL, FALSE)")
	}
	for _, q := range queries {
		want := queryAll(t, plain, q)
		got := queryAll(t, indexed, q)
		if !rowsEqual(want, got) {
			t.Errorf("after insert Query(%q): indexed %d rows, plain %d rows", q, len(got), len(want))
		}
	}
}

func firstDiff(a, b [][]sql.Value) string {
	for i := range a {
		if i >= len(b) {
			return fmt.Sprintf("row %d missing in other", i)
		}
		for j := range a[i] {
			if j >= len(b[i]) || sql.Compare(a[i][j], b[i][j]) != 0 || a[i][j].Kind != b[i][j].Kind {
				return fmt.Sprintf("row %d col %d = %v", i, j, a[i][j])
			}
		}
	}
	return "none"
}

// TestExplainAcceptance 是规划原文的 M4 验收：
// EXPLAIN SELECT * FROM t WHERE age = 30 输出含 IndexScan。
func TestExplainAcceptance(t *testing.T) {
	d := New()
	seedUsers(t, d, 10)
	plan, err := d.Explain("EXPLAIN SELECT * FROM users WHERE age = 30")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "SeqScan") {
		t.Errorf("plan before index = %q, want SeqScan", plan)
	}
	mustExec(t, d, "CREATE INDEX idx_age ON users (age)")
	plan, err = d.Explain("EXPLAIN SELECT * FROM users WHERE age = 30")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "IndexScan") {
		t.Errorf("plan = %q, want IndexScan (M4 acceptance)", plan)
	}
	// 无索引列的查询仍走 SeqScan 且结果正确。
	plan, err = d.Explain("SELECT * FROM users WHERE id = 3")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "SeqScan") {
		t.Errorf("plan = %q, want SeqScan for unindexed column", plan)
	}
	rows := queryAll(t, d, "SELECT name FROM users WHERE id = 3")
	if len(rows) != 1 {
		t.Errorf("unindexed point query returned %d rows, want 1", len(rows))
	}
}

func TestUniqueIndexAtomicity(t *testing.T) {
	d := New()
	mustExec(t, d, "CREATE TABLE t (id INT, email TEXT)")
	mustExec(t, d, "CREATE UNIQUE INDEX uq_email ON t (email)")
	mustExec(t, d, "INSERT INTO t VALUES (1, 'a@x'), (2, NULL), (3, NULL)")
	// 整批里第二行冲突：整批都不应写入。
	if _, err := d.Exec("INSERT INTO t VALUES (4, 'b@x'), (5, 'a@x')"); err == nil {
		t.Fatal("conflicting batch accepted")
	}
	if got := mustCount(t, d, "t"); got != 3 {
		t.Errorf("COUNT after rejected batch = %d, want 3 (atomic)", got)
	}
	// 批内重复同样整批拒绝。
	if _, err := d.Exec("INSERT INTO t VALUES (4, 'b@x'), (5, 'b@x')"); err == nil {
		t.Fatal("intra-batch duplicate accepted")
	}
	if got := mustCount(t, d, "t"); got != 3 {
		t.Errorf("COUNT after intra-batch rejection = %d, want 3", got)
	}
	// 已有重复数据时建唯一索引失败，表数据不受影响。
	d2 := New()
	mustExec(t, d2, "CREATE TABLE t (id INT, email TEXT)")
	mustExec(t, d2, "INSERT INTO t VALUES (1, 'a@x'), (2, 'a@x')")
	if _, err := d2.Exec("CREATE UNIQUE INDEX uq ON t (email)"); err == nil {
		t.Fatal("unique index over duplicates accepted")
	}
	if got := mustCount(t, d2, "t"); got != 2 {
		t.Errorf("COUNT = %d, want 2", got)
	}
	if _, ok := d2.Indexes("t"); !ok {
		t.Error("Indexes(t) should report ok")
	}
	if idxs, _ := d2.Indexes("t"); len(idxs) != 0 {
		t.Errorf("failed index left behind: %v", idxs)
	}
}

func TestDropIndexFallsBackToSeqScan(t *testing.T) {
	d := New()
	seedUsers(t, d, 100)
	mustExec(t, d, "CREATE INDEX idx_age ON users (age)")
	plan, _ := d.Explain("SELECT id FROM users WHERE age = 30")
	if !strings.Contains(plan, "IndexScan") {
		t.Fatalf("plan = %q, want IndexScan", plan)
	}
	mustExec(t, d, "DROP INDEX idx_age")
	plan, _ = d.Explain("SELECT id FROM users WHERE age = 30")
	if !strings.Contains(plan, "SeqScan") {
		t.Errorf("plan after drop = %q, want SeqScan", plan)
	}
	if _, err := d.Exec("DROP INDEX idx_age"); err == nil {
		t.Error("dropping missing index accepted")
	}
}

func TestIndexPersistenceEndToEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m4.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedUsers(t, d, 500)
	mustExec(t, d, "CREATE INDEX idx_age ON users (age)")
	mustExec(t, d, "CREATE UNIQUE INDEX uq_id ON users (id)")
	before := queryAll(t, d, "SELECT id FROM users WHERE age = 30")
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	plan, err := d2.Explain("SELECT id FROM users WHERE age = 30")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "IndexScan") {
		t.Errorf("plan after reopen = %q, want IndexScan", plan)
	}
	after := queryAll(t, d2, "SELECT id FROM users WHERE age = 30")
	if !rowsEqual(before, after) {
		t.Errorf("index query changed across reopen: %d vs %d rows", len(before), len(after))
	}
	idxs, ok := d2.Indexes("users")
	if !ok || len(idxs) != 2 {
		t.Errorf("Indexes after reopen = %v, %v; want 2", idxs, ok)
	}
}

// TestIndexPointQueryLatency100k 是规划原文的 M4 验收：
// 10 万行点查 P50 延迟 < 1ms（本机实测写进 docs/00-design.md）。
func TestIndexPointQueryLatency100k(t *testing.T) {
	path := filepath.Join(t.TempDir(), "perf.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	mustExec(t, d, "CREATE TABLE big (id INT, payload TEXT)")
	const n = 100000
	var b strings.Builder
	for i := 1; i <= n; i++ {
		if (i-1)%500 == 0 {
			if i > 1 {
				mustExec(t, d, b.String())
				b.Reset()
			}
			b.WriteString("INSERT INTO big VALUES ")
		} else {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "(%d, 'payload-%d')", i, i)
	}
	mustExec(t, d, b.String())
	mustExec(t, d, "CREATE INDEX idx_id ON big (id)")
	if got := mustCount(t, d, "big"); got != n {
		t.Fatalf("COUNT = %d, want %d", got, n)
	}
	// 预热 pager 缓存后测 200 次点查的 P50。
	rng := rand.New(rand.NewSource(1))
	point := func() time.Duration {
		id := rng.Intn(n) + 1
		start := time.Now()
		rows, _, err := d.Query(fmt.Sprintf("SELECT payload FROM big WHERE id = %d", id))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("point query failed: %v", err)
		}
		if len(rows) != 1 || rows[0][0].Str != fmt.Sprintf("payload-%d", id) {
			t.Fatalf("point query id=%d returned %v", id, rows)
		}
		return elapsed
	}
	for i := 0; i < 20; i++ {
		point()
	}
	const samples = 200
	durs := make([]time.Duration, samples)
	for i := range durs {
		durs[i] = point()
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p50 := durs[samples/2]
	t.Logf("100k-row indexed point query P50 = %v (P95 = %v)", p50, durs[samples*95/100])
	if p50 >= time.Millisecond {
		t.Errorf("P50 = %v, want < 1ms (M4 acceptance)", p50)
	}
}
