package sql

import (
	"fmt"
	"strings"
)

// Stmt 是 SQL 语句的根接口。
type Stmt interface {
	stmt()
}

// ColumnDef 是一列的定义：列名与声明类型。
// Type 规范化为 "INT"、"FLOAT"、"TEXT"、"BOOL" 四种之一。
type ColumnDef struct {
	Name string
	Type string
}

// CreateTableStmt 是 CREATE TABLE 语句。
type CreateTableStmt struct {
	Table string
	Cols  []ColumnDef
}

func (*CreateTableStmt) stmt() {}

// InsertStmt 是 INSERT INTO 语句。Cols 为空表示按建表顺序插入全部列。
// Rows 的每个表达式必须是字面量（解析器保证）。
type InsertStmt struct {
	Table string
	Cols  []string
	Rows  [][]Expr
}

func (*InsertStmt) stmt() {}

// SelectItem 是 SELECT 列表中的一项：星号、一列，或 COUNT 聚合。
// Col 与 CountCol 可以是限定列名（表.列）。StarTable 非空时是
// 表.*（只展开该表的列），此时 Star 为 true。
type SelectItem struct {
	Star      bool   // SELECT * 或 表.*
	StarTable string // 表.* 里的表名；空表示 *
	Col       string // 普通列名（可带表限定）
	Count     bool   // COUNT(...)
	CountCol  string // "*" 或列名（可带表限定）
}

// OrderTerm 是 ORDER BY 中的一项。
type OrderTerm struct {
	Col  string
	Desc bool
}

// JoinClause 是 JOIN 子句（内连接）：JOIN 表 ON 表达式。
// 只支持连接两张表，不支持表别名（M5）。
type JoinClause struct {
	Table string
	On    Expr
}

// SelectStmt 是 SELECT 语句。Limit 为 -1 表示没有 LIMIT。
type SelectStmt struct {
	Cols    []SelectItem
	Table   string
	Join    *JoinClause
	Where   Expr
	OrderBy []OrderTerm
	Limit   int
}

func (*SelectStmt) stmt() {}

// CreateIndexStmt 是 CREATE [UNIQUE] INDEX 语句：在一张表的一列上建
// 二级索引。索引名在全库范围内唯一（不区分大小写）。
type CreateIndexStmt struct {
	Name   string
	Table  string
	Col    string
	Unique bool
}

func (*CreateIndexStmt) stmt() {}

// DropIndexStmt 是 DROP INDEX 语句：按索引名删除一个二级索引。
type DropIndexStmt struct {
	Name string
}

func (*DropIndexStmt) stmt() {}

// ExplainStmt 是 EXPLAIN SELECT 语句：只返回执行计划文本，不执行查询。
type ExplainStmt struct {
	Select *SelectStmt
}

func (*ExplainStmt) stmt() {}

// Expr 是表达式接口。
type Expr interface {
	expr()
	// String 把表达式还原成 SQL 文本（用于 Explain 与错误信息）。
	String() string
}

// BinaryExpr 是二元表达式：比较、逻辑、算术。
type BinaryExpr struct {
	Op    string // "=", "!=", "<", "<=", ">", ">=", "AND", "OR", "+", "-", "*", "/"
	Left  Expr
	Right Expr
}

func (*BinaryExpr) expr() {}

// String 还原二元表达式。
func (e *BinaryExpr) String() string {
	return "(" + e.Left.String() + " " + e.Op + " " + e.Right.String() + ")"
}

// UnaryExpr 是一元表达式：一元负号或 NOT。
type UnaryExpr struct {
	Op string // "-" 或 "NOT"
	X  Expr
}

func (*UnaryExpr) expr() {}

// String 还原一元表达式。
func (e *UnaryExpr) String() string {
	if e.Op == "NOT" {
		return "(NOT " + e.X.String() + ")"
	}
	return "(-" + e.X.String() + ")"
}

// IsNullExpr 是 IS [NOT] NULL 表达式。
type IsNullExpr struct {
	X   Expr
	Neg bool // true 表示 IS NOT NULL
}

func (*IsNullExpr) expr() {}

// String 还原 IS NULL 表达式。
func (e *IsNullExpr) String() string {
	if e.Neg {
		return "(" + e.X.String() + " IS NOT NULL)"
	}
	return "(" + e.X.String() + " IS NULL)"
}

// ColumnRef 是列引用。
type ColumnRef struct {
	Name string
}

func (*ColumnRef) expr() {}

// String 还原列引用。
func (e *ColumnRef) String() string { return e.Name }

// Literal 是字面量。
type Literal struct {
	Val Value
}

func (*Literal) expr() {}

// String 还原字面量：字符串加单引号，单引号本身转义为两个单引号。
func (e *Literal) String() string {
	if e.Val.Kind == KindStr {
		return "'" + strings.ReplaceAll(e.Val.Str, "'", "''") + "'"
	}
	return e.Val.String()
}

// ParseError 是解析失败的错误，带行列与源码摘录。
// 格式参考 minilang 的 diag：先一行“第 X 行第 Y 列：原因”，
// 再一行源码，最后是一行指向出错位置的 ^。
type ParseError struct {
	Line int
	Col  int
	Msg  string
	Src  string // 出错行的源码（不含换行）
}

// Error 实现 error 接口。
func (e *ParseError) Error() string {
	if e.Src == "" {
		return fmt.Sprintf("第 %d 行第 %d 列：%s", e.Line, e.Col, e.Msg)
	}
	return fmt.Sprintf("第 %d 行第 %d 列：%s\n%s\n%s^", e.Line, e.Col, e.Msg, e.Src, strings.Repeat(" ", e.Col-1))
}
