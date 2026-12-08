// 性能基准（M5）：落盘数据库上的插入吞吐、点查、范围扫描
// 与连接。跑法：make bench（或 go test -bench . ./test/）。
// SQLite 对照数字用 scripts/bench_sqlite.py 在同一台机器上测，
// 结果写进 README——差距在一个数量级以内即合格（规划原文）。
package test

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/db"
)

// benchDB 打开一个落盘数据库并建 bench 表：id 顺序、
// grp 分组（点查/范围用）、payload 文本。
func benchDB(b *testing.B, rows int, withIndex bool) *db.DB {
	b.Helper()
	d, err := db.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { d.Close() })
	if _, err := d.Exec("CREATE TABLE bench (id INT, grp INT, payload TEXT)"); err != nil {
		b.Fatalf("create: %v", err)
	}
	insertBenchRows(b, d, 1, rows)
	if withIndex {
		if _, err := d.Exec("CREATE INDEX idx_bench_id ON bench (id)"); err != nil {
			b.Fatalf("create index: %v", err)
		}
		if _, err := d.Exec("CREATE INDEX idx_bench_grp ON bench (grp)"); err != nil {
			b.Fatalf("create index: %v", err)
		}
	}
	return d
}

// insertBenchRows 以每批 100 行的多行 INSERT 插入 id 从 from 开始的 count 行。
func insertBenchRows(b *testing.B, d *db.DB, from, count int) {
	b.Helper()
	const batch = 100
	for start := from; start < from+count; start += batch {
		end := start + batch
		if end > from+count {
			end = from + count
		}
		var sb strings.Builder
		sb.WriteString("INSERT INTO bench VALUES ")
		for i := start; i < end; i++ {
			if i > start {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "(%d, %d, 'payload-%d')", i, i%100, i)
		}
		if _, err := d.Exec(sb.String()); err != nil {
			b.Fatalf("insert at %d: %v", start, err)
		}
	}
}

// BenchmarkInsertBatch 测顺序插入吞吐：每轮插 100 行（一批一个
// 提交，含 WAL fsync）。rows/s = 100 / (ns/op) × 1e9。
func BenchmarkInsertBatch(b *testing.B) {
	d, err := db.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer d.Close()
	if _, err := d.Exec("CREATE TABLE bench (id INT, grp INT, payload TEXT)"); err != nil {
		b.Fatalf("create: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		insertBenchRows(b, d, i*100+1, 100)
	}
	b.ReportMetric(float64(b.N*100)/b.Elapsed().Seconds(), "rows/s")
}

// BenchmarkPointLookupIndex 测索引点查：10 万行表上随机 id 等值查。
func BenchmarkPointLookupIndex(b *testing.B) {
	d := benchDB(b, 100000, true)
	rng := rand.New(rand.NewSource(1))
	ids := make([]int, 10000)
	for i := range ids {
		ids[i] = rng.Intn(100000) + 1
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, _, err := d.Query(fmt.Sprintf("SELECT payload FROM bench WHERE id = %d", ids[i%len(ids)]))
		if err != nil {
			b.Fatalf("query: %v", err)
		}
		if len(rows) != 1 {
			b.Fatalf("got %d rows, want 1", len(rows))
		}
	}
}

// BenchmarkPointLookupSeq 是无索引点查对照（全表扫描）。
func BenchmarkPointLookupSeq(b *testing.B) {
	d := benchDB(b, 100000, false)
	rng := rand.New(rand.NewSource(1))
	ids := make([]int, 10000)
	for i := range ids {
		ids[i] = rng.Intn(100000) + 1
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, _, err := d.Query(fmt.Sprintf("SELECT payload FROM bench WHERE id = %d", ids[i%len(ids)]))
		if err != nil {
			b.Fatalf("query: %v", err)
		}
		if len(rows) != 1 {
			b.Fatalf("got %d rows, want 1", len(rows))
		}
	}
}

// BenchmarkRangeScan 测范围扫描：grp 在 [10, 20) 的行
// （10 万行里约 1 万行），带 ORDER BY id。
func BenchmarkRangeScan(b *testing.B) {
	d := benchDB(b, 100000, true)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, _, err := d.Query("SELECT id, payload FROM bench WHERE grp >= 10 AND grp < 20 ORDER BY id")
		if err != nil {
			b.Fatalf("query: %v", err)
		}
		if len(rows) != 10000 {
			b.Fatalf("got %d rows, want 10000", len(rows))
		}
	}
}

// BenchmarkJoin 测等值连接：users 1000 行 × orders 10000 行，
// 嵌套循环约 1000 万次 ON 求值。
func BenchmarkJoin(b *testing.B) {
	d, err := db.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer d.Close()
	if _, err := d.Exec("CREATE TABLE users (id INT, name TEXT)"); err != nil {
		b.Fatalf("create users: %v", err)
	}
	if _, err := d.Exec("CREATE TABLE orders (id INT, user_id INT, amount FLOAT)"); err != nil {
		b.Fatalf("create orders: %v", err)
	}
	for start := 1; start <= 1000; start += 100 {
		var sb strings.Builder
		sb.WriteString("INSERT INTO users VALUES ")
		for i := start; i < start+100; i++ {
			if i > start {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "(%d, 'user-%d')", i, i)
		}
		if _, err := d.Exec(sb.String()); err != nil {
			b.Fatalf("insert users: %v", err)
		}
	}
	for start := 1; start <= 10000; start += 100 {
		var sb strings.Builder
		sb.WriteString("INSERT INTO orders VALUES ")
		for i := start; i < start+100; i++ {
			if i > start {
				sb.WriteString(", ")
			}
			fmt.Fprintf(&sb, "(%d, %d, 1.5)", i, (i%1000)+1)
		}
		if _, err := d.Exec(sb.String()); err != nil {
			b.Fatalf("insert orders: %v", err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rows, _, err := d.Query("SELECT COUNT(*) FROM users JOIN orders ON users.id = orders.user_id")
		if err != nil {
			b.Fatalf("query: %v", err)
		}
		if len(rows) != 1 || rows[0][0].Int != 10000 {
			b.Fatalf("join count = %v, want 10000", rows)
		}
	}
}
