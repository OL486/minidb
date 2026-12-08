package storage

import (
	"encoding/binary"
	"fmt"

	"github.com/OL486/minidb/internal/sql"
)

// 磁盘 B+ 树节点页格式（页大小见 Pager，默认 4096）：
//
//	[0]     节点类型：1 = 叶节点，2 = 内节点
//	[1:3]   键数 uint16 大端
//	[3:7]   下一叶页号 uint32 大端（仅叶节点，0 = 链表尾）
//	[7:16]  保留，全零
//	[16:]   节点体
//
// 叶节点体：每条记录依次为
// [键长 varint][键字节][值长 varint][值字节][标志 1 字节，bit0=已删除]。
// 内节点体：先 (键数+1) 个子页号（uint32 大端），再逐个
// [键长 varint][键字节]。内节点键 keys[i] 是 children[i+1] 子树的最小键。
//
// 键字节是 EncodeValue 的输出，排序一律解码后用 sql.Compare 比较。
// 节点按字节数判满：序列化后超过页大小就分裂（一分为二，中间键上提；
// 叶分裂时上提的是右叶的最小键，键本身在右叶保留一份）。
// 删除只做墓碑标记（标志 bit0），不做合并与空间回收——
// 这是规划明确写进不做清单的取舍，删除后的空间不回收。
// 单条记录必须能放进一个空叶节点，不支持溢出页：
// 超限的 Insert 返回错误而不是写坏页。
const (
	nodeLeaf     = 1
	nodeInternal = 2
	nodeHdrSize  = 16
	flagDeleted  = 1
)

// node 是 B+ 树节点的内存表示。叶节点用 vals/deleted，
// 内节点用 children（len == len(keys)+1）。
type node struct {
	page     uint32
	leaf     bool
	keys     []sql.Value
	vals     [][]byte
	deleted  []bool
	children []uint32
	next     uint32
}

// DiskBTree 是 BTree 接口的磁盘 B+ 树实现。表 B+ 树的键是行号
// （Int），值是 EncodeRow 后的整行；catalog 树的键是表名（Str）。
// 一棵树只通过 Pager 读写页，自身不持有文件句柄。
//
// 结构损坏（页解码失败、叶链表成环）不会 panic：出错的操作把
// 错误记在 Err() 里并返回零值，Table.Scan 会检查 Err 并上浮。
type DiskBTree struct {
	pager *Pager
	root  uint32
	count int
	err   error
}

// NewDiskBTree 在 pager 上新建一棵空树（分配根叶页）。
func NewDiskBTree(pager *Pager) (*DiskBTree, error) {
	root, err := pager.AllocPage()
	if err != nil {
		return nil, err
	}
	t := &DiskBTree{pager: pager, root: root}
	if err := t.storeNode(&node{page: root, leaf: true}); err != nil {
		return nil, err
	}
	return t, nil
}

// OpenDiskBTree 打开一棵已存在的树：校验根页可解码，并数一遍
// 活条目数作为 Len 的初值。
func OpenDiskBTree(pager *Pager, root uint32) (*DiskBTree, error) {
	t := &DiskBTree{pager: pager, root: root}
	if _, err := t.loadNode(root); err != nil {
		return nil, fmt.Errorf("打开 B+ 树失败（根页 %d）：%v", root, err)
	}
	n, err := t.countLive()
	if err != nil {
		return nil, fmt.Errorf("打开 B+ 树失败（根页 %d）：%v", root, err)
	}
	t.count = n
	return t, nil
}

// RootPage 返回当前根页号。分裂换根后会变，调用方（Table/catalog）
// 须在每次写入后同步它。
func (t *DiskBTree) RootPage() uint32 { return t.root }

// Err 返回最近一次结构性错误（页损坏等），没有则为 nil。
// Get/Scan/Delete 因接口没有 error 返回值，靠它上浮损坏信息。
func (t *DiskBTree) Err() error { return t.err }

// Height 返回树高（单叶树为 1），供测试与文档核对分裂是否发生。
func (t *DiskBTree) Height() int {
	h := 0
	page := t.root
	for {
		nd, err := t.loadNode(page)
		if err != nil {
			t.err = err
			return h
		}
		h++
		if nd.leaf {
			return h
		}
		page = nd.children[0]
	}
}

// ValidateEntry 只校验一条记录放不放得进空叶，不写入。
// db 层多行 INSERT 先全量校验再逐行写入，保证语句级原子性：
// 校验不过的行在任何写入发生之前就被挡住。
func (t *DiskBTree) ValidateEntry(key sql.Value, val []byte) error {
	if t.entrySize(key, val) > t.pager.PageSizeBytes()-nodeHdrSize {
		return fmt.Errorf("单条记录过大：键 %d 字节 + 值 %d 字节超过页容量 %d（不支持溢出页）",
			len(EncodeValue(key)), len(val), t.pager.PageSizeBytes()-nodeHdrSize)
	}
	return nil
}

// Insert 插入或覆盖一条键值对（upsert，与 MemBTree 语义一致）。
// 覆盖墓碑条目视为复活。单条记录放不进空叶时返回错误。
func (t *DiskBTree) Insert(key sql.Value, val []byte) error {
	if err := t.ValidateEntry(key, val); err != nil {
		return err
	}
	sep, newPage, split, added, err := t.insertInto(t.root, key, val)
	if err != nil {
		return err
	}
	if added {
		t.count++
	}
	if split {
		rootPage, err := t.pager.AllocPage()
		if err != nil {
			return err
		}
		root := &node{page: rootPage, leaf: false, keys: []sql.Value{sep}, children: []uint32{t.root, newPage}}
		if err := t.storeNode(root); err != nil {
			return err
		}
		t.root = rootPage
	}
	return nil
}

// insertInto 递归插入。返回：上提的分隔键、新右兄弟页号、是否分裂、
// 是否新增了活条目（新键或复活墓碑时为 true，覆盖活条目时为 false）。
func (t *DiskBTree) insertInto(page uint32, key sql.Value, val []byte) (sql.Value, uint32, bool, bool, error) {
	nd, err := t.loadNode(page)
	if err != nil {
		return sql.Value{}, 0, false, false, err
	}
	if nd.leaf {
		i := lowerBound(nd.keys, key)
		added := false
		if i < len(nd.keys) && sql.Compare(nd.keys[i], key) == 0 {
			added = nd.deleted[i] // 复活墓碑算新增
			nd.vals[i] = append([]byte(nil), val...)
			nd.deleted[i] = false
		} else {
			added = true
			nd.keys = insertValueAt(nd.keys, i, key)
			nd.vals = insertBytesAt(nd.vals, i, append([]byte(nil), val...))
			nd.deleted = insertBoolAt(nd.deleted, i, false)
		}
		if t.nodeSize(nd) <= t.pager.PageSizeBytes() {
			return sql.Value{}, 0, false, added, t.storeNode(nd)
		}
		// 叶满：从中间一分为二，上提右叶最小键。
		mid := len(nd.keys) / 2
		rightPage, err := t.pager.AllocPage()
		if err != nil {
			return sql.Value{}, 0, false, false, err
		}
		right := &node{
			page:    rightPage,
			leaf:    true,
			keys:    append([]sql.Value(nil), nd.keys[mid:]...),
			vals:    append([][]byte(nil), nd.vals[mid:]...),
			deleted: append([]bool(nil), nd.deleted[mid:]...),
			next:    nd.next,
		}
		nd.keys = nd.keys[:mid]
		nd.vals = nd.vals[:mid]
		nd.deleted = nd.deleted[:mid]
		nd.next = rightPage
		if err := t.storeNode(nd); err != nil {
			return sql.Value{}, 0, false, false, err
		}
		if err := t.storeNode(right); err != nil {
			return sql.Value{}, 0, false, false, err
		}
		return right.keys[0], rightPage, true, added, nil
	}
	// 内节点：找子节点递归。
	idx := upperBound(nd.keys, key)
	sep, newPage, split, added, err := t.insertInto(nd.children[idx], key, val)
	if err != nil || !split {
		return sql.Value{}, 0, false, added, err
	}
	nd.keys = insertValueAt(nd.keys, idx, sep)
	nd.children = insertPageAt(nd.children, idx+1, newPage)
	if t.nodeSize(nd) <= t.pager.PageSizeBytes() {
		return sql.Value{}, 0, false, added, t.storeNode(nd)
	}
	// 内节点满：中间键上提（不在子节点保留）。
	mid := len(nd.keys) / 2
	promote := nd.keys[mid]
	rightPage, err := t.pager.AllocPage()
	if err != nil {
		return sql.Value{}, 0, false, false, err
	}
	right := &node{
		page:     rightPage,
		leaf:     false,
		keys:     append([]sql.Value(nil), nd.keys[mid+1:]...),
		children: append([]uint32(nil), nd.children[mid+1:]...),
	}
	nd.keys = nd.keys[:mid]
	nd.children = nd.children[:mid+1]
	if err := t.storeNode(nd); err != nil {
		return sql.Value{}, 0, false, false, err
	}
	if err := t.storeNode(right); err != nil {
		return sql.Value{}, 0, false, false, err
	}
	return promote, rightPage, true, added, nil
}

// Get 按键查找，返回值的副本。墓碑条目视为不存在。
// 页损坏时返回未命中并把错误记在 Err()。
func (t *DiskBTree) Get(key sql.Value) ([]byte, bool) {
	nd, err := t.descendToLeaf(key)
	if err != nil {
		t.err = err
		return nil, false
	}
	i := lowerBound(nd.keys, key)
	if i >= len(nd.keys) || sql.Compare(nd.keys[i], key) != 0 || nd.deleted[i] {
		return nil, false
	}
	return append([]byte(nil), nd.vals[i]...), true
}

// Delete 把键标记为墓碑删除，返回是否删到了活条目。不做节点合并。
func (t *DiskBTree) Delete(key sql.Value) bool {
	nd, err := t.descendToLeaf(key)
	if err != nil {
		t.err = err
		return false
	}
	i := lowerBound(nd.keys, key)
	if i >= len(nd.keys) || sql.Compare(nd.keys[i], key) != 0 || nd.deleted[i] {
		return false
	}
	nd.deleted[i] = true
	if err := t.storeNode(nd); err != nil {
		t.err = err
		return false
	}
	t.count--
	return true
}

// Scan 按键升序返回全部活条目：下到最左叶后沿叶链表走。
// 链表损坏（成环、页解码失败）时返回已收集部分并把错误记在 Err()。
func (t *DiskBTree) Scan() []KV {
	var out []KV
	page := t.root
	// 先下到最左叶。
	for {
		nd, err := t.loadNode(page)
		if err != nil {
			t.err = err
			return out
		}
		if nd.leaf {
			break
		}
		page = nd.children[0]
	}
	visited := 0
	for page != 0 {
		visited++
		if visited > int(t.pager.NumPages())+1 {
			t.err = fmt.Errorf("B+ 树叶链表成环（已访问 %d 页）", visited)
			return out
		}
		nd, err := t.loadNode(page)
		if err != nil {
			t.err = err
			return out
		}
		if !nd.leaf {
			t.err = fmt.Errorf("B+ 树叶链表指向内节点页 %d", page)
			return out
		}
		for i, k := range nd.keys {
			if !nd.deleted[i] {
				out = append(out, KV{Key: k, Val: append([]byte(nil), nd.vals[i]...)})
			}
		}
		page = nd.next
	}
	return out
}

// RangeScan 按键升序返回键在 [lo, hi) 内的活条目：下到 lo 应在的叶，
// 从该叶起沿叶链表走，遇到键 >= hi 立即停。等值查找只走命中的
// 那几页，不扫全树。链表损坏时返回已收集部分并把错误记在 Err()
// （与 Scan 一致）。
func (t *DiskBTree) RangeScan(lo, hi sql.Value) []KV {
	nd, err := t.descendToLeaf(lo)
	if err != nil {
		t.err = err
		return nil
	}
	var out []KV
	page := nd.page
	visited := 0
	for page != 0 {
		visited++
		if visited > int(t.pager.NumPages())+1 {
			t.err = fmt.Errorf("B+ 树叶链表成环（已访问 %d 页）", visited)
			return out
		}
		cur, err := t.loadNode(page)
		if err != nil {
			t.err = err
			return out
		}
		if !cur.leaf {
			t.err = fmt.Errorf("B+ 树叶链表指向内节点页 %d", page)
			return out
		}
		for i, k := range cur.keys {
			if sql.Compare(k, hi) >= 0 {
				return out
			}
			if cur.deleted[i] || sql.Compare(k, lo) < 0 {
				continue
			}
			out = append(out, KV{Key: k, Val: append([]byte(nil), cur.vals[i]...)})
		}
		page = cur.next
	}
	return out
}

// Len 返回活条目数。
func (t *DiskBTree) Len() int { return t.count }

// descendToLeaf 沿内节点下降到 key 应在的叶节点。
func (t *DiskBTree) descendToLeaf(key sql.Value) (*node, error) {
	page := t.root
	for {
		nd, err := t.loadNode(page)
		if err != nil {
			return nil, err
		}
		if nd.leaf {
			return nd, nil
		}
		page = nd.children[upperBound(nd.keys, key)]
	}
}

// countLive 数一遍活条目（打开树时用）。
func (t *DiskBTree) countLive() (int, error) {
	n := 0
	page := t.root
	for {
		nd, err := t.loadNode(page)
		if err != nil {
			return 0, err
		}
		if nd.leaf {
			break
		}
		page = nd.children[0]
	}
	visited := 0
	for page != 0 {
		visited++
		if visited > int(t.pager.NumPages())+1 {
			return 0, fmt.Errorf("B+ 树叶链表成环")
		}
		nd, err := t.loadNode(page)
		if err != nil {
			return 0, err
		}
		if !nd.leaf {
			return 0, fmt.Errorf("B+ 树叶链表指向内节点页 %d", page)
		}
		for _, d := range nd.deleted {
			if !d {
				n++
			}
		}
		page = nd.next
	}
	return n, nil
}

// entrySize 返回一条叶记录序列化后的字节数（不含节点头）。
func (t *DiskBTree) entrySize(key sql.Value, val []byte) int {
	kb := EncodeValue(key)
	return uvarintLen(uint64(len(kb))) + len(kb) + uvarintLen(uint64(len(val))) + len(val) + 1
}

// nodeSize 返回节点序列化后的总字节数（含节点头）。
func (t *DiskBTree) nodeSize(nd *node) int {
	size := nodeHdrSize
	if nd.leaf {
		for i, k := range nd.keys {
			size += t.entrySize(k, nd.vals[i])
		}
		return size
	}
	size += len(nd.children) * 4
	for _, k := range nd.keys {
		kb := EncodeValue(k)
		size += uvarintLen(uint64(len(kb))) + len(kb)
	}
	return size
}

// loadNode 从页解码一个节点。任何格式问题都返回错误，不 panic。
func (t *DiskBTree) loadNode(page uint32) (*node, error) {
	pg, err := t.pager.GetPage(page)
	if err != nil {
		return nil, err
	}
	data := pg.Data
	if len(data) < nodeHdrSize {
		return nil, fmt.Errorf("页 %d 损坏：只有 %d 字节", page, len(data))
	}
	typ := data[0]
	numKeys := int(binary.BigEndian.Uint16(data[1:3]))
	next := binary.BigEndian.Uint32(data[3:7])
	body := data[nodeHdrSize:]
	nd := &node{page: page, next: next}
	switch typ {
	case nodeLeaf:
		nd.leaf = true
		for i := 0; i < numKeys; i++ {
			kb, rest, err := readLenBytes(body)
			if err != nil {
				return nil, fmt.Errorf("页 %d 损坏：第 %d 条键：%v", page, i, err)
			}
			key, err := DecodeValue(kb)
			if err != nil {
				return nil, fmt.Errorf("页 %d 损坏：第 %d 条键：%v", page, i, err)
			}
			vb, rest, err := readLenBytes(rest)
			if err != nil {
				return nil, fmt.Errorf("页 %d 损坏：第 %d 条值：%v", page, i, err)
			}
			if len(rest) < 1 {
				return nil, fmt.Errorf("页 %d 损坏：第 %d 条缺标志字节", page, i)
			}
			nd.keys = append(nd.keys, key)
			nd.vals = append(nd.vals, append([]byte(nil), vb...))
			nd.deleted = append(nd.deleted, rest[0]&flagDeleted != 0)
			body = rest[1:]
		}
	case nodeInternal:
		if len(body) < (numKeys+1)*4 {
			return nil, fmt.Errorf("页 %d 损坏：内节点子页号区只有 %d 字节", page, len(body))
		}
		for i := 0; i < numKeys+1; i++ {
			nd.children = append(nd.children, binary.BigEndian.Uint32(body[i*4:]))
		}
		body = body[(numKeys+1)*4:]
		for i := 0; i < numKeys; i++ {
			kb, rest, err := readLenBytes(body)
			if err != nil {
				return nil, fmt.Errorf("页 %d 损坏：第 %d 个分隔键：%v", page, i, err)
			}
			key, err := DecodeValue(kb)
			if err != nil {
				return nil, fmt.Errorf("页 %d 损坏：第 %d 个分隔键：%v", page, i, err)
			}
			nd.keys = append(nd.keys, key)
			body = rest
		}
	default:
		return nil, fmt.Errorf("页 %d 损坏：未知节点类型 %d", page, typ)
	}
	return nd, nil
}

// storeNode 把节点序列化写回它的页并标记脏。序列化超页时返回错误
// （调用方应先分裂，不该走到这里）。
func (t *DiskBTree) storeNode(nd *node) error {
	if size := t.nodeSize(nd); size > t.pager.PageSizeBytes() {
		return fmt.Errorf("节点页 %d 序列化后 %d 字节超过页大小 %d（内部错误：应先分裂）", nd.page, size, t.pager.PageSizeBytes())
	}
	pg, err := t.pager.GetPage(nd.page)
	if err != nil {
		return err
	}
	for i := range pg.Data {
		pg.Data[i] = 0
	}
	if nd.leaf {
		pg.Data[0] = nodeLeaf
	} else {
		pg.Data[0] = nodeInternal
	}
	binary.BigEndian.PutUint16(pg.Data[1:3], uint16(len(nd.keys)))
	binary.BigEndian.PutUint32(pg.Data[3:7], nd.next)
	body := pg.Data[nodeHdrSize:]
	off := 0
	putBytes := func(b []byte) {
		off += binary.PutUvarint(body[off:], uint64(len(b)))
		off += copy(body[off:], b)
	}
	if nd.leaf {
		for i, k := range nd.keys {
			putBytes(EncodeValue(k))
			putBytes(nd.vals[i])
			if nd.deleted[i] {
				body[off] = flagDeleted
			}
			off++
		}
	} else {
		for _, c := range nd.children {
			binary.BigEndian.PutUint32(body[off:], c)
			off += 4
		}
		for _, k := range nd.keys {
			putBytes(EncodeValue(k))
		}
	}
	t.pager.MarkDirty(nd.page)
	return nil
}

// readLenBytes 从 b 头部读 [长度 varint][字节]，返回字节与剩余部分。
func readLenBytes(b []byte) ([]byte, []byte, error) {
	ln, m := binary.Uvarint(b)
	if m <= 0 {
		return nil, nil, fmt.Errorf("长度 varint 无效")
	}
	rest := b[m:]
	if uint64(len(rest)) < ln {
		return nil, nil, fmt.Errorf("要 %d 字节只剩 %d 字节", ln, len(rest))
	}
	return rest[:ln], rest[ln:], nil
}

// uvarintLen 返回 v 的 varint 编码长度。
func uvarintLen(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

// lowerBound 返回 keys 中第一个 >= key 的下标。
func lowerBound(keys []sql.Value, key sql.Value) int {
	lo, hi := 0, len(keys)
	for lo < hi {
		mid := (lo + hi) / 2
		if sql.Compare(keys[mid], key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// upperBound 返回 keys 中第一个 > key 的下标（内节点下降用：
// 分隔键是右子树最小键，key 等于分隔键时去右子树）。
func upperBound(keys []sql.Value, key sql.Value) int {
	lo, hi := 0, len(keys)
	for lo < hi {
		mid := (lo + hi) / 2
		if sql.Compare(keys[mid], key) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func insertValueAt(s []sql.Value, i int, v sql.Value) []sql.Value {
	s = append(s, sql.Value{})
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

func insertBytesAt(s [][]byte, i int, v []byte) [][]byte {
	s = append(s, nil)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

func insertBoolAt(s []bool, i int, v bool) []bool {
	s = append(s, false)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}

func insertPageAt(s []uint32, i int, v uint32) []uint32 {
	s = append(s, 0)
	copy(s[i+1:], s[i:])
	s[i] = v
	return s
}
