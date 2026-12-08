// 与 SQLite 的差分测试：同一批 SQL 分别在 minidb 与 SQLite
// 上执行，逐条比对结果。对照实现是 python3 标准库的 sqlite3
// （同一 SQLite 引擎），通过一个常驻子进程用 JSON 行协议通信，
// 不给 go.mod 增加测试依赖。没有 python3 的环境自动跳过。
//
// docs/02-sql-semantics.md 记录的已知语义差异由生成器避开：
//   - 只生成类型正确的插入（避开类型亲和差异）；
//   - 不生成除零（minidb 报错、SQLite 返回 NULL）；
//   - 布尔列只与布尔字面量/布尔列比较（SQLite 无布尔类型，
//     TRUE 存 1；跨类型比较 'a' < TRUE 两边结论不同）；
//   - 浮点只用二进有理数（0.5、2.25 等），两边逐位一致；
//   - 整数绝对值 < 2^53（minidb 的 Int/Float 比较按 float64
//     提升，SQLite 精确比较，2^53 以上结论不同）。
//
// 随机种子可用 MINIDB_DIFF_SEED 固定，查询条数可用
// MINIDB_DIFF_N 调整（默认 1000）；失败时打印种子与 SQL。
package test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/db"
	"github.com/OL486/minidb/internal/sql"
)

// ---- SQLite 子进程（python3 sqlite3，JSON 行协议） ----

const sqliteHelper = `
import sys, json, sqlite3
con = sqlite3.connect(":memory:")
cur = con.cursor()
for line in sys.stdin:
    req = json.loads(line)
    try:
        cur.execute(req["sql"])
        if cur.description is not None:
            print(json.dumps({"rows": cur.fetchall()}), flush=True)
        else:
            con.commit()
            print(json.dumps({"ok": True}), flush=True)
    except Exception as e:
        print(json.dumps({"error": str(e)}), flush=True)
`

type sqliteOracle struct {
	cmd *exec.Cmd
	in  *bufio.Writer
	out *bufio.Reader
}

func startOracle(t *testing.T) *sqliteOracle {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found, skip SQLite differential test")
	}
	cmd := exec.Command(python, "-c", sqliteHelper)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start python3: %v", err)
	}
	t.Cleanup(func() {
		stdin.Close()
		cmd.Wait()
	})
	return &sqliteOracle{cmd: cmd, in: bufio.NewWriter(stdin), out: bufio.NewReader(stdout)}
}

// run 执行一条 SQL。查询返回规范化后的行（每行一串），
// 非查询返回 nil 行集；出错返回 error。
func (o *sqliteOracle) run(query string) ([]string, error) {
	req, _ := json.Marshal(map[string]string{"sql": query})
	if _, err := o.in.Write(append(req, '\n')); err != nil {
		return nil, fmt.Errorf("write to oracle: %v", err)
	}
	if err := o.in.Flush(); err != nil {
		return nil, fmt.Errorf("flush to oracle: %v", err)
	}
	line, err := o.out.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("read from oracle: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var resp struct {
		Rows  [][]any `json:"rows"`
		OK    bool    `json:"ok"`
		Error string  `json:"error"`
	}
	if err := dec.Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode oracle response %q: %v", line, err)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("sqlite: %s", resp.Error)
	}
	if resp.Rows == nil {
		return nil, nil
	}
	out := make([]string, len(resp.Rows))
	for i, r := range resp.Rows {
		parts := make([]string, len(r))
		for j, v := range r {
			parts[j] = canonJSON(v)
		}
		out[i] = strings.Join(parts, "|")
	}
	return out, nil
}

// canonJSON 把 SQLite 的 JSON 值规范化：数字按数值统一
// （整数与浮点同值同串），字符串加前缀与数字区分。
func canonJSON(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			f, _ := x.Float64()
			return canonFloat(f)
		}
		n, _ := x.Int64()
		return "n:" + strconv.FormatInt(n, 10)
	case string:
		return "s:" + x
	default:
		return fmt.Sprintf("?%v", v)
	}
}

func canonFloat(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 9e15 {
		return "n:" + strconv.FormatInt(int64(f), 10)
	}
	return "n:" + strconv.FormatFloat(f, 'g', -1, 64)
}

// canonMinidb 把 minidb 的值规范化成与 canonJSON 相同的形式。
// 布尔映射成 1/0（SQLite 里 TRUE 就是整数 1）。
func canonMinidb(v sql.Value) string {
	switch v.Kind {
	case sql.KindNull:
		return "NULL"
	case sql.KindInt:
		return "n:" + strconv.FormatInt(v.Int, 10)
	case sql.KindFloat:
		return canonFloat(v.Float)
	case sql.KindStr:
		return "s:" + v.Str
	case sql.KindBool:
		if v.Bool {
			return "n:1"
		}
		return "n:0"
	default:
		return "?" + v.String()
	}
}

func canonRows(rows [][]sql.Value) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		parts := make([]string, len(r))
		for j, v := range r {
			parts[j] = canonMinidb(v)
		}
		out[i] = strings.Join(parts, "|")
	}
	return out
}

// ---- 随机 SQL 生成器 ----

type colInfo struct {
	table string
	name  string
	typ   string // int / float / text / bool
}

var (
	usersCols = []colInfo{
		{"users", "id", "int"},
		{"users", "name", "text"},
		{"users", "age", "int"},
		{"users", "score", "float"},
		{"users", "vip", "bool"},
	}
	ordersCols = []colInfo{
		{"orders", "id", "int"},
		{"orders", "user_id", "int"},
		{"orders", "amount", "float"},
		{"orders", "note", "text"},
	}
)

func (c colInfo) qualified() string { return c.table + "." + c.name }

type generator struct {
	rng *rand.Rand
}

var (
	textPool  = []string{"Alice", "Bob", "Carol", "bob", "Dave", "", "zzz", "O'Brien", "Eve"}
	floatPool = []string{"0.5", "1.5", "2.25", "3.75", "-0.5", "10.5", "0.25", "100.75", "7.0", "0.0"}
	ops       = []string{"=", "!=", "<", "<=", ">", ">="}
)

func (g *generator) intLit() string {
	switch g.rng.Intn(6) {
	case 0:
		return "0"
	case 1:
		return strconv.Itoa(g.rng.Intn(15))
	case 2:
		return strconv.Itoa(-g.rng.Intn(10))
	default:
		return strconv.Itoa(g.rng.Intn(200) - 20)
	}
}

func (g *generator) literalFor(typ string) string {
	switch typ {
	case "int":
		if g.rng.Intn(5) == 0 {
			return floatPool[g.rng.Intn(len(floatPool))]
		}
		return g.intLit()
	case "float":
		if g.rng.Intn(4) == 0 {
			return g.intLit()
		}
		return floatPool[g.rng.Intn(len(floatPool))]
	case "text":
		return "'" + strings.ReplaceAll(textPool[g.rng.Intn(len(textPool))], "'", "''") + "'"
	case "bool":
		if g.rng.Intn(2) == 0 {
			return "TRUE"
		}
		return "FALSE"
	}
	return "NULL"
}

// colRef 生成列引用：join 时用限定名（裸 id 不明确，不用），
// 单表时裸名与限定名混用。
func (g *generator) colRef(c colInfo, joined bool) string {
	if joined {
		if c.name == "id" || g.rng.Intn(3) > 0 {
			return c.qualified()
		}
		return c.name
	}
	if g.rng.Intn(4) == 0 {
		return c.qualified()
	}
	return c.name
}

// leaf 生成一个叶子谓词。
func (g *generator) leaf(cols []colInfo, joined bool) string {
	c := cols[g.rng.Intn(len(cols))]
	switch g.rng.Intn(6) {
	case 0:
		if g.rng.Intn(2) == 0 {
			return g.colRef(c, joined) + " IS NULL"
		}
		return g.colRef(c, joined) + " IS NOT NULL"
	case 1:
		// 列与列比较（同类：数字对数字、文本对文本、布尔对布尔）。
		var same []colInfo
		for _, o := range cols {
			if o.typ == c.typ || (isNumeric(o.typ) && isNumeric(c.typ)) {
				same = append(same, o)
			}
		}
		o := same[g.rng.Intn(len(same))]
		return fmt.Sprintf("%s %s %s", g.colRef(c, joined), ops[g.rng.Intn(len(ops))], g.colRef(o, joined))
	case 2:
		if isNumeric(c.typ) {
			// 算术：col ±/* lit 再比较；除法只除非零整数字面量。
			arithOps := []string{"+", "-", "*", "/"}
			aop := arithOps[g.rng.Intn(len(arithOps))]
			lit := g.intLit()
			if aop == "/" {
				lit = strconv.Itoa(g.rng.Intn(5) + 1)
			}
			return fmt.Sprintf("(%s %s %s) %s %s", g.colRef(c, joined), aop, lit, ops[g.rng.Intn(len(ops))], g.literalFor(c.typ))
		}
		return fmt.Sprintf("%s %s %s", g.colRef(c, joined), ops[g.rng.Intn(len(ops))], g.literalFor(c.typ))
	default:
		return fmt.Sprintf("%s %s %s", g.colRef(c, joined), ops[g.rng.Intn(len(ops))], g.literalFor(c.typ))
	}
}

func isNumeric(typ string) bool { return typ == "int" || typ == "float" }

// predicate 生成深度受限的谓词树。
func (g *generator) predicate(cols []colInfo, joined bool, depth int) string {
	if depth <= 0 || g.rng.Intn(3) == 0 {
		return g.leaf(cols, joined)
	}
	switch g.rng.Intn(4) {
	case 0:
		return "NOT (" + g.predicate(cols, joined, depth-1) + ")"
	case 1:
		return "(" + g.predicate(cols, joined, depth-1) + ") AND (" + g.predicate(cols, joined, depth-1) + ")"
	default:
		return "(" + g.predicate(cols, joined, depth-1) + ") OR (" + g.predicate(cols, joined, depth-1) + ")"
	}
}

// onPredicate 生成 JOIN 的 ON 谓词。
func (g *generator) onPredicate() string {
	switch g.rng.Intn(6) {
	case 0:
		return "TRUE"
	case 1:
		return "users.id >= orders.user_id AND users.id <= orders.user_id + 2"
	case 2:
		return "users.id = orders.user_id AND " + g.leaf(append(append([]colInfo{}, usersCols...), ordersCols...), true)
	case 3:
		return "users.age > orders.amount"
	case 4:
		return "users.id = orders.user_id OR orders.user_id IS NULL"
	default:
		return "users.id = orders.user_id"
	}
}

// orderBy 生成带全列 tiebreaker 的 ORDER BY，保证总序确定，
// 这样结果可以逐行有序比对，LIMIT 也有确定语义。
func (g *generator) orderBy(cols []colInfo, joined bool) string {
	var keys []string
	seen := map[string]bool{}
	n := 1 + g.rng.Intn(2)
	for i := 0; i < n; i++ {
		c := cols[g.rng.Intn(len(cols))]
		k := g.colRef(c, joined)
		if g.rng.Intn(3) == 0 {
			k += " DESC"
		}
		keys = append(keys, k)
		seen[c.qualified()] = true
	}
	for _, c := range cols {
		if !seen[c.qualified()] {
			keys = append(keys, c.qualified())
		}
	}
	return " ORDER BY " + strings.Join(keys, ", ")
}

type diffQuery struct {
	sql       string
	ordered   bool
	expectErr bool
}

// query 生成一条随机 SELECT。
func (g *generator) query() diffQuery {
	joined := g.rng.Intn(2) == 0
	var cols []colInfo
	var from string
	if joined {
		cols = append(append([]colInfo{}, usersCols...), ordersCols...)
		from = "users JOIN orders ON " + g.onPredicate()
	} else if g.rng.Intn(2) == 0 {
		cols = usersCols
		from = "users"
	} else {
		cols = ordersCols
		from = "orders"
	}
	// 少量故意不明确的裸 id：两边都应报错。
	if joined && g.rng.Intn(30) == 0 {
		return diffQuery{
			sql:       "SELECT id FROM users JOIN orders ON users.id = orders.user_id",
			expectErr: true,
		}
	}
	isCount := g.rng.Intn(5) == 0
	var selectList string
	if isCount {
		var parts []string
		for i, n := 0, 1+g.rng.Intn(3); i < n; i++ {
			if g.rng.Intn(3) == 0 {
				parts = append(parts, "COUNT(*)")
			} else {
				c := cols[g.rng.Intn(len(cols))]
				parts = append(parts, "COUNT("+g.colRef(c, joined)+")")
			}
		}
		selectList = strings.Join(parts, ", ")
	} else {
		switch g.rng.Intn(6) {
		case 0:
			selectList = "*"
		case 1:
			if joined {
				selectList = []string{"users.*", "orders.*"}[g.rng.Intn(2)]
			} else {
				selectList = cols[0].table + ".*"
			}
		default:
			perm := g.rng.Perm(len(cols))
			n := 1 + g.rng.Intn(4)
			if n > len(cols) {
				n = len(cols)
			}
			var parts []string
			for _, i := range perm[:n] {
				parts = append(parts, g.colRef(cols[i], joined))
			}
			selectList = strings.Join(parts, ", ")
		}
	}
	q := "SELECT " + selectList + " FROM " + from
	if g.rng.Intn(4) > 0 {
		q += " WHERE " + g.predicate(cols, joined, 2)
	}
	ordered := false
	if !isCount && g.rng.Intn(3) > 0 {
		q += g.orderBy(cols, joined)
		ordered = true
		if g.rng.Intn(3) == 0 {
			q += " LIMIT " + strconv.Itoa(g.rng.Intn(20))
		}
	}
	if isCount && g.rng.Intn(6) == 0 {
		q += " LIMIT " + strconv.Itoa(g.rng.Intn(3))
	}
	return diffQuery{sql: q, ordered: ordered}
}

// insert 生成一条类型正确的随机 INSERT。
func (g *generator) insert() string {
	var cols []colInfo
	if g.rng.Intn(2) == 0 {
		cols = usersCols
	} else {
		cols = ordersCols
	}
	rows := 1 + g.rng.Intn(3)
	var rowTexts []string
	for r := 0; r < rows; r++ {
		var vals []string
		for _, c := range cols {
			if g.rng.Intn(7) == 0 {
				vals = append(vals, "NULL")
				continue
			}
			switch c.typ {
			case "int":
				if c.name == "user_id" && g.rng.Intn(4) == 0 {
					vals = append(vals, strconv.Itoa(g.rng.Intn(14)+1)) // 多半能连上
				} else {
					vals = append(vals, g.intLit())
				}
			case "float":
				vals = append(vals, floatPool[g.rng.Intn(len(floatPool))])
			case "text":
				vals = append(vals, "'"+strings.ReplaceAll(textPool[g.rng.Intn(len(textPool))], "'", "''")+"'")
			case "bool":
				vals = append(vals, g.literalFor("bool"))
			}
		}
		rowTexts = append(rowTexts, "("+strings.Join(vals, ", ")+")")
	}
	return fmt.Sprintf("INSERT INTO %s VALUES %s", cols[0].table, strings.Join(rowTexts, ", "))
}

// ---- 差分驱动 ----

func TestDifferentialSQLite(t *testing.T) {
	seed := int64(20261203)
	if v := os.Getenv("MINIDB_DIFF_SEED"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			seed = n
		}
	}
	total := 1000
	if v := os.Getenv("MINIDB_DIFF_N"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			total = n
		}
	}
	oracle := startOracle(t)
	d := db.New()
	g := &generator{rng: rand.New(rand.NewSource(seed))}

	setup := []string{
		"CREATE TABLE users (id INT, name TEXT, age INT, score FLOAT, vip BOOL)",
		"CREATE TABLE orders (id INT, user_id INT, amount FLOAT, note TEXT)",
		"INSERT INTO users VALUES (1, 'Alice', 30, 9.5, TRUE), (2, 'Bob', 25, 7.25, FALSE), (3, 'Carol', NULL, NULL, NULL), (4, 'Dave', 40, 0.5, TRUE), (5, 'Eve', -5, 3.75, FALSE), (6, 'Alice', 30, 9.5, TRUE), (7, 'O''Brien', 22, 1.5, FALSE), (8, '', 0, 0.0, NULL), (9, 'bob', 25, 7.25, TRUE), (10, 'Grace', 65, 100.75, FALSE), (11, 'Heidi', NULL, 2.25, TRUE), (12, 'Ivan', 18, -0.5, FALSE)",
		"INSERT INTO orders VALUES (101, 1, 9.5, 'first'), (102, 1, 2.25, NULL), (103, 3, 7.0, 'x'), (104, 99, 1.5, 'dangling'), (105, NULL, 3.0, 'no user'), (106, 2, NULL, ''), (107, 4, 0.5, 'small'), (108, 4, 0.5, 'small'), (109, 12, 100.75, 'big'), (110, 7, -0.5, 'neg'), (111, 1, 9.5, 'first'), (112, 5, 3.75, NULL), (113, 6, 2.25, 'y'), (114, 8, 0.0, 'zero'), (115, 9, 10.5, 'z'), (116, 10, NULL, NULL)",
	}
	for _, s := range setup {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("minidb setup %q: %v", s, err)
		}
		if _, err := oracle.run(s); err != nil {
			t.Fatalf("sqlite setup %q: %v", s, err)
		}
	}

	check := func(q diffQuery) {
		t.Helper()
		rows, _, merr := d.Query(q.sql)
		srows, serr := oracle.run(q.sql)
		if q.expectErr {
			if merr == nil || serr == nil {
				t.Fatalf("seed=%d query=%q: want both error, minidb err=%v sqlite err=%v", seed, q.sql, merr, serr)
			}
			return
		}
		if merr != nil || serr != nil {
			t.Fatalf("seed=%d query=%q: minidb err=%v sqlite err=%v", seed, q.sql, merr, serr)
		}
		got := canonRows(rows)
		want := srows
		if !q.ordered {
			sort.Strings(got)
			sort.Strings(want)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("seed=%d query=%q\nminidb: %v\nsqlite: %v", seed, q.sql, got, want)
		}
	}
	dump := func() {
		t.Helper()
		for _, tbl := range []string{"users", "orders"} {
			check(diffQuery{sql: "SELECT * FROM " + tbl})
		}
	}

	// 第一阶段：无索引跑一半查询。
	for i := 0; i < total/2; i++ {
		check(g.query())
	}
	// 第二阶段：minidb 建索引后继续（结果必须不变，索引路径
	// 与 SQLite 全表扫描对照）。唯一索引建在种子数据上（id 唯一）。
	for _, s := range []string{
		"CREATE INDEX idx_users_age ON users (age)",
		"CREATE INDEX idx_orders_user ON orders (user_id)",
		"CREATE UNIQUE INDEX uq_users_id ON users (id)",
	} {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("minidb %q: %v", s, err)
		}
	}
	for i := total / 2; i < total; i++ {
		check(g.query())
	}
	// 第三阶段：随机插入后全表 dump 对照。唯一索引在 users.id
	// 上，随机 id 可能撞唯一约束——这一阶段先删掉唯一索引，
	// 避免两边错误语义纠缠（唯一约束本身由 index_test 覆盖）。
	if _, err := d.Exec("DROP INDEX uq_users_id"); err != nil {
		t.Fatalf("drop unique index: %v", err)
	}
	for i := 0; i < 60; i++ {
		ins := g.insert()
		if _, err := d.Exec(ins); err != nil {
			t.Fatalf("seed=%d minidb insert %q: %v", seed, ins, err)
		}
		if _, err := oracle.run(ins); err != nil {
			t.Fatalf("seed=%d sqlite insert %q: %v", seed, ins, err)
		}
		if i%10 == 9 {
			dump()
		}
	}
	dump()
	// 插入后再跑一轮查询，确认新数据上两边仍一致。
	for i := 0; i < 100; i++ {
		check(g.query())
	}
}
