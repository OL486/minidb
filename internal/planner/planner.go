// Package planner 把 SELECT 语句翻译成执行计划。
//
// 单表查询做两件事（规划原文）：谓词下推——WHERE 里对单列的等值条件
// （顶层 AND 的一个合取项，形如 col = 字面量）如果该列有索引
// 就生成 IndexScan，被下推的合取项从 Filter 里拿掉；
// ORDER BY 走索引时省掉 Sort（单键 ASC 且该列有索引时生成
// IndexOrderedScan 按索引序读行；DESC 与多键仍走 Sort）。
//
// JOIN 查询（M5）：两表各 SeqScan，中间连接算子——ON 的
// 顶层合取项里有跨表等值时 HashJoin（等值做哈希键，
// 候选行再完整求值 ON），否则 NestedLoopJoin。
// WHERE 的顶层合取项按引用的表分流——只引用左表的下推到左扫描
// 之后过滤，只引用右表的同理，同时引用两边（或不引用任何表）
// 的留在连接之上过滤。内连接下这种分流不改变结果行集。
// JOIN 查询不走索引（索引下推与索引嵌套循环都不做）。
//
// 没有代价模型，不做连接顺序优化。列引用在规划时统一解析：
// 限定列名（表.列）的表名必须在本次查询里；裸列名在两张表
// 都有时报不明确。JOIN 路径把所有列引用改写成规范的限定形式，
// 执行层按全名精确匹配，不靠后缀猜。
package planner

import (
	"fmt"
	"math"
	"strings"

	"github.com/OL486/minidb/internal/sql"
	"github.com/OL486/minidb/internal/storage"
)

// Node 是计划树的一个节点。
type Node interface {
	node()
}

// SeqScanNode 是全表扫描：按行号顺序读一张表的全部行。
type SeqScanNode struct {
	Table string
}

func (*SeqScanNode) node() {}

// IndexScanNode 是索引等值扫描：用索引定位 Col 等于 Key 的行
// （行号升序），再回表取行。Key 是规划时定下的字面量值。
type IndexScanNode struct {
	Table string
	Index string
	Col   string
	Key   sql.Value
}

func (*IndexScanNode) node() {}

// IndexOrderedScanNode 是索引有序扫描：按 (Col 值, 行号) 升序读
// 全部行，供单键 ASC 的 ORDER BY 省掉 Sort。
type IndexOrderedScanNode struct {
	Table string
	Index string
	Col   string
}

func (*IndexOrderedScanNode) node() {}

// FilterNode 是过滤：只放行谓词为真（Bool true）的行；
// 谓词为 NULL 或非布尔时，执行层会报错。
type FilterNode struct {
	Child Node
	Pred  sql.Expr
}

func (*FilterNode) node() {}

// ProjectNode 是投影：按 SELECT 列表取列。Items 里只有 Star 或 Col，
// COUNT 在 CountNode 里处理，不进这里。
type ProjectNode struct {
	Child Node
	Items []sql.SelectItem
}

func (*ProjectNode) node() {}

// SortNode 是内存排序。超过 maxSortRows 行时执行层直接报错，不做外排。
type SortNode struct {
	Child Node
	Keys  []sql.OrderTerm
}

func (*SortNode) node() {}

// LimitNode 是取前 N 行。
type LimitNode struct {
	Child Node
	N     int
}

func (*LimitNode) node() {}

// CountNode 是聚合：只支持 COUNT(*) 与 COUNT(列)，一行输出一列，
// 一条语句里可以有多个 COUNT（输出多列）。不做 GROUP BY。
type CountNode struct {
	Child Node
	Cols  []string // "*" 或列名
}

func (*CountNode) node() {}

// NestedLoopJoinNode 是嵌套循环内连接：左表逐行与右表每一行
// 拼成组合行，ON 为真（Bool true）时输出。ON 里的列引用
// 已被规划层改写成限定形式（表.列）；输出列名是左表全部列
// （限定形式）接右表全部列（限定形式）。
type NestedLoopJoinNode struct {
	Left       Node
	Right      Node
	On         sql.Expr
	LeftTable  string // catalog 里的表名（拼限定列名用）
	RightTable string
}

func (*NestedLoopJoinNode) node() {}

// HashJoinNode 是哈希内连接：ON 的顶层合取项里有跨表等值
// （左列 = 右列）时用它做哈希键——右表按键建哈希表，左表
// 逐行探查，候选组合行再完整求值 ON（等值本身也复查）。
// NULL 键不进哈希表（等值对 NULL 恒为 NULL，永不匹配）。
// 输出顺序与嵌套循环一致：左行顺序优先，同键右行保持扫描序。
type HashJoinNode struct {
	Left       Node
	Right      Node
	On         sql.Expr
	LeftKey    string // 左表哈希键列（限定形式）
	RightKey   string // 右表哈希键列（限定形式）
	LeftTable  string
	RightTable string
}

func (*HashJoinNode) node() {}

// Plan 把 SELECT 语句翻译成计划树，同时返回输出列名。
// 表不存在、列不存在、列不明确、COUNT 与普通列混用、
// COUNT 配 ORDER BY、自连接都会在这里返回错误。
//
// 单表路径保留用户写的列名原文（执行层按后缀匹配限定列名，
// EXPLAIN 输出与 M4 一致）；JOIN 路径把全部列引用改写成
// 规范限定形式（表.列，catalog 大小写），星号在规划时展开。
func Plan(stmt *sql.SelectStmt, store *storage.Store) (Node, []string, error) {
	leftTbl, ok := store.Table(stmt.Table)
	if !ok {
		return nil, nil, fmt.Errorf("表 %s 不存在", stmt.Table)
	}
	tables := []*storage.Table{leftTbl}
	var rightTbl *storage.Table
	if stmt.Join != nil {
		rt, ok := store.Table(stmt.Join.Table)
		if !ok {
			return nil, nil, fmt.Errorf("表 %s 不存在", stmt.Join.Table)
		}
		if strings.EqualFold(rt.Name, leftTbl.Name) {
			return nil, nil, fmt.Errorf("自连接暂不支持：没有表别名，限定列名分不开两边")
		}
		rightTbl = rt
		tables = append(tables, rt)
	}
	joined := rightTbl != nil
	resolver := &colResolver{tables: tables}

	// WHERE：单表只校验（保留原文给 chooseScan 与 Filter），
	// JOIN 按合取项改写并按引用的表分流。
	var leftPreds, rightPreds, topPreds []sql.Expr
	if stmt.Where != nil {
		if !joined {
			if _, _, err := rewriteExpr(stmt.Where, resolver); err != nil {
				return nil, nil, err
			}
		} else {
			for _, c := range flattenAnd(stmt.Where) {
				rw, used, err := rewriteExpr(c, resolver)
				if err != nil {
					return nil, nil, err
				}
				switch {
				case len(used) == 1 && used[0]:
					leftPreds = append(leftPreds, rw)
				case len(used) == 1 && used[1]:
					rightPreds = append(rightPreds, rw)
				default:
					topPreds = append(topPreds, rw)
				}
			}
		}
	}
	// ON：改写成限定形式。可以只引用一边甚至不引用列（ON TRUE
	// 就是交叉连接），不强制两边都出现。
	var on sql.Expr
	if joined {
		o, _, err := rewriteExpr(stmt.Join.On, resolver)
		if err != nil {
			return nil, nil, err
		}
		on = o
	}
	// ORDER BY：校验并（JOIN 时）改写成限定形式。
	order := make([]sql.OrderTerm, len(stmt.OrderBy))
	for i, term := range stmt.OrderBy {
		q, err := resolver.resolve(term.Col)
		if err != nil {
			return nil, nil, err
		}
		if joined {
			order[i] = sql.OrderTerm{Col: q, Desc: term.Desc}
		} else {
			order[i] = term
		}
	}
	// SELECT 列表：算输出列名，准备投影项与 COUNT 列。
	var countCols []string
	var outCols []string
	var projItems []sql.SelectItem
	for _, item := range stmt.Cols {
		switch {
		case item.Star && item.StarTable == "":
			if joined {
				for _, t := range tables {
					for _, c := range t.ColumnNames() {
						projItems = append(projItems, sql.SelectItem{Col: t.Name + "." + c})
						outCols = append(outCols, c)
					}
				}
			} else {
				projItems = append(projItems, item)
				outCols = append(outCols, leftTbl.ColumnNames()...)
			}
		case item.Star:
			t := findTable(tables, item.StarTable)
			if t == nil {
				return nil, nil, fmt.Errorf("表 %s 不在本次查询中", item.StarTable)
			}
			for _, c := range t.ColumnNames() {
				col := c
				if joined {
					col = t.Name + "." + c
				}
				projItems = append(projItems, sql.SelectItem{Col: col})
				outCols = append(outCols, c)
			}
		case item.Count:
			if item.CountCol == "*" {
				countCols = append(countCols, "*")
			} else {
				q, err := resolver.resolve(item.CountCol)
				if err != nil {
					return nil, nil, err
				}
				if joined {
					countCols = append(countCols, q)
				} else {
					countCols = append(countCols, item.CountCol)
				}
			}
			outCols = append(outCols, "COUNT("+item.CountCol+")")
		default:
			q, err := resolver.resolve(item.Col)
			if err != nil {
				return nil, nil, err
			}
			if joined {
				projItems = append(projItems, sql.SelectItem{Col: q})
			} else {
				projItems = append(projItems, item)
			}
			outCols = append(outCols, bareCol(item.Col))
		}
	}
	hasCount := len(countCols) > 0
	if hasCount && len(stmt.Cols) != len(countCols) {
		return nil, nil, fmt.Errorf("COUNT 不能和普通列混在同一个 SELECT 里")
	}

	var node Node
	ordered := false
	if !joined {
		// 选扫描方式：先找可下推的等值合取项（IndexScan），
		// 找不到再看单键 ASC 的 ORDER BY 能否走索引有序扫描；
		// 都不行就 SeqScan。被下推的合取项从 Filter 里拿掉。
		scan, remaining, ord := chooseScan(stmt, leftTbl)
		ordered = ord
		node = scan
		if remaining != nil {
			node = &FilterNode{Child: node, Pred: remaining}
		}
	} else {
		var leftNode Node = &SeqScanNode{Table: leftTbl.Name}
		if p := joinAnd(leftPreds); p != nil {
			leftNode = &FilterNode{Child: leftNode, Pred: p}
		}
		var rightNode Node = &SeqScanNode{Table: rightTbl.Name}
		if p := joinAnd(rightPreds); p != nil {
			rightNode = &FilterNode{Child: rightNode, Pred: p}
		}
		// ON 顶层合取项里有跨表等值时走哈希连接，否则嵌套循环。
		if lk, rk, ok := equijoinKeys(on, resolver); ok {
			node = &HashJoinNode{
				Left:       leftNode,
				Right:      rightNode,
				On:         on,
				LeftKey:    lk,
				RightKey:   rk,
				LeftTable:  leftTbl.Name,
				RightTable: rightTbl.Name,
			}
		} else {
			node = &NestedLoopJoinNode{
				Left:       leftNode,
				Right:      rightNode,
				On:         on,
				LeftTable:  leftTbl.Name,
				RightTable: rightTbl.Name,
			}
		}
		if p := joinAnd(topPreds); p != nil {
			node = &FilterNode{Child: node, Pred: p}
		}
	}
	if hasCount {
		if len(order) > 0 {
			return nil, nil, fmt.Errorf("ORDER BY 不能和 COUNT 一起用")
		}
		node = &CountNode{Child: node, Cols: countCols}
		if stmt.Limit >= 0 {
			node = &LimitNode{Child: node, N: stmt.Limit}
		}
		return node, outCols, nil
	}
	if len(order) > 0 && !ordered {
		node = &SortNode{Child: node, Keys: order}
	}
	node = &ProjectNode{Child: node, Items: projItems}
	if stmt.Limit >= 0 {
		node = &LimitNode{Child: node, N: stmt.Limit}
	}
	return node, outCols, nil
}

// equijoinKeys 在 ON 的顶层合取项里找跨表等值（左列 = 右列，
// 任一顺序），找到则返回左右哈希键列（限定形式）。
// ON 已经过 rewriteExpr，列引用都是规范限定形式。
// 只认顶层 AND 的合取项：OR 内部的等值不能做哈希键
// （满足 OR 的行不一定满足那个等值）。
func equijoinKeys(on sql.Expr, r *colResolver) (string, string, bool) {
	for _, c := range flattenAnd(on) {
		be, ok := c.(*sql.BinaryExpr)
		if !ok || be.Op != "=" {
			continue
		}
		lref, lok := be.Left.(*sql.ColumnRef)
		rref, rok := be.Right.(*sql.ColumnRef)
		if !lok || !rok {
			continue
		}
		lt, rt := r.tableIndex(lref.Name), r.tableIndex(rref.Name)
		if lt == 0 && rt == 1 {
			return lref.Name, rref.Name, true
		}
		if lt == 1 && rt == 0 {
			return rref.Name, lref.Name, true
		}
	}
	return "", "", false
}

// findTable 在本次查询的表里按名字（不区分大小写）找一张表。
func findTable(tables []*storage.Table, name string) *storage.Table {
	for _, t := range tables {
		if strings.EqualFold(t.Name, name) {
			return t
		}
	}
	return nil
}

// bareCol 取列名的裸名部分（限定列名去掉表名与点）。
func bareCol(name string) string {
	if i := strings.LastIndex(name, "."); i >= 0 {
		return name[i+1:]
	}
	return name
}

// chooseScan 决定扫描节点，并返回下推后剩余的 WHERE 谓词
// （nil 表示没有剩余谓词、不需要 Filter）与输出是否已按
// ORDER BY 排好序（true 时省掉 Sort）。
//
// 规则（无代价模型，确定性选择）：
//  1. WHERE 顶层 AND 合取项里有 col = 字面量（或字面量 = col）
//     且 col 有索引 → IndexScan，该合取项被消费；若 ORDER BY
//     恰好是该列单键 ASC，输出天然有序（同值按行号，与稳定
//     Sort 一致），省掉 Sort。
//  2. 否则 ORDER BY 是单键 ASC 且该列有索引 → IndexOrderedScan。
//  3. 否则 SeqScan。
//
// 字面量为 NULL 或 NaN 时不下推：`= NULL` 在三值逻辑下恒为
// NULL（走 SeqScan+Filter 结果一样但更直白）；NaN 与任何值
// Compare 都为 0，没有确定的索引序。
func chooseScan(stmt *sql.SelectStmt, tbl *storage.Table) (Node, sql.Expr, bool) {
	var conjuncts []sql.Expr
	if stmt.Where != nil {
		conjuncts = flattenAnd(stmt.Where)
	}
	// 规则 1：等值下推。
	for i, c := range conjuncts {
		colIdx, key, ok := equalityConjunct(c, tbl)
		if !ok {
			continue
		}
		ix := tbl.IndexOn(colIdx)
		if ix == nil {
			continue
		}
		scan := &IndexScanNode{Table: stmt.Table, Index: ix.Name, Col: ix.Col, Key: key}
		remaining := joinAnd(append(append([]sql.Expr{}, conjuncts[:i]...), conjuncts[i+1:]...))
		ordered := len(stmt.OrderBy) == 1 && !stmt.OrderBy[0].Desc &&
			tbl.ColumnIndex(stmt.OrderBy[0].Col) == colIdx
		return scan, remaining, ordered
	}
	remaining := joinAnd(conjuncts)
	// 规则 2：ORDER BY 走索引有序扫描。
	if len(stmt.OrderBy) == 1 && !stmt.OrderBy[0].Desc {
		if ix := tbl.IndexOn(tbl.ColumnIndex(stmt.OrderBy[0].Col)); ix != nil {
			scan := &IndexOrderedScanNode{Table: stmt.Table, Index: ix.Name, Col: ix.Col}
			return scan, remaining, true
		}
	}
	return &SeqScanNode{Table: stmt.Table}, remaining, false
}

// flattenAnd 把顶层 AND 链摊平成合取项列表。括号不产生节点，
// 所以 (a AND b) AND c 与 a AND (b AND c) 都摊成 [a b c]；
// OR 内部的 AND 不摊（那不是顶层合取）。
func flattenAnd(e sql.Expr) []sql.Expr {
	if be, ok := e.(*sql.BinaryExpr); ok && be.Op == "AND" {
		return append(flattenAnd(be.Left), flattenAnd(be.Right)...)
	}
	return []sql.Expr{e}
}

// joinAnd 把合取项重新 AND 起来；空列表返回 nil。
func joinAnd(conjuncts []sql.Expr) sql.Expr {
	if len(conjuncts) == 0 {
		return nil
	}
	out := conjuncts[0]
	for _, c := range conjuncts[1:] {
		out = &sql.BinaryExpr{Op: "AND", Left: out, Right: c}
	}
	return out
}

// equalityConjunct 判断一个合取项是不是 col = 字面量（任一顺序），
// 是则返回列下标与字面量值。字面量含一元负号的数字（-5 在
// 表达式里是 UnaryExpr，不是 Literal）。NULL 与 NaN 不算。
func equalityConjunct(e sql.Expr, tbl *storage.Table) (int, sql.Value, bool) {
	be, ok := e.(*sql.BinaryExpr)
	if !ok || be.Op != "=" {
		return 0, sql.Value{}, false
	}
	if colIdx, key, ok := colEqLiteral(be.Left, be.Right, tbl); ok {
		return colIdx, key, true
	}
	return colEqLiteral(be.Right, be.Left, tbl)
}

func colEqLiteral(colSide, litSide sql.Expr, tbl *storage.Table) (int, sql.Value, bool) {
	ref, ok := colSide.(*sql.ColumnRef)
	if !ok {
		return 0, sql.Value{}, false
	}
	colIdx := tbl.ColumnIndex(ref.Name)
	if colIdx < 0 {
		return 0, sql.Value{}, false
	}
	v, ok := literalValue(litSide)
	if !ok || v.IsNull() {
		return 0, sql.Value{}, false
	}
	if v.Kind == sql.KindFloat && math.IsNaN(v.Float) {
		return 0, sql.Value{}, false
	}
	return colIdx, v, true
}

// literalValue 取一个表达式的字面量值：Literal 本身，或
// 一元负号套数字字面量（可多层，如 - -5）。
func literalValue(e sql.Expr) (sql.Value, bool) {
	switch ex := e.(type) {
	case *sql.Literal:
		return ex.Val, true
	case *sql.UnaryExpr:
		if ex.Op != "-" {
			return sql.Value{}, false
		}
		v, ok := literalValue(ex.X)
		if !ok {
			return sql.Value{}, false
		}
		switch v.Kind {
		case sql.KindInt:
			return sql.IntVal(-v.Int), true
		case sql.KindFloat:
			return sql.FloatVal(-v.Float), true
		}
		return sql.Value{}, false
	}
	return sql.Value{}, false
}

// colResolver 把列引用解析到本次查询的表上。
// tables[0] 是 FROM 的表，tables[1]（有 JOIN 时）是 JOIN 的表。
type colResolver struct {
	tables []*storage.Table
}

// resolve 把一个列引用规范化成 "表名.列名"（catalog 里的大小写）。
// 限定列名：表名必须在本次查询里、列必须在该表里。
// 裸列名：必须恰好在一张表里出现；两张表都有时报不明确。
func (r *colResolver) resolve(name string) (string, error) {
	if i := strings.Index(name, "."); i >= 0 {
		t := findTable(r.tables, name[:i])
		if t == nil {
			return "", fmt.Errorf("列 %s 不存在", name)
		}
		ci := t.ColumnIndex(name[i+1:])
		if ci < 0 {
			return "", fmt.Errorf("列 %s 不存在", name)
		}
		return t.Name + "." + t.Cols[ci].Name, nil
	}
	var found *storage.Table
	foundIdx := -1
	count := 0
	for _, t := range r.tables {
		if ci := t.ColumnIndex(name); ci >= 0 {
			count++
			found = t
			foundIdx = ci
		}
	}
	if count == 0 {
		return "", fmt.Errorf("列 %s 不存在", name)
	}
	if count > 1 {
		return "", fmt.Errorf("列 %s 不明确，请用 表名.列名 限定", name)
	}
	return found.Name + "." + found.Cols[foundIdx].Name, nil
}

// tableIndex 返回规范化列名所属表的下标（0 左表、1 右表）。
func (r *colResolver) tableIndex(qualified string) int {
	tpart := qualified[:strings.Index(qualified, ".")]
	for i, t := range r.tables {
		if strings.EqualFold(t.Name, tpart) {
			return i
		}
	}
	return -1
}

// rewriteExpr 深拷贝表达式并把每个列引用改写成规范限定形式，
// 同时返回引用到的表下标集合。列不存在或不明确时返回错误——
// 它同时承担旧 checkColumns 的校验职责。
func rewriteExpr(e sql.Expr, r *colResolver) (sql.Expr, map[int]bool, error) {
	used := map[int]bool{}
	var walk func(sql.Expr) (sql.Expr, error)
	walk = func(e sql.Expr) (sql.Expr, error) {
		switch ex := e.(type) {
		case *sql.ColumnRef:
			q, err := r.resolve(ex.Name)
			if err != nil {
				return nil, err
			}
			used[r.tableIndex(q)] = true
			return &sql.ColumnRef{Name: q}, nil
		case *sql.BinaryExpr:
			l, err := walk(ex.Left)
			if err != nil {
				return nil, err
			}
			rr, err := walk(ex.Right)
			if err != nil {
				return nil, err
			}
			return &sql.BinaryExpr{Op: ex.Op, Left: l, Right: rr}, nil
		case *sql.UnaryExpr:
			x, err := walk(ex.X)
			if err != nil {
				return nil, err
			}
			return &sql.UnaryExpr{Op: ex.Op, X: x}, nil
		case *sql.IsNullExpr:
			x, err := walk(ex.X)
			if err != nil {
				return nil, err
			}
			return &sql.IsNullExpr{X: x, Neg: ex.Neg}, nil
		case *sql.Literal:
			return ex, nil
		default:
			return nil, fmt.Errorf("未知的表达式类型 %T", e)
		}
	}
	out, err := walk(e)
	return out, used, err
}

// Explain 把计划树渲染成一行纯文本，例如：
//
//	IndexScan(table=users, index=idx_age, key=30) -> Filter((age > 20)) -> Project(name) -> Limit(10)
//
// JOIN 的右子树内联在 NestedLoopJoin 的 right= 里，例如：
//
//	SeqScan(table=users) -> Filter((users.age > 20)) -> NestedLoopJoin(right=SeqScan(table=orders), on=(users.id = orders.user_id)) -> Project(users.name, orders.amount)
func Explain(n Node) string {
	switch node := n.(type) {
	case *SeqScanNode:
		return fmt.Sprintf("SeqScan(table=%s)", node.Table)
	case *IndexScanNode:
		return fmt.Sprintf("IndexScan(table=%s, index=%s, key=%s)", node.Table, node.Index, sqlLiteralText(node.Key))
	case *IndexOrderedScanNode:
		return fmt.Sprintf("IndexOrderedScan(table=%s, index=%s)", node.Table, node.Index)
	case *NestedLoopJoinNode:
		return fmt.Sprintf("%s -> NestedLoopJoin(right=%s, on=%s)", Explain(node.Left), Explain(node.Right), node.On.String())
	case *HashJoinNode:
		return fmt.Sprintf("%s -> HashJoin(right=%s, key=%s = %s, on=%s)", Explain(node.Left), Explain(node.Right), node.LeftKey, node.RightKey, node.On.String())
	case *FilterNode:
		return fmt.Sprintf("%s -> Filter(%s)", Explain(node.Child), node.Pred.String())
	case *ProjectNode:
		var cols []string
		for _, item := range node.Items {
			if item.Star {
				cols = append(cols, "*")
			} else {
				cols = append(cols, item.Col)
			}
		}
		return fmt.Sprintf("%s -> Project(%s)", Explain(node.Child), strings.Join(cols, ", "))
	case *SortNode:
		var keys []string
		for _, k := range node.Keys {
			if k.Desc {
				keys = append(keys, k.Col+" DESC")
			} else {
				keys = append(keys, k.Col)
			}
		}
		return fmt.Sprintf("%s -> Sort(%s)", Explain(node.Child), strings.Join(keys, ", "))
	case *LimitNode:
		return fmt.Sprintf("%s -> Limit(%d)", Explain(node.Child), node.N)
	case *CountNode:
		var cols []string
		for _, c := range node.Cols {
			cols = append(cols, "COUNT("+c+")")
		}
		return Explain(node.Child) + " -> " + strings.Join(cols, ", ")
	default:
		return fmt.Sprintf("未知节点 %T", n)
	}
}

// sqlLiteralText 把字面量值渲染回 SQL 文本（字符串加引号并转义）。
func sqlLiteralText(v sql.Value) string {
	return (&sql.Literal{Val: v}).String()
}
