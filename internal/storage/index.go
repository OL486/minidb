package storage

import (
	"fmt"
	"math"
	"strings"

	"github.com/OL486/minidb/internal/sql"
)

// Index 是二级索引（M4）：一棵以复合键 (列值, 行号) 为键的 B-tree，
// 值为空——行号编码在键的尾部（见 indexkey.go 的保序编码）。
// 内存索引的树是 MemBTree，落盘索引的树是 DiskBTree，与表共用
// 同一个 Pager，所以 WAL 崩溃语义对索引同样成立：索引页与数据页
// 在同一个事务帧里提交，kill -9 后要么都在要么都不在。
type Index struct {
	Name   string // 索引名（建索引时写的原样）
	Table  string // 所属表名
	Col    string // 索引列名（表定义里的原样）
	ColIdx int    // 索引列在表中的下标
	Unique bool   // 是否唯一索引（NULL 不参与唯一性，与 SQLite 一致）

	tree     BTree
	rootPage uint32 // 落盘索引的 B+ 树根页号；内存索引为 0
}

// RootPage 返回落盘索引树的根页号（内存索引为 0）。
func (ix *Index) RootPage() uint32 { return ix.rootPage }

// prefixRange 返回列值 v 的复合键范围 [lo, hi)：
// lo 是 v 的编码前缀补 8 字节零行号，hi 是前缀的后继串。
// 前缀编码是前缀自由的，所以范围内恰好是列值与 v 相等的键。
func prefixRange(v sql.Value) (lo, hi sql.Value) {
	prefix := IndexKeyPrefix(v)
	lo = sql.StrVal(prefix + string(make([]byte, 8)))
	b := []byte(prefix)
	i := len(b) - 1
	for i >= 0 && b[i] == 0xFF {
		i--
	}
	if i < 0 {
		// 前缀全是 0xFF 时没有后继串；本编码的首字节 ≤ 0x03，
		// 不会走到这里。兜底用前缀加一个 0xFF 字节的串作上界。
		return lo, sql.StrVal(prefix + "\xff")
	}
	b[i]++
	return lo, sql.StrVal(string(b[:i+1]))
}

// Lookup 返回列值等于 v 的全部行号（升序）。v 为 NULL 时返回
// 全部 NULL 行的行号（索引里存了 NULL 键；规划层不会用它查
// `= NULL`，那是 IS NULL 的事，但唯一性检查与完整性校验要用）。
func (ix *Index) Lookup(v sql.Value) ([]uint64, error) {
	lo, hi := prefixRange(v)
	kvs := ix.tree.RangeScan(lo, hi)
	if dt, ok := ix.tree.(*DiskBTree); ok && dt.Err() != nil {
		return nil, fmt.Errorf("索引 %s 查找失败：%v", ix.Name, dt.Err())
	}
	ids := make([]uint64, 0, len(kvs))
	for _, kv := range kvs {
		id, ok := DecodeIndexRowID(kv.Key)
		if !ok {
			return nil, fmt.Errorf("索引 %s 损坏：键 %q 解不出行号", ix.Name, kv.Key.String())
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// OrderedRowIDs 返回全部行号，按 (列值, 行号) 升序——
// 即 ORDER BY 该列 ASC 且同值按行号的顺序。
func (ix *Index) OrderedRowIDs() ([]uint64, error) {
	kvs := ix.tree.Scan()
	if dt, ok := ix.tree.(*DiskBTree); ok && dt.Err() != nil {
		return nil, fmt.Errorf("索引 %s 扫描失败：%v", ix.Name, dt.Err())
	}
	ids := make([]uint64, 0, len(kvs))
	for _, kv := range kvs {
		id, ok := DecodeIndexRowID(kv.Key)
		if !ok {
			return nil, fmt.Errorf("索引 %s 损坏：键 %q 解不出行号", ix.Name, kv.Key.String())
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// Len 返回索引条目数（应等于表行数）。
func (ix *Index) Len() int { return ix.tree.Len() }

// validateKey 校验一个列值编成的索引键放不放得进索引树（不写入）。
// 内存索引没有页容量限制，恒通过。键长只取决于列值（行号恒 8 字节）。
func (ix *Index) validateKey(v sql.Value) error {
	if dt, ok := ix.tree.(*DiskBTree); ok {
		if err := dt.ValidateEntry(EncodeIndexKey(v, 0), nil); err != nil {
			return fmt.Errorf("索引 %s：列 %s 的值 %s 过长，索引键放不进页（不支持溢出页）", ix.Name, ix.Col, v.String())
		}
	}
	return nil
}

// insert 把一行写进索引。调用方须先做唯一性校验（ValidateBatch）；
// 这里再查一遍唯一性作兜底，冲突时返回错误。
func (ix *Index) insert(rowID uint64, v sql.Value) error {
	if ix.Unique && !v.IsNull() {
		ids, err := ix.Lookup(v)
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			return fmt.Errorf("唯一索引 %s 冲突：列 %s 已有值 %s", ix.Name, ix.Col, v.String())
		}
	}
	if err := ix.tree.Insert(EncodeIndexKey(v, rowID), nil); err != nil {
		return fmt.Errorf("索引 %s 写入失败：%v", ix.Name, err)
	}
	if dt, ok := ix.tree.(*DiskBTree); ok {
		ix.rootPage = dt.RootPage()
	}
	return nil
}

// Indexes 返回表上的全部索引（建索引顺序）。
func (t *Table) Indexes() []*Index {
	out := make([]*Index, len(t.indexes))
	copy(out, t.indexes)
	return out
}

// IndexOn 返回建在第 colIdx 列上的第一个索引，没有时返回 nil。
func (t *Table) IndexOn(colIdx int) *Index {
	for _, ix := range t.indexes {
		if ix.ColIdx == colIdx {
			return ix
		}
	}
	return nil
}

// ValidateBatch 校验一整批将要插入的行：行宽与页容量（逐行
// ValidateRow）、NaN 拒绝、每个唯一索引的冲突（批内重复与
// 与已有数据的重复都查）。全部通过才允许逐行 Insert，
// 保证语句级原子性：校验失败时一行都不写。
func (t *Table) ValidateBatch(rows [][]sql.Value) error {
	for i, row := range rows {
		if err := t.ValidateRow(row, i); err != nil {
			return err
		}
		for _, v := range row {
			if v.Kind == sql.KindFloat && math.IsNaN(v.Float) {
				return fmt.Errorf("表 %s：NaN 不是合法的 FLOAT 值", t.Name)
			}
		}
		for _, ix := range t.indexes {
			if err := ix.validateKey(row[ix.ColIdx]); err != nil {
				return err
			}
		}
	}
	for _, ix := range t.indexes {
		if !ix.Unique {
			continue
		}
		seen := make(map[string]bool, len(rows))
		for _, row := range rows {
			v := row[ix.ColIdx]
			if v.IsNull() {
				continue // NULL 不参与唯一性（与 SQLite 一致）
			}
			prefix := IndexKeyPrefix(v)
			if seen[prefix] {
				return fmt.Errorf("唯一索引 %s 冲突：列 %s 在本次插入里有重复值 %s", ix.Name, ix.Col, v.String())
			}
			seen[prefix] = true
			ids, err := ix.Lookup(v)
			if err != nil {
				return err
			}
			if len(ids) > 0 {
				return fmt.Errorf("唯一索引 %s 冲突：列 %s 已有值 %s", ix.Name, ix.Col, v.String())
			}
		}
	}
	return nil
}

// IndexLookupRows 返回索引列等于 v 的全部行（行号升序）。
// 索引指向的行不存在说明索引与表不一致，按损坏报错。
func (t *Table) IndexLookupRows(ix *Index, v sql.Value) ([][]sql.Value, error) {
	ids, err := ix.Lookup(v)
	if err != nil {
		return nil, err
	}
	return t.rowsByIDs(ix, ids)
}

// IndexOrderedRows 返回全部行，按 (索引列值, 行号) 升序。
//
// 实现不用逐行 GetRow 回表：GetRow 每次都要重新下降 B+ 树
// 并解码沿途节点，10 万行就是 10 万次下降（M5 基准实测
// 约 3 秒）。这里一次全表扫描把行按行号建映射，再按索引序
// 取出重排，成本与 SeqScan 同量级。索引指向不存在的行号
// 说明索引与表不一致，按损坏报错。
func (t *Table) IndexOrderedRows(ix *Index) ([][]sql.Value, error) {
	ids, err := ix.OrderedRowIDs()
	if err != nil {
		return nil, err
	}
	entries, err := t.scanEntries()
	if err != nil {
		return nil, err
	}
	byID := make(map[uint64][]sql.Value, len(entries))
	for _, e := range entries {
		byID[e.id] = e.row
	}
	rows := make([][]sql.Value, len(ids))
	for i, id := range ids {
		row, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("索引 %s 损坏：行号 %d 在表 %s 里不存在", ix.Name, id, t.Name)
		}
		rows[i] = row
	}
	return rows, nil
}

func (t *Table) rowsByIDs(ix *Index, ids []uint64) ([][]sql.Value, error) {
	rows := make([][]sql.Value, 0, len(ids))
	for _, id := range ids {
		row, ok, err := t.GetRow(id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("索引 %s 损坏：行号 %d 在表 %s 里不存在", ix.Name, id, t.Name)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// rowEntry 是一行与其行号，供建索引回填用。
type rowEntry struct {
	id  uint64
	row []sql.Value
}

// scanEntries 按行号升序返回全部行（含行号）。
func (t *Table) scanEntries() ([]rowEntry, error) {
	kvs := t.btree.Scan()
	if dt, ok := t.btree.(*DiskBTree); ok && dt.Err() != nil {
		return nil, fmt.Errorf("表 %s 扫描失败：%v", t.Name, dt.Err())
	}
	out := make([]rowEntry, 0, len(kvs))
	for _, kv := range kvs {
		if kv.Key.Kind != sql.KindInt {
			return nil, fmt.Errorf("表 %s 损坏：行键不是整数", t.Name)
		}
		row, err := DecodeRow(kv.Val)
		if err != nil {
			return nil, fmt.Errorf("表 %s 行号 %d 解码失败：%v", t.Name, kv.Key.Int, err)
		}
		out = append(out, rowEntry{id: uint64(kv.Key.Int), row: row})
	}
	return out, nil
}

// CreateIndex 在表的一列上建二级索引并回填已有数据。
// 索引名全库唯一（不区分大小写）；同一列可建多个索引（不同名）。
// 回填失败（唯一冲突、键过长）时不留下半个索引：树建好并填满
// 之后才注册进 catalog。落盘版回填失败时已分配的页不回收
// （与删除不回收空间同一取舍，见 docs/01-storage-format.md）。
func (s *Store) CreateIndex(name, table, col string, unique bool) error {
	key := strings.ToLower(name)
	if _, ok := s.indexes[key]; ok {
		return fmt.Errorf("索引 %s 已存在", name)
	}
	tbl, ok := s.Table(table)
	if !ok {
		return fmt.Errorf("表 %s 不存在", table)
	}
	colIdx := tbl.ColumnIndex(col)
	if colIdx < 0 {
		return fmt.Errorf("表 %s 没有列 %s", table, col)
	}
	ix := &Index{
		Name:   name,
		Table:  tbl.Name,
		Col:    tbl.Cols[colIdx].Name,
		ColIdx: colIdx,
		Unique: unique,
	}
	if s.pager == nil {
		ix.tree = NewMemBTree()
	} else {
		tree, err := NewDiskBTree(s.pager)
		if err != nil {
			return fmt.Errorf("建索引 %s 失败：%v", name, err)
		}
		ix.tree = tree
		ix.rootPage = tree.RootPage()
	}
	entries, err := tbl.scanEntries()
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		v := e.row[colIdx]
		if err := ix.validateKey(v); err != nil {
			return err
		}
		if unique && !v.IsNull() {
			prefix := IndexKeyPrefix(v)
			if seen[prefix] {
				return fmt.Errorf("唯一索引 %s 建不了：列 %s 已有重复值 %s", name, ix.Col, v.String())
			}
			seen[prefix] = true
		}
		if err := ix.tree.Insert(EncodeIndexKey(v, e.id), nil); err != nil {
			return fmt.Errorf("建索引 %s 回填失败：%v", name, err)
		}
	}
	if dt, ok := ix.tree.(*DiskBTree); ok {
		ix.rootPage = dt.RootPage()
	}
	if s.indexes == nil {
		s.indexes = make(map[string]*Index)
	}
	s.indexes[key] = ix
	tbl.indexes = append(tbl.indexes, ix)
	return s.Sync()
}

// DropIndex 按名删除一个二级索引。落盘版立即把 catalog 条目删掉
// 并刷盘；索引树的页不回收（与删除不回收空间同一取舍）。
func (s *Store) DropIndex(name string) error {
	key := strings.ToLower(name)
	ix, ok := s.indexes[key]
	if !ok {
		return fmt.Errorf("索引 %s 不存在", name)
	}
	if tbl, ok := s.Table(ix.Table); ok {
		kept := tbl.indexes[:0]
		for _, other := range tbl.indexes {
			if other != ix {
				kept = append(kept, other)
			}
		}
		tbl.indexes = kept
	}
	delete(s.indexes, key)
	if s.pager != nil {
		s.catalog.Delete(sql.StrVal(indexCatalogKey(key)))
		s.pager.SetCatalogRoot(s.catalog.RootPage())
		return s.pager.Flush()
	}
	return nil
}

// Index 按名查找索引。索引名不区分大小写。
func (s *Store) Index(name string) (*Index, bool) {
	ix, ok := s.indexes[strings.ToLower(name)]
	return ix, ok
}

// indexCatalogKey 是索引在 catalog 树里的键：
// 以 \x00 开头，与表名键（标识符，不含 \x00）不会撞。
func indexCatalogKey(lowerName string) string {
	return "\x00idx\x00" + lowerName
}
