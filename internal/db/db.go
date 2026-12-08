// Package db 是 minidb 的顶层：一个进程内、单写者的嵌入式数据库。
//
// New() 返回内存库（数据随进程退出而丢）；Open(path) 打开落盘库
// （pager + B+ 树 + catalog + WAL，重启后数据还在）。
// 单把 sync.Mutex 保护全部操作，不支持并发写，读也拿同一把锁，
// 简单正确第一（规划原文）。落盘库在每次成功的写语句后把事务
// 提交进 WAL 并 fsync：凡是 Exec 返回成功的写入，kill -9 后
// 重启必然还在（M3 崩溃语义）；没返回成功的可以整批丢掉。
package db

import (
	"fmt"
	"strings"
	"sync"

	"github.com/OL486/minidb/internal/executor"
	"github.com/OL486/minidb/internal/planner"
	"github.com/OL486/minidb/internal/sql"
	"github.com/OL486/minidb/internal/storage"
)

// DB 是一个数据库（内存或落盘，由构造方式决定）。
type DB struct {
	mu    sync.Mutex
	store *storage.Store
}

// New 返回一个空的内存数据库。
func New() *DB {
	return &DB{store: storage.NewStore()}
}

// Open 打开（或新建）path 处的落盘数据库文件。
// 文件不存在时建新库；存在时读 catalog 重建全部表。
func Open(path string) (*DB, error) {
	store, err := storage.OpenStore(path)
	if err != nil {
		return nil, err
	}
	return &DB{store: store}, nil
}

// Checkpoint 把 WAL 里已提交的数据回写主文件并清空 WAL。
// 平时不需要手动调用：WAL 超阈值与 Close 时会自动做。
// 内存库调用 Checkpoint 是空操作。
func (d *DB) Checkpoint() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.Checkpoint()
}

// Close 刷盘并关闭数据库。内存库调用 Close 是空操作。
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.Close()
}

// Result 是 Exec 的结果：影响的行数与一条人类可读的消息。
type Result struct {
	RowsAffected int
	Message      string
}

// Exec 执行 CREATE TABLE、CREATE INDEX、DROP INDEX 或 INSERT。
// SELECT 请用 Query，EXPLAIN 请用 Explain。
func (d *DB) Exec(text string) (Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stmt, err := sql.Parse(text)
	if err != nil {
		return Result{}, err
	}
	switch s := stmt.(type) {
	case *sql.CreateTableStmt:
		if err := d.store.CreateTable(s.Table, s.Cols); err != nil {
			return Result{}, err
		}
		return Result{Message: fmt.Sprintf("表 %s 已创建", s.Table)}, nil
	case *sql.CreateIndexStmt:
		if err := d.store.CreateIndex(s.Name, s.Table, s.Col, s.Unique); err != nil {
			return Result{}, err
		}
		if s.Unique {
			return Result{Message: fmt.Sprintf("唯一索引 %s 已创建（表 %s，列 %s）", s.Name, s.Table, s.Col)}, nil
		}
		return Result{Message: fmt.Sprintf("索引 %s 已创建（表 %s，列 %s）", s.Name, s.Table, s.Col)}, nil
	case *sql.DropIndexStmt:
		if err := d.store.DropIndex(s.Name); err != nil {
			return Result{}, err
		}
		return Result{Message: fmt.Sprintf("索引 %s 已删除", s.Name)}, nil
	case *sql.InsertStmt:
		n, err := d.insert(s)
		if err != nil {
			return Result{}, err
		}
		// 落盘库：整批插入后刷盘（catalog 记 nextID 与根页号，
		// 数据页随 Flush 一起落盘）。内存库 Sync 是空操作。
		if err := d.store.Sync(); err != nil {
			return Result{}, fmt.Errorf("刷盘失败：%v", err)
		}
		return Result{RowsAffected: n, Message: fmt.Sprintf("插入 %d 行", n)}, nil
	case *sql.SelectStmt:
		return Result{}, fmt.Errorf("SELECT 返回行集，请用 Query 执行")
	case *sql.ExplainStmt:
		return Result{}, fmt.Errorf("EXPLAIN 返回计划文本，请用 Explain 执行")
	default:
		return Result{}, fmt.Errorf("不支持的语句 %T", stmt)
	}
}

// insert 执行 INSERT：解析列列表、校验行长度与列类型、逐行写入。
func (d *DB) insert(s *sql.InsertStmt) (int, error) {
	tbl, ok := d.store.Table(s.Table)
	if !ok {
		return 0, fmt.Errorf("表 %s 不存在", s.Table)
	}
	// 确定每列要插到哪一列：没写列列表就是按建表顺序插全部列。
	var colIdx []int
	if len(s.Cols) == 0 {
		for i := range tbl.Cols {
			colIdx = append(colIdx, i)
		}
	} else {
		seen := make(map[int]bool, len(s.Cols))
		for _, name := range s.Cols {
			i := tbl.ColumnIndex(name)
			if i < 0 {
				return 0, fmt.Errorf("表 %s 没有列 %s", s.Table, name)
			}
			if seen[i] {
				return 0, fmt.Errorf("列 %s 在 INSERT 里出现了两次", name)
			}
			seen[i] = true
			colIdx = append(colIdx, i)
		}
	}
	// 先全量构建所有行，再整批校验（页容量、索引键、唯一性），
	// 最后逐行写入：任何一行不合法时一行都不写，保证语句级
	// 原子性（WAL 的崩溃原子性管「提交后不丢」，这里管
	// 「报错时不写一半」）。
	rows := make([][]sql.Value, 0, len(s.Rows))
	for _, exprs := range s.Rows {
		if len(exprs) != len(colIdx) {
			return 0, fmt.Errorf("表 %s 这次插入 %d 列，但给了 %d 个值", s.Table, len(colIdx), len(exprs))
		}
		row := make([]sql.Value, len(tbl.Cols))
		for j := range row {
			row[j] = sql.Null()
		}
		for j, e := range exprs {
			lit, ok := e.(*sql.Literal)
			if !ok {
				return 0, fmt.Errorf("INSERT 的值必须是字面量")
			}
			v, err := checkValue(lit.Val, tbl.Cols[colIdx[j]].Type)
			if err != nil {
				return 0, fmt.Errorf("列 %s：%v", tbl.Cols[colIdx[j]].Name, err)
			}
			row[colIdx[j]] = v
		}
		rows = append(rows, row)
	}
	if err := tbl.ValidateBatch(rows); err != nil {
		return 0, err
	}
	for _, row := range rows {
		if _, err := tbl.Insert(row); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// checkValue 按列类型校验一个值：NULL 任何列都接受；
// INT 列只接受整数；FLOAT 列接受整数（提升为浮点）或浮点；
// TEXT 列只接受字符串；BOOL 列只接受布尔。类型不对返回错误，不猜测转换。
func checkValue(v sql.Value, colType string) (sql.Value, error) {
	if v.IsNull() {
		return v, nil
	}
	switch colType {
	case "INT":
		if v.Kind != sql.KindInt {
			return sql.Value{}, fmt.Errorf("需要 INT，得到 %s", v.String())
		}
		return v, nil
	case "FLOAT":
		if v.Kind == sql.KindInt {
			return sql.FloatVal(float64(v.Int)), nil
		}
		if v.Kind != sql.KindFloat {
			return sql.Value{}, fmt.Errorf("需要 FLOAT，得到 %s", v.String())
		}
		return v, nil
	case "TEXT":
		if v.Kind != sql.KindStr {
			return sql.Value{}, fmt.Errorf("需要 TEXT，得到 %s", v.String())
		}
		return v, nil
	case "BOOL":
		if v.Kind != sql.KindBool {
			return sql.Value{}, fmt.Errorf("需要 BOOL，得到 %s", v.String())
		}
		return v, nil
	default:
		return sql.Value{}, fmt.Errorf("未知的列类型 %q", colType)
	}
}

// Query 执行 SELECT，返回行、列名。非 SELECT 语句返回错误。
func (d *DB) Query(text string) ([][]sql.Value, []string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stmt, err := sql.Parse(text)
	if err != nil {
		return nil, nil, err
	}
	sel, ok := stmt.(*sql.SelectStmt)
	if !ok {
		return nil, nil, fmt.Errorf("Query 只接受 SELECT 语句，得到 %T", stmt)
	}
	node, cols, err := planner.Plan(sel, d.store)
	if err != nil {
		return nil, nil, err
	}
	op, err := executor.Build(node, d.store)
	if err != nil {
		return nil, nil, err
	}
	rows, err := executor.Execute(op)
	if err != nil {
		return nil, nil, err
	}
	return rows, cols, nil
}

// Explain 返回 SELECT 的执行计划文本。接受 SELECT 本身或
// EXPLAIN SELECT（两者等价）。
func (d *DB) Explain(text string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	stmt, err := sql.Parse(text)
	if err != nil {
		return "", err
	}
	var sel *sql.SelectStmt
	switch s := stmt.(type) {
	case *sql.SelectStmt:
		sel = s
	case *sql.ExplainStmt:
		sel = s.Select
	default:
		return "", fmt.Errorf("Explain 只接受 SELECT 或 EXPLAIN SELECT 语句")
	}
	node, _, err := planner.Plan(sel, d.store)
	if err != nil {
		return "", err
	}
	return planner.Explain(node), nil
}

// Tables 返回全部表名（按字母序）。
func (d *DB) Tables() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.store.Tables()
}

// Schema 返回一张表的列定义。表不存在时 ok 为 false。
func (d *DB) Schema(table string) ([]sql.ColumnDef, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	tbl, ok := d.store.Table(table)
	if !ok {
		return nil, false
	}
	cols := make([]sql.ColumnDef, len(tbl.Cols))
	copy(cols, tbl.Cols)
	return cols, true
}

// IndexInfo 是一个二级索引的公开描述（供 CLI 的 .schema / .indexes 用）。
type IndexInfo struct {
	Name   string
	Table  string
	Col    string
	Unique bool
}

// Indexes 返回一张表上的全部索引（建索引顺序）。表不存在时 ok 为 false。
func (d *DB) Indexes(table string) ([]IndexInfo, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	tbl, ok := d.store.Table(table)
	if !ok {
		return nil, false
	}
	var out []IndexInfo
	for _, ix := range tbl.Indexes() {
		out = append(out, IndexInfo{Name: ix.Name, Table: ix.Table, Col: ix.Col, Unique: ix.Unique})
	}
	return out, true
}

// FormatRows 把查询结果格式化成人类可读的文本：
// 列名用 " | " 连接一行，行也一样，末尾一行 "(N rows)"。
// 空结果也打印列名行与 "(0 rows)"。
func FormatRows(cols []string, rows [][]sql.Value) string {
	var b strings.Builder
	b.WriteString(strings.Join(cols, " | "))
	b.WriteString("\n")
	for _, row := range rows {
		parts := make([]string, len(row))
		for i, v := range row {
			parts[i] = v.String()
		}
		b.WriteString(strings.Join(parts, " | "))
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "(%d rows)\n", len(rows))
	return b.String()
}
