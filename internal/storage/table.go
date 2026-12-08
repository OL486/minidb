package storage

import (
	"fmt"
	"sort"
	"strings"

	"github.com/OL486/minidb/internal/sql"
)

// Table 是一张表：列定义 + 一个以行号为键的 B-tree，
// 值是 EncodeRow 序列化后的行。内存表用 MemBTree，落盘表用
// DiskBTree，两者实现同一个 BTree 接口，Table 的接口不变。
// M4 起表上可以挂二级索引（indexes，见 index.go），
// Insert 同步维护全部索引。
type Table struct {
	Name     string
	Cols     []sql.ColumnDef
	btree    BTree
	nextID   uint64
	rootPage uint32 // 落盘表的 B+ 树根页号；内存表为 0
	indexes  []*Index
}

// NewTable 创建一张空表。
func NewTable(name string, cols []sql.ColumnDef) *Table {
	return &Table{Name: name, Cols: cols, btree: NewMemBTree(), nextID: 1}
}

// ColumnIndex 按列名找列下标。列名不区分大小写；限定列名 a.b
// 按 '.' 后的部分匹配。找不到返回 -1。
func (t *Table) ColumnIndex(name string) int {
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	for i, c := range t.Cols {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

// ColumnNames 返回全部列名（建表顺序）。
func (t *Table) ColumnNames() []string {
	names := make([]string, len(t.Cols))
	for i, c := range t.Cols {
		names[i] = c.Name
	}
	return names
}

// ValidateRow 校验一行将来以行号 nextID+offset 插入时放不放得下，
// 不写入。内存表没有页容量限制，恒通过。
func (t *Table) ValidateRow(row []sql.Value, offset int) error {
	if len(row) != len(t.Cols) {
		return fmt.Errorf("表 %s 有 %d 列，但插入了 %d 个值", t.Name, len(t.Cols), len(row))
	}
	if dt, ok := t.btree.(*DiskBTree); ok {
		return dt.ValidateEntry(sql.IntVal(int64(t.nextID)+int64(offset)), EncodeRow(row))
	}
	return nil
}

// Insert 插入一行，返回行号。行长度必须与列数一致。
// 落盘表在 B+ 树分裂换根时同步 rootPage（catalog 靠它找树）。
// 表上的每个索引同步写入该行；唯一性已由 ValidateBatch 在
// 整批写入前校验过，这里索引写入再查一遍作兜底。写入中途
// IO 出错时内存里可能留下部分状态（与 M3 的已知限制同一类：
// 未 Sync 的写入崩溃即丢，落盘一致性由 WAL 保证）。
func (t *Table) Insert(row []sql.Value) (uint64, error) {
	if len(row) != len(t.Cols) {
		return 0, fmt.Errorf("表 %s 有 %d 列，但插入了 %d 个值", t.Name, len(t.Cols), len(row))
	}
	id := t.nextID
	t.nextID++
	if err := t.btree.Insert(sql.IntVal(int64(id)), EncodeRow(row)); err != nil {
		return 0, err
	}
	if dt, ok := t.btree.(*DiskBTree); ok {
		t.rootPage = dt.RootPage()
	}
	for _, ix := range t.indexes {
		if err := ix.insert(id, row[ix.ColIdx]); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// GetRow 按行号取一行（解码后）。行号不存在时 ok 为 false。
// 落盘表走 B+ 树点查（O(log n)），是 M4 IndexScan 的地基。
func (t *Table) GetRow(id uint64) ([]sql.Value, bool, error) {
	raw, ok := t.btree.Get(sql.IntVal(int64(id)))
	if !ok {
		if dt, isDisk := t.btree.(*DiskBTree); isDisk && dt.Err() != nil {
			return nil, false, fmt.Errorf("表 %s 点查行号 %d 失败：%v", t.Name, id, dt.Err())
		}
		return nil, false, nil
	}
	row, err := DecodeRow(raw)
	if err != nil {
		return nil, false, fmt.Errorf("表 %s 行号 %d 解码失败：%v", t.Name, id, err)
	}
	return row, true, nil
}

// Scan 按行号升序返回全部行（解码后）。
func (t *Table) Scan() ([][]sql.Value, error) {
	entries, err := t.scanEntries()
	if err != nil {
		return nil, err
	}
	rows := make([][]sql.Value, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, e.row)
	}
	return rows, nil
}

// RowCount 返回行数。
func (t *Table) RowCount() int { return t.btree.Len() }

// Store 是 catalog：表名到表的映射。表名不区分大小写。
// NewStore 是纯内存版；OpenStore（catalog.go）是落盘版，
// catalog 写进系统表 _tables 的 B+ 树，接口保持不变。
type Store struct {
	tables  map[string]*Table
	indexes map[string]*Index // 索引名（小写）到索引；表上的索引另挂在 Table.indexes
	pager   *Pager            // 落盘版非 nil
	catalog *DiskBTree        // 落盘版的 _tables 树
}

// NewStore 返回一个空 catalog。
func NewStore() *Store {
	return &Store{tables: make(map[string]*Table), indexes: make(map[string]*Index)}
}

// CreateTable 建表。表已存在、零列、列名重复时返回错误。
// 落盘版会分配该表的 B+ 树根页并立即 Sync catalog，
// 保证建表在进程退出后仍然存在。
func (s *Store) CreateTable(name string, cols []sql.ColumnDef) error {
	key := strings.ToLower(name)
	if _, ok := s.tables[key]; ok {
		return fmt.Errorf("表 %s 已存在", name)
	}
	if len(cols) == 0 {
		return fmt.Errorf("表 %s 至少要有一列", name)
	}
	seen := make(map[string]bool, len(cols))
	for _, c := range cols {
		lower := strings.ToLower(c.Name)
		if seen[lower] {
			return fmt.Errorf("表 %s 的列 %s 重复", name, c.Name)
		}
		seen[lower] = true
	}
	if s.pager == nil {
		s.tables[key] = NewTable(name, cols)
		return nil
	}
	tree, err := NewDiskBTree(s.pager)
	if err != nil {
		return fmt.Errorf("建表 %s 失败：%v", name, err)
	}
	s.tables[key] = &Table{
		Name:     name,
		Cols:     cols,
		btree:    tree,
		nextID:   1,
		rootPage: tree.RootPage(),
	}
	return s.Sync()
}

// Table 按表名查找。表名不区分大小写。
func (s *Store) Table(name string) (*Table, bool) {
	t, ok := s.tables[strings.ToLower(name)]
	return t, ok
}

// Tables 返回全部表名（按字母序）。
func (s *Store) Tables() []string {
	names := make([]string, 0, len(s.tables))
	for _, t := range s.tables {
		names = append(names, t.Name)
	}
	sort.Strings(names)
	return names
}
