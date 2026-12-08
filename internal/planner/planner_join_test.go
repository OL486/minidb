package planner

import (
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/sql"
	"github.com/OL486/minidb/internal/storage"
)

// mustJoinStore 建 users 与 orders 两张表（两边都有 id 列，
// 用来测裸列名不明确）。
func mustJoinStore(t *testing.T) *storage.Store {
	t.Helper()
	s := mustStore(t)
	if err := s.CreateTable("orders", []sql.ColumnDef{
		{Name: "id", Type: "INT"},
		{Name: "user_id", Type: "INT"},
		{Name: "amount", Type: "FLOAT"},
	}); err != nil {
		t.Fatalf("CreateTable orders failed: %v", err)
	}
	return s
}

func TestPlanJoinShape(t *testing.T) {
	s := mustJoinStore(t)
	node, cols, err := Plan(mustParse(t, "SELECT users.name, amount FROM users JOIN orders ON users.id = orders.user_id"), s)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	// 输出列名是裸名（与 SQLite 一致），裸 amount 唯一所以可解析。
	if len(cols) != 2 || cols[0] != "name" || cols[1] != "amount" {
		t.Errorf("cols = %v, want [name amount]", cols)
	}
	proj, ok := node.(*ProjectNode)
	if !ok {
		t.Fatalf("root is %T, want *ProjectNode", node)
	}
	// 投影项被改写成规范限定形式。
	if proj.Items[0].Col != "users.name" || proj.Items[1].Col != "orders.amount" {
		t.Errorf("proj items = %+v, want users.name/orders.amount", proj.Items)
	}
	join, ok := proj.Child.(*HashJoinNode)
	if !ok {
		t.Fatalf("Project child is %T, want *HashJoinNode (equijoin)", proj.Child)
	}
	if join.LeftTable != "users" || join.RightTable != "orders" {
		t.Errorf("join tables = %s/%s, want users/orders", join.LeftTable, join.RightTable)
	}
	if join.LeftKey != "users.id" || join.RightKey != "orders.user_id" {
		t.Errorf("hash keys = %s/%s, want users.id/orders.user_id", join.LeftKey, join.RightKey)
	}
	if _, ok := join.Left.(*SeqScanNode); !ok {
		t.Errorf("join left is %T, want *SeqScanNode", join.Left)
	}
	if _, ok := join.Right.(*SeqScanNode); !ok {
		t.Errorf("join right is %T, want *SeqScanNode", join.Right)
	}
	if got := join.On.String(); got != "(users.id = orders.user_id)" {
		t.Errorf("ON = %q, want (users.id = orders.user_id)", got)
	}
}

// TestPlanJoinWherePushdown 测 WHERE 合取项按表分流：
// 只引用一边的进该边扫描后的 Filter，引用两边或不引用
// 任何表的留在连接之上。
func TestPlanJoinWherePushdown(t *testing.T) {
	s := mustJoinStore(t)
	node, _, err := Plan(mustParse(t,
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id "+
			"WHERE users.age > 20 AND orders.amount > 1 AND users.age < orders.amount AND 1 = 1"), s)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	got := Explain(node)
	want := "SeqScan(table=users) -> Filter((users.age > 20)) -> " +
		"HashJoin(right=SeqScan(table=orders) -> Filter((orders.amount > 1)), key=users.id = orders.user_id, on=(users.id = orders.user_id)) -> " +
		"Filter(((users.age < orders.amount) AND (1 = 1))) -> " +
		"Project(users.id, users.name, users.age, orders.id, orders.user_id, orders.amount)"
	if got != want {
		t.Errorf("Explain =\n%q\nwant\n%q", got, want)
	}
}

// TestPlanJoinAlgorithmChoice 测连接算法选择：顶层合取项里
// 有跨表等值走 HashJoin；非等值、OR 内部的等值、单边等值
// 走 NestedLoopJoin。
func TestPlanJoinAlgorithmChoice(t *testing.T) {
	s := mustJoinStore(t)
	cases := []struct {
		src  string
		hash bool
	}{
		{"SELECT * FROM users JOIN orders ON users.id = orders.user_id", true},
		{"SELECT * FROM users JOIN orders ON orders.user_id = users.id", true},
		{"SELECT * FROM users JOIN orders ON users.id = orders.user_id AND orders.amount > 1", true},
		{"SELECT * FROM users JOIN orders ON users.id < orders.user_id", false},
		{"SELECT * FROM users JOIN orders ON users.id = orders.user_id OR orders.amount > 1", false},
		{"SELECT * FROM users JOIN orders ON users.id = 1", false},
		{"SELECT * FROM users JOIN orders ON TRUE", false},
	}
	for _, c := range cases {
		node, _, err := Plan(mustParse(t, c.src), s)
		if err != nil {
			t.Fatalf("Plan(%q) failed: %v", c.src, err)
		}
		proj := node.(*ProjectNode)
		_, isHash := proj.Child.(*HashJoinNode)
		_, isNested := proj.Child.(*NestedLoopJoinNode)
		if c.hash && !isHash {
			t.Errorf("Plan(%q): want HashJoin, got %T", c.src, proj.Child)
		}
		if !c.hash && !isNested {
			t.Errorf("Plan(%q): want NestedLoopJoin, got %T", c.src, proj.Child)
		}
	}
}

func TestPlanJoinStarExpand(t *testing.T) {
	s := mustJoinStore(t)
	_, cols, err := Plan(mustParse(t, "SELECT orders.*, users.name FROM users JOIN orders ON users.id = orders.user_id"), s)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	want := []string{"id", "user_id", "amount", "name"}
	if len(cols) != len(want) {
		t.Fatalf("cols = %v, want %v", cols, want)
	}
	for i := range want {
		if cols[i] != want[i] {
			t.Errorf("cols[%d] = %q, want %q", i, cols[i], want[i])
		}
	}
}

func TestPlanJoinCount(t *testing.T) {
	s := mustJoinStore(t)
	node, cols, err := Plan(mustParse(t, "SELECT COUNT(*), COUNT(orders.amount) FROM users JOIN orders ON users.id = orders.user_id"), s)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	count, ok := node.(*CountNode)
	if !ok {
		t.Fatalf("root is %T, want *CountNode", node)
	}
	if len(count.Cols) != 2 || count.Cols[0] != "*" || count.Cols[1] != "orders.amount" {
		t.Errorf("count cols = %v, want [* orders.amount]", count.Cols)
	}
	if cols[1] != "COUNT(orders.amount)" {
		t.Errorf("cols[1] = %q, want COUNT(orders.amount)", cols[1])
	}
}

func TestPlanJoinErrors(t *testing.T) {
	s := mustJoinStore(t)
	cases := []string{
		"SELECT id FROM users JOIN orders ON users.id = orders.user_id",             // 裸 id 两边都有
		"SELECT * FROM users JOIN orders ON id = orders.user_id",                    // ON 里裸 id 不明确
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id WHERE id > 1", // WHERE 里裸 id 不明确
		"SELECT * FROM users JOIN orders ON users.id = orders.user_id ORDER BY id",  // ORDER BY 裸 id 不明确
		"SELECT nope.x FROM users JOIN orders ON users.id = orders.user_id",         // 限定表不在查询里
		"SELECT users.nope FROM users JOIN orders ON users.id = orders.user_id",     // 限定列不存在
		"SELECT nope.* FROM users JOIN orders ON users.id = orders.user_id",         // 表.* 的表不在查询里
		"SELECT * FROM users JOIN nope ON users.id = nope.user_id",                  // JOIN 的表不存在
		"SELECT * FROM users JOIN orders ON users.id = orders.nope",                 // ON 列不存在
		"SELECT COUNT(id) FROM users JOIN orders ON users.id = orders.user_id",      // COUNT 裸 id 不明确
	}
	for _, src := range cases {
		if _, _, err := Plan(mustParse(t, src), s); err == nil {
			t.Errorf("Plan(%q) should fail", src)
		}
	}
	// 不明确的报错要说清怎么改。
	_, _, err := Plan(mustParse(t, "SELECT id FROM users JOIN orders ON users.id = orders.user_id"), s)
	if err == nil || !strings.Contains(err.Error(), "不明确") {
		t.Errorf("ambiguous err = %v, want mention 不明确", err)
	}
}

// TestPlanQualifiedSingleTable 测单表查询也接受限定列名
// （表名对得上时），且 EXPLAIN 输出保持用户写的原文。
func TestPlanQualifiedSingleTable(t *testing.T) {
	s := mustStore(t)
	node, cols, err := Plan(mustParse(t, "SELECT users.name FROM users WHERE users.age > 20 ORDER BY users.age"), s)
	if err != nil {
		t.Fatalf("Plan failed: %v", err)
	}
	if len(cols) != 1 || cols[0] != "name" {
		t.Errorf("cols = %v, want [name]", cols)
	}
	if got := Explain(node); !strings.Contains(got, "Project(users.name)") {
		t.Errorf("Explain = %q, want Project(users.name)", got)
	}
	// 限定表名对不上要报错（旧版按后缀匹配会误放行）。
	if _, _, err := Plan(mustParse(t, "SELECT * FROM users WHERE nope.age > 20"), s); err == nil {
		t.Error("Plan with wrong qualifier should fail")
	}
}
