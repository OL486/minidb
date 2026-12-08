package db

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/sql"
)

// joinFixture 建 users/orders 两表并插入固定数据：
// users 有 NULL age，orders 有悬空 user_id（99）与 NULL user_id。
func joinFixture(t *testing.T) *DB {
	t.Helper()
	d := New()
	mustExec(t, d, "CREATE TABLE users (id INT, name TEXT, age INT)")
	mustExec(t, d, "CREATE TABLE orders (id INT, user_id INT, amount FLOAT)")
	mustExec(t, d, "INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25), (3, 'Carol', NULL)")
	mustExec(t, d, "INSERT INTO orders VALUES (10, 1, 9.5), (11, 1, 2.25), (12, 3, 7.0), (13, 99, 1.5), (14, NULL, 3.0)")
	return d
}

// rowsText 把结果行渲染成可比较的字符串（多重集比较时排序）。
func rowsText(rows [][]sql.Value) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		parts := make([]string, len(r))
		for j, v := range r {
			parts[j] = v.String()
		}
		out[i] = strings.Join(parts, "|")
	}
	return out
}

func wantRows(t *testing.T, d *DB, query string, want []string) {
	t.Helper()
	rows, _, err := d.Query(query)
	if err != nil {
		t.Fatalf("Query(%q) failed: %v", query, err)
	}
	got := rowsText(rows)
	sort.Strings(got)
	sortedWant := append([]string{}, want...)
	sort.Strings(sortedWant)
	if fmt.Sprint(got) != fmt.Sprint(sortedWant) {
		t.Errorf("Query(%q)\n got %v\nwant %v", query, got, sortedWant)
	}
}

func wantOrderedRows(t *testing.T, d *DB, query string, want []string) {
	t.Helper()
	rows, _, err := d.Query(query)
	if err != nil {
		t.Fatalf("Query(%q) failed: %v", query, err)
	}
	got := rowsText(rows)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("Query(%q)\n got %v\nwant %v", query, got, want)
	}
}

func TestJoinEquiJoin(t *testing.T) {
	d := joinFixture(t)
	// 等值连接：Bob 无订单被丢弃，悬空与 NULL user_id 不匹配任何行。
	wantRows(t, d,
		"SELECT users.name, orders.amount FROM users JOIN orders ON users.id = orders.user_id",
		[]string{"Alice|9.5", "Alice|2.25", "Carol|7"})
	// 裸列名唯一时可用（name/age/user_id 只在一张表里）。
	wantRows(t, d,
		"SELECT name, amount FROM users JOIN orders ON users.id = user_id WHERE age > 20",
		[]string{"Alice|9.5", "Alice|2.25"})
	// SELECT *：左表全部列接右表全部列，同名列各占一格。
	rows, cols, err := d.Query("SELECT * FROM users JOIN orders ON users.id = orders.user_id ORDER BY orders.id")
	if err != nil {
		t.Fatalf("Query failed: %v", err)
	}
	wantCols := []string{"id", "name", "age", "id", "user_id", "amount"}
	if fmt.Sprint(cols) != fmt.Sprint(wantCols) {
		t.Errorf("cols = %v, want %v", cols, wantCols)
	}
	wantOrderedRows(t, d,
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id ORDER BY orders.id",
		[]string{"1|Alice|30|10|1|9.5", "1|Alice|30|11|1|2.25", "3|Carol|NULL|12|3|7"})
	_ = rows
}

func TestJoinWhereAndOrder(t *testing.T) {
	d := joinFixture(t)
	// WHERE 跨两表、ORDER BY 引用未选列、LIMIT。
	wantOrderedRows(t, d,
		"SELECT name FROM users JOIN orders ON users.id = orders.user_id WHERE amount > 2 AND age IS NOT NULL ORDER BY amount DESC LIMIT 2",
		[]string{"Alice", "Alice"})
	// 左表单边谓词下推不改变结果：Carol 的 age 为 NULL 被过滤。
	wantRows(t, d,
		"SELECT orders.id FROM users JOIN orders ON users.id = orders.user_id WHERE users.age >= 25",
		[]string{"10", "11"})
	// 右表单边谓词下推。
	wantRows(t, d,
		"SELECT users.name FROM users JOIN orders ON users.id = orders.user_id WHERE orders.amount < 3",
		[]string{"Alice"})
}

func TestJoinOnVariants(t *testing.T) {
	d := joinFixture(t)
	// 非等值 ON（范围连接）：id=1 配 user_id 3/99，id=2 配 3/99，id=3 配 99。
	wantRows(t, d,
		"SELECT COUNT(*) FROM users JOIN orders ON users.id < orders.user_id",
		[]string{"5"})
	// ON TRUE 是交叉连接：3 × 5 = 15 行。
	wantRows(t, d,
		"SELECT COUNT(*) FROM users JOIN orders ON TRUE",
		[]string{"15"})
	// ON 里带额外合取项与 IS NULL。
	wantRows(t, d,
		"SELECT COUNT(*) FROM users JOIN orders ON users.id = orders.user_id AND orders.amount > 5",
		[]string{"2"})
	// ON 只引用一边：每个满足的左行配全部右行。
	wantRows(t, d,
		"SELECT COUNT(*) FROM users JOIN orders ON users.age > 28",
		[]string{"5"})
	// 无匹配时零行（不是错误）。
	wantRows(t, d,
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id AND orders.amount > 1000",
		[]string{})
}

func TestJoinCount(t *testing.T) {
	d := joinFixture(t)
	wantRows(t, d,
		"SELECT COUNT(*), COUNT(users.age), COUNT(orders.amount) FROM users JOIN orders ON users.id = orders.user_id",
		[]string{"3|2|3"})
	// COUNT 配 ORDER BY 仍然报错（与单表一致）。
	if _, _, err := d.Query("SELECT COUNT(*) FROM users JOIN orders ON users.id = orders.user_id ORDER BY users.id"); err == nil {
		t.Error("COUNT with ORDER BY should fail")
	}
}

func TestJoinTableStar(t *testing.T) {
	d := joinFixture(t)
	rows, cols, err := d.Query("SELECT orders.* FROM users JOIN orders ON users.id = orders.user_id ORDER BY orders.id")
	if err != nil {
		t.Fatalf("Query failed: %v", err)
	}
	if fmt.Sprint(cols) != fmt.Sprint([]string{"id", "user_id", "amount"}) {
		t.Errorf("cols = %v, want [id user_id amount]", cols)
	}
	if got := rowsText(rows); fmt.Sprint(got) != fmt.Sprint([]string{"10|1|9.5", "11|1|2.25", "12|3|7"}) {
		t.Errorf("rows = %v", got)
	}
}

func TestJoinErrors(t *testing.T) {
	d := joinFixture(t)
	cases := []string{
		"SELECT id FROM users JOIN orders ON users.id = orders.user_id",               // 裸 id 不明确
		"SELECT * FROM users JOIN users ON users.id = users.id",                       // 自连接
		"SELECT * FROM users JOIN orders ON 1",                                        // ON 不是布尔
		"SELECT * FROM users JOIN orders ON 'x'",                                      // ON 不是布尔
		"SELECT * FROM users JOIN orders ON users.name + 1 = orders.amount",           // ON 里类型错误
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id WHERE nope = 1", // WHERE 列不存在
	}
	for _, q := range cases {
		if _, _, err := d.Query(q); err == nil {
			t.Errorf("Query(%q) should fail", q)
		}
	}
}

// TestJoinEmptyTables 测空表参与连接：结果零行，COUNT 为 0。
func TestJoinEmptyTables(t *testing.T) {
	d := New()
	mustExec(t, d, "CREATE TABLE a (id INT)")
	mustExec(t, d, "CREATE TABLE b (a_id INT)")
	mustExec(t, d, "INSERT INTO a VALUES (1), (2)")
	wantRows(t, d, "SELECT * FROM a JOIN b ON a.id = b.a_id", []string{})
	wantRows(t, d, "SELECT COUNT(*) FROM a JOIN b ON a.id = b.a_id", []string{"0"})
	mustExec(t, d, "INSERT INTO b VALUES (2)")
	wantRows(t, d, "SELECT a.id FROM a JOIN b ON a.id = b.a_id", []string{"2"})
}

// TestJoinExplain 测 EXPLAIN 输出含下推后的计划形状：
// 等值连接走 HashJoin，非等值走 NestedLoopJoin。
func TestJoinExplain(t *testing.T) {
	d := joinFixture(t)
	got, err := d.Explain("SELECT users.name FROM users JOIN orders ON users.id = orders.user_id WHERE users.age > 20")
	if err != nil {
		t.Fatalf("Explain failed: %v", err)
	}
	want := "SeqScan(table=users) -> Filter((users.age > 20)) -> HashJoin(right=SeqScan(table=orders), key=users.id = orders.user_id, on=(users.id = orders.user_id)) -> Project(users.name)"
	if got != want {
		t.Errorf("Explain =\n%q\nwant\n%q", got, want)
	}
	got, err = d.Explain("SELECT users.name FROM users JOIN orders ON users.id < orders.user_id")
	if err != nil {
		t.Fatalf("Explain failed: %v", err)
	}
	want = "SeqScan(table=users) -> NestedLoopJoin(right=SeqScan(table=orders), on=(users.id < orders.user_id)) -> Project(users.name)"
	if got != want {
		t.Errorf("Explain =\n%q\nwant\n%q", got, want)
	}
}

// TestHashJoinKeySemantics 测哈希键的规范化边角：
// INT 键与 FLOAT 键按数值相等匹配（1 = 1.0），2^53 边界
// 按 float64 提升语义同键（与 Compare 一致），NULL 键永不匹配。
// 同一查询用非等值改写走嵌套循环，结果必须一致。
func TestHashJoinKeySemantics(t *testing.T) {
	d := New()
	mustExec(t, d, "CREATE TABLE a (k INT, v TEXT)")
	mustExec(t, d, "CREATE TABLE b (k FLOAT, w TEXT)")
	mustExec(t, d, "INSERT INTO a VALUES (1, 'one'), (2, 'two'), (9007199254740993, 'big'), (NULL, 'null'), (3, 'three')")
	mustExec(t, d, "INSERT INTO b VALUES (1.0, 'ONE'), (2.5, 'twohalf'), (9007199254740992.0, 'BIG'), (NULL, 'NULLW'), (3.0, 'THREE')")
	// 哈希路径：1=1.0、3=3.0 匹配；big 按 float64 提升同键匹配；NULL 不匹配。
	wantRows(t, d,
		"SELECT a.v, b.w FROM a JOIN b ON a.k = b.k",
		[]string{"one|ONE", "big|BIG", "three|THREE"})
	// 嵌套循环路径（OR 使等值不再是顶层合取项）结果一致。
	wantRows(t, d,
		"SELECT a.v, b.w FROM a JOIN b ON a.k = b.k OR (a.k IS NULL AND b.k IS NULL)",
		[]string{"one|ONE", "big|BIG", "three|THREE", "null|NULLW"})
	// 哈希 + 残差合取项：等值做键，其余条件逐候选行复查。
	wantRows(t, d,
		"SELECT a.v FROM a JOIN b ON a.k = b.k AND b.w != 'ONE'",
		[]string{"big", "three"})
	// 文本键与布尔键。
	mustExec(t, d, "CREATE TABLE c (s TEXT, f BOOL)")
	mustExec(t, d, "CREATE TABLE e (s TEXT, f BOOL)")
	mustExec(t, d, "INSERT INTO c VALUES ('x', TRUE), ('y', FALSE), (NULL, TRUE)")
	mustExec(t, d, "INSERT INTO e VALUES ('x', FALSE), ('y', FALSE), ('x', TRUE)")
	wantRows(t, d,
		"SELECT c.s FROM c JOIN e ON c.s = e.s AND c.f = e.f",
		[]string{"x", "y"})
}

// TestJoinWithIndexPresent 测表上有索引时 JOIN 结果不变
// （JOIN 路径不走索引，但结果必须与无索引一致）。
func TestJoinWithIndexPresent(t *testing.T) {
	d := joinFixture(t)
	mustExec(t, d, "CREATE INDEX idx_orders_user ON orders (user_id)")
	mustExec(t, d, "CREATE INDEX idx_users_age ON users (age)")
	wantRows(t, d,
		"SELECT users.name, orders.amount FROM users JOIN orders ON users.id = orders.user_id WHERE users.age = 30",
		[]string{"Alice|9.5", "Alice|2.25"})
}
