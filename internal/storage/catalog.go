package storage

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"

	"github.com/OL486/minidb/internal/sql"
)

// catalog 是系统表 _tables 的落盘形式：它本身是一棵磁盘 B+ 树，
// 键是小写表名（Str），值是 catalogEntry 序列化后的字节。
// catalog 树的根页号记在数据库头页里（Pager.CatalogRoot）。
// 每张用户表有一棵自己的 B+ 树（键为行号），catalog 条目记下
// 它的根页号与下一个行号，重启时据此重建全部表。
//
// M4 起索引也记在同一棵 catalog 树里：键是 "\x00idx\x00"+小写
// 索引名（表名是标识符、不含 \x00，不会撞），值是 indexEntry。
// 索引树与表树共用 Pager，Sync 时根页号一起写回。
//
// catalogEntry 序列化格式（全部 varint 长度前缀）：
//
//	[表名][nextID uvarint][根页号 uvarint][列数 uvarint]
//	每列：[列名][类型]
//
// indexEntry 序列化格式（全部 varint 长度前缀）：
//
//	[索引名][表名][列名][唯一标记 uvarint（0/1）][根页号 uvarint]
type catalogEntry struct {
	name     string
	nextID   uint64
	rootPage uint32
	cols     []sql.ColumnDef
}

func encodeCatalogEntry(e catalogEntry) []byte {
	var b []byte
	putStr := func(s string) {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	putStr(e.name)
	b = binary.AppendUvarint(b, e.nextID)
	b = binary.AppendUvarint(b, uint64(e.rootPage))
	b = binary.AppendUvarint(b, uint64(len(e.cols)))
	for _, c := range e.cols {
		putStr(c.Name)
		putStr(c.Type)
	}
	return b
}

func decodeCatalogEntry(b []byte) (catalogEntry, error) {
	var e catalogEntry
	getStr := func() (string, error) {
		ln, m := binary.Uvarint(b)
		if m <= 0 {
			return "", fmt.Errorf("长度 varint 无效")
		}
		b = b[m:]
		if uint64(len(b)) < ln {
			return "", fmt.Errorf("要 %d 字节只剩 %d 字节", ln, len(b))
		}
		s := string(b[:ln])
		b = b[ln:]
		return s, nil
	}
	getUvarint := func() (uint64, error) {
		v, m := binary.Uvarint(b)
		if m <= 0 {
			return 0, fmt.Errorf("uvarint 无效")
		}
		b = b[m:]
		return v, nil
	}
	var err error
	if e.name, err = getStr(); err != nil {
		return e, fmt.Errorf("catalog 条目损坏（表名）：%v", err)
	}
	if e.nextID, err = getUvarint(); err != nil {
		return e, fmt.Errorf("catalog 条目损坏（nextID）：%v", err)
	}
	root, err := getUvarint()
	if err != nil {
		return e, fmt.Errorf("catalog 条目损坏（根页号）：%v", err)
	}
	e.rootPage = uint32(root)
	ncols, err := getUvarint()
	if err != nil {
		return e, fmt.Errorf("catalog 条目损坏（列数）：%v", err)
	}
	for i := uint64(0); i < ncols; i++ {
		name, err := getStr()
		if err != nil {
			return e, fmt.Errorf("catalog 条目损坏（第 %d 列名）：%v", i, err)
		}
		typ, err := getStr()
		if err != nil {
			return e, fmt.Errorf("catalog 条目损坏（第 %d 列类型）：%v", i, err)
		}
		e.cols = append(e.cols, sql.ColumnDef{Name: name, Type: typ})
	}
	if len(b) != 0 {
		return e, fmt.Errorf("catalog 条目损坏：尾部多出 %d 字节", len(b))
	}
	return e, nil
}

// indexEntry 是索引的 catalog 条目：重启时据此打开索引树并挂回表上。
type indexEntry struct {
	name     string
	table    string
	col      string
	unique   bool
	rootPage uint32
}

func encodeIndexEntry(e indexEntry) []byte {
	var b []byte
	putStr := func(s string) {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	putStr(e.name)
	putStr(e.table)
	putStr(e.col)
	if e.unique {
		b = binary.AppendUvarint(b, 1)
	} else {
		b = binary.AppendUvarint(b, 0)
	}
	b = binary.AppendUvarint(b, uint64(e.rootPage))
	return b
}

func decodeIndexEntry(b []byte) (indexEntry, error) {
	var e indexEntry
	getStr := func() (string, error) {
		ln, m := binary.Uvarint(b)
		if m <= 0 {
			return "", fmt.Errorf("长度 varint 无效")
		}
		b = b[m:]
		if uint64(len(b)) < ln {
			return "", fmt.Errorf("要 %d 字节只剩 %d 字节", ln, len(b))
		}
		s := string(b[:ln])
		b = b[ln:]
		return s, nil
	}
	getUvarint := func() (uint64, error) {
		v, m := binary.Uvarint(b)
		if m <= 0 {
			return 0, fmt.Errorf("uvarint 无效")
		}
		b = b[m:]
		return v, nil
	}
	var err error
	if e.name, err = getStr(); err != nil {
		return e, fmt.Errorf("索引 catalog 条目损坏（索引名）：%v", err)
	}
	if e.table, err = getStr(); err != nil {
		return e, fmt.Errorf("索引 catalog 条目损坏（表名）：%v", err)
	}
	if e.col, err = getStr(); err != nil {
		return e, fmt.Errorf("索引 catalog 条目损坏（列名）：%v", err)
	}
	uniq, err := getUvarint()
	if err != nil {
		return e, fmt.Errorf("索引 catalog 条目损坏（唯一标记）：%v", err)
	}
	if uniq > 1 {
		return e, fmt.Errorf("索引 catalog 条目损坏：唯一标记为 %d", uniq)
	}
	e.unique = uniq == 1
	root, err := getUvarint()
	if err != nil {
		return e, fmt.Errorf("索引 catalog 条目损坏（根页号）：%v", err)
	}
	e.rootPage = uint32(root)
	if len(b) != 0 {
		return e, fmt.Errorf("索引 catalog 条目损坏：尾部多出 %d 字节", len(b))
	}
	return e, nil
}

// OpenStore 打开一个落盘的 Store：打开 pager，读（或新建）catalog，
// 按 catalog 条目重建全部表。catalog 损坏时直接报错（fail-stop），
// 不猜测恢复——M3 的 WAL 会给出更强的崩溃语义。
func OpenStore(path string) (*Store, error) {
	pager, err := OpenPager(path)
	if err != nil {
		return nil, err
	}
	return openStoreWithPager(pager)
}

// openStoreWithPager 是 OpenStore 的内部版本，供测试注入小页 pager。
func openStoreWithPager(pager *Pager) (*Store, error) {
	s := &Store{tables: make(map[string]*Table), indexes: make(map[string]*Index), pager: pager}
	if pager.CatalogRoot() == 0 {
		cat, err := NewDiskBTree(pager)
		if err != nil {
			pager.Close()
			return nil, err
		}
		s.catalog = cat
		pager.SetCatalogRoot(cat.RootPage())
		if err := pager.Flush(); err != nil {
			pager.Close()
			return nil, err
		}
		return s, nil
	}
	cat, err := OpenDiskBTree(pager, pager.CatalogRoot())
	if err != nil {
		pager.Close()
		return nil, fmt.Errorf("打开 catalog 失败：%v", err)
	}
	s.catalog = cat
	var idxEntries []indexEntry
	for _, kv := range cat.Scan() {
		if kv.Key.Kind == sql.KindStr && strings.HasPrefix(kv.Key.Str, "\x00idx\x00") {
			entry, err := decodeIndexEntry(kv.Val)
			if err != nil {
				pager.Close()
				return nil, err
			}
			idxEntries = append(idxEntries, entry)
			continue
		}
		entry, err := decodeCatalogEntry(kv.Val)
		if err != nil {
			pager.Close()
			return nil, err
		}
		tree, err := OpenDiskBTree(pager, entry.rootPage)
		if err != nil {
			pager.Close()
			return nil, fmt.Errorf("打开表 %s 失败：%v", entry.name, err)
		}
		tbl := &Table{
			Name:     entry.name,
			Cols:     entry.cols,
			btree:    tree,
			nextID:   entry.nextID,
			rootPage: entry.rootPage,
		}
		s.tables[strings.ToLower(entry.name)] = tbl
	}
	if err := cat.Err(); err != nil {
		pager.Close()
		return nil, fmt.Errorf("读 catalog 失败：%v", err)
	}
	// 表重建完再挂索引：索引条目引用的表与列必须存在，否则 fail-stop。
	for _, entry := range idxEntries {
		tbl, ok := s.Table(entry.table)
		if !ok {
			pager.Close()
			return nil, fmt.Errorf("索引 %s 引用的表 %s 不存在", entry.name, entry.table)
		}
		colIdx := tbl.ColumnIndex(entry.col)
		if colIdx < 0 {
			pager.Close()
			return nil, fmt.Errorf("索引 %s 引用的列 %s 在表 %s 里不存在", entry.name, entry.col, entry.table)
		}
		tree, err := OpenDiskBTree(pager, entry.rootPage)
		if err != nil {
			pager.Close()
			return nil, fmt.Errorf("打开索引 %s 失败：%v", entry.name, err)
		}
		ix := &Index{
			Name:     entry.name,
			Table:    tbl.Name,
			Col:      tbl.Cols[colIdx].Name,
			ColIdx:   colIdx,
			Unique:   entry.unique,
			tree:     tree,
			rootPage: entry.rootPage,
		}
		s.indexes[strings.ToLower(entry.name)] = ix
		tbl.indexes = append(tbl.indexes, ix)
	}
	return s, nil
}

// Sync 把全部表的 catalog 条目（根页号、nextID、列定义）与全部
// 索引的条目（根页号、列、唯一标记）写回 catalog 树并刷盘。
// 内存 Store 调用 Sync 是空操作。db 层在每次成功的写语句后
// 调用它，保证进程正常退出后数据完整（M2 验收的落盘语义）。
func (s *Store) Sync() error {
	if s.pager == nil {
		return nil
	}
	// 按键排序写入，保证 catalog 内容确定。
	names := make([]string, 0, len(s.tables))
	for key := range s.tables {
		names = append(names, key)
	}
	sort.Strings(names)
	for _, key := range names {
		tbl := s.tables[key]
		entry := catalogEntry{
			name:     tbl.Name,
			nextID:   tbl.nextID,
			rootPage: tbl.rootPage,
			cols:     tbl.Cols,
		}
		if err := s.catalog.Insert(sql.StrVal(key), encodeCatalogEntry(entry)); err != nil {
			return fmt.Errorf("写 catalog（表 %s）失败：%v", tbl.Name, err)
		}
	}
	idxNames := make([]string, 0, len(s.indexes))
	for key := range s.indexes {
		idxNames = append(idxNames, key)
	}
	sort.Strings(idxNames)
	for _, key := range idxNames {
		ix := s.indexes[key]
		entry := indexEntry{
			name:     ix.Name,
			table:    ix.Table,
			col:      ix.Col,
			unique:   ix.Unique,
			rootPage: ix.rootPage,
		}
		if err := s.catalog.Insert(sql.StrVal(indexCatalogKey(key)), encodeIndexEntry(entry)); err != nil {
			return fmt.Errorf("写 catalog（索引 %s）失败：%v", ix.Name, err)
		}
	}
	s.pager.SetCatalogRoot(s.catalog.RootPage())
	return s.pager.Flush()
}

// Checkpoint 把 WAL 里已提交的页镜像回写主文件并清空 WAL。
// 内存 Store 调用 Checkpoint 是空操作。
func (s *Store) Checkpoint() error {
	if s.pager == nil {
		return nil
	}
	return s.pager.Checkpoint()
}

// Close 刷盘并关闭落盘 Store。内存 Store 调用 Close 是空操作。
func (s *Store) Close() error {
	if s.pager == nil {
		return nil
	}
	if err := s.Sync(); err != nil {
		s.pager.Close()
		return err
	}
	return s.pager.Close()
}
