package storage

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"sort"
)

// PageSize 是磁盘页大小（字节），固定 4096（规划值）。
const PageSize = 4096

// defaultCachePages 是页缓存上限（页数），规划值 128。
const defaultCachePages = 128

// 数据库头（页 1）布局，偏移均为字节：
//
//	[0:8]   魔数 "MINIDB1\x00"
//	[8:12]  页大小 uint32 大端
//	[12:16] 总页数 uint32 大端
//	[16:20] 空闲链表头页号 uint32 大端（0 = 无空闲页）
//	[20:24] catalog B+ 树根页号 uint32 大端（0 = 尚未建立）
//	[24:28] 格式版本 uint32 大端（当前 1）
//
// 页号从 1 开始，页 n 在文件中的偏移是 (n-1)*页大小。
// 空闲页的前 4 字节存下一空闲页号（大端），0 表示链表尾。
var headerMagic = []byte{'M', 'I', 'N', 'I', 'D', 'B', '1', 0}

const (
	offPageSize    = 8
	offNumPages    = 12
	offFreeHead    = 16
	offCatalogRoot = 20
	offVersion     = 24
	formatVersion  = 1
)

// Page 是一页数据。Data 长度恒等于页大小，调用方改完后须 MarkDirty。
type Page struct {
	Num  uint32
	Data []byte
}

// Pager 管理数据库文件的页读写：LRU 页缓存、WAL 提交与恢复、
// 页分配与回收。它只懂页，不懂 B+ 树节点格式（那是 diskbtree.go 的事）。
//
// M3 起刷盘走 WAL（见 wal.go）：Flush 把全部脏页作为一个事务的
// 页镜像追加进 WAL 并 fsync——这一刻事务才算提交，Exec 返回
// 成功的数据从此不丢。主文件由 Checkpoint 回写（自动触发于
// WAL 超阈值、Close、或显式 Checkpoint 调用）。未提交的脏页
// 钉在缓存里不驱逐（写回主文件会破坏事务原子性）；已提交但
// 未 checkpoint 的页被驱逐后，GetPage 从 WAL 索引读镜像。
// 打开时先恢复 WAL（重放已提交事务并清空 WAL），再读头页。
type Pager struct {
	file        *os.File
	pageSize    int
	cacheCap    int
	cache       map[uint32]*Page
	order       []uint32 // LRU 顺序：队尾是最近使用的
	dirty       map[uint32]bool
	numPages    uint32
	freeHead    uint32
	catalogRoot uint32

	wal             *os.File
	walIndex        map[uint32]int64 // 页号 → WAL 中最新已提交镜像的载荷偏移
	walSize         int64            // WAL 当前字节数（下一帧的写入偏移）
	nextTxn         uint64
	checkpointBytes int64
}

// OpenPager 打开（或新建）数据库文件。文件不存在或为空时初始化头页；
// 文件存在时校验魔数与版本，先恢复 WAL（重放已提交事务），再处理
// 尾部撕裂（文件大小不是页大小的整数倍时截断到整数页，头页总页数
// 超过实际页数时钳制到实际页数）。
func OpenPager(path string) (*Pager, error) {
	return openPager(path, PageSize, defaultCachePages)
}

// openPager 是带页大小与缓存上限参数的打开入口，供单元测试用小页
// 强制触发 B+ 树分裂、用小缓存强制触发驱逐。文件已存在时以头页
// 记录的页大小为准。
func openPager(path string, pageSize, cacheCap int) (*Pager, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开数据库文件失败：%v", err)
	}
	p := &Pager{
		file:            f,
		pageSize:        pageSize,
		cacheCap:        cacheCap,
		cache:           make(map[uint32]*Page),
		dirty:           make(map[uint32]bool),
		walIndex:        make(map[uint32]int64),
		nextTxn:         1,
		checkpointBytes: defaultCheckpointBytes,
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("读取数据库文件状态失败：%v", err)
	}
	if st.Size() == 0 {
		// 新库：只有头页。若 WAL 已存在且非空，说明主文件被删而
		// WAL 还在——状态不一致，直接报错而不是猜测重建。
		wal, err := openWALFile(path)
		if err != nil {
			f.Close()
			return nil, err
		}
		p.wal = wal
		if wst, err := wal.Stat(); err != nil || wst.Size() != 0 {
			wal.Close()
			f.Close()
			if err != nil {
				return nil, fmt.Errorf("读取 WAL 状态失败：%v", err)
			}
			return nil, fmt.Errorf("数据库文件为空但 WAL 非空：主文件可能被误删，拒绝猜测恢复")
		}
		p.numPages = 1
		hdr := &Page{Num: 1, Data: make([]byte, pageSize)}
		p.cache[1] = hdr
		p.order = append(p.order, 1)
		p.writeHeader()
		if err := p.Flush(); err != nil {
			p.closeFiles()
			return nil, err
		}
		if err := p.Checkpoint(); err != nil {
			p.closeFiles()
			return nil, err
		}
		return p, nil
	}
	// 已有库：先读头页前 28 字节拿到页大小，再按页大小读全头页。
	head := make([]byte, 28)
	if _, err := f.ReadAt(head, 0); err != nil {
		f.Close()
		return nil, fmt.Errorf("数据库文件损坏：读不到头页：%v", err)
	}
	for i, b := range headerMagic {
		if head[i] != b {
			f.Close()
			return nil, fmt.Errorf("不是 minidb 数据库文件：魔数不匹配")
		}
	}
	ps := int(binary.BigEndian.Uint32(head[offPageSize:]))
	if ps <= 0 {
		f.Close()
		return nil, fmt.Errorf("数据库文件损坏：页大小 %d 无效", ps)
	}
	p.pageSize = ps
	if v := binary.BigEndian.Uint32(head[offVersion:]); v != formatVersion {
		f.Close()
		return nil, fmt.Errorf("数据库格式版本 %d 不受支持（本程序支持版本 %d）", v, formatVersion)
	}
	// WAL 恢复：重放已提交事务的页镜像到主文件，再清空 WAL。
	// 必须在读头页字段之前做——头页本身也可能在 WAL 里有更新的镜像。
	wal, err := openWALFile(path)
	if err != nil {
		p.closeFiles()
		return nil, err
	}
	p.wal = wal
	scan, err := scanWAL(wal, ps)
	if err != nil {
		p.closeFiles()
		return nil, err
	}
	p.nextTxn = scan.nextTxn
	if err := applyWALIndex(f, wal, scan.index, ps); err != nil {
		p.closeFiles()
		return nil, fmt.Errorf("WAL 恢复失败：%v", err)
	}
	if err := wal.Truncate(0); err != nil {
		p.closeFiles()
		return nil, fmt.Errorf("清空已恢复的 WAL 失败：%v", err)
	}
	if err := wal.Sync(); err != nil {
		p.closeFiles()
		return nil, fmt.Errorf("fsync WAL 失败：%v", err)
	}
	// 恢复可能把主文件写长（新页镜像），重新取大小再做撕裂处理。
	st, err = f.Stat()
	if err != nil {
		p.closeFiles()
		return nil, fmt.Errorf("读取数据库文件状态失败：%v", err)
	}
	// 尾部撕裂处理：截断到整数页。
	filePages := uint32(st.Size() / int64(ps))
	if st.Size()%int64(ps) != 0 {
		if err := f.Truncate(int64(filePages) * int64(ps)); err != nil {
			p.closeFiles()
			return nil, fmt.Errorf("截断撕裂尾部失败：%v", err)
		}
	}
	// GetPage 按 numPages 做越界检查：先用文件实际页数占位，
	// 读到头页后再以头页记录为准。
	p.numPages = filePages
	hdr, err := p.GetPage(1)
	if err != nil {
		p.closeFiles()
		return nil, err
	}
	p.numPages = binary.BigEndian.Uint32(hdr.Data[offNumPages:])
	p.freeHead = binary.BigEndian.Uint32(hdr.Data[offFreeHead:])
	p.catalogRoot = binary.BigEndian.Uint32(hdr.Data[offCatalogRoot:])
	if p.numPages == 0 {
		p.closeFiles()
		return nil, fmt.Errorf("数据库文件损坏：总页数为 0")
	}
	if p.numPages > filePages {
		// 头页指向了不存在的页（尾部丢失）：钳制并回写头页。
		p.numPages = filePages
		if p.freeHead > p.numPages {
			p.freeHead = 0
		}
		if p.catalogRoot > p.numPages {
			p.closeFiles()
			return nil, fmt.Errorf("数据库文件损坏：catalog 根页 %d 超出文件页数 %d", p.catalogRoot, p.numPages)
		}
		p.writeHeader()
		if err := p.Flush(); err != nil {
			p.closeFiles()
			return nil, err
		}
	}
	return p, nil
}

// PageSizeBytes 返回本数据库的页大小（新库为 4096，测试库可更小）。
func (p *Pager) PageSizeBytes() int { return p.pageSize }

// NumPages 返回当前总页数（含头页）。
func (p *Pager) NumPages() uint32 { return p.numPages }

// CatalogRoot 返回 catalog B+ 树的根页号，0 表示尚未建立。
func (p *Pager) CatalogRoot() uint32 { return p.catalogRoot }

// SetCatalogRoot 记录 catalog 根页号（catalog 树分裂换根时调用）。
// 只改内存中的头页副本，落盘靠下一次 Flush。
func (p *Pager) SetCatalogRoot(root uint32) {
	p.catalogRoot = root
	p.writeHeader()
}

// GetPage 取一页。命中缓存直接返回；未命中从文件读入并可能驱逐
// 最久未用的页（脏页先写回）。返回的 Page 改完后须 MarkDirty。
func (p *Pager) GetPage(n uint32) (*Page, error) {
	if n == 0 || n > p.numPages {
		return nil, fmt.Errorf("页号 %d 越界（总页数 %d）", n, p.numPages)
	}
	if pg, ok := p.cache[n]; ok {
		p.touch(n)
		return pg, nil
	}
	pg := &Page{Num: n, Data: make([]byte, p.pageSize)}
	// 已提交但未 checkpoint 的页，最新镜像在 WAL 里，不在主文件。
	if off, ok := p.walIndex[n]; ok {
		if _, err := p.wal.ReadAt(pg.Data, off); err != nil {
			return nil, fmt.Errorf("从 WAL 读页 %d 失败：%v", n, err)
		}
	} else if _, err := p.file.ReadAt(pg.Data, int64(n-1)*int64(p.pageSize)); err != nil {
		return nil, fmt.Errorf("读页 %d 失败：%v", n, err)
	}
	p.cache[n] = pg
	p.order = append(p.order, n)
	if err := p.evictIfNeeded(); err != nil {
		return nil, err
	}
	return pg, nil
}

// MarkDirty 把一页标记为脏，下一次 Flush 时写回文件。
func (p *Pager) MarkDirty(n uint32) { p.dirty[n] = true }

// AllocPage 分配一页：优先复用空闲链表，没有就追加新页。
// 返回的页内容已清零。分配只改内存状态，落盘靠 Flush。
func (p *Pager) AllocPage() (uint32, error) {
	if p.freeHead != 0 {
		n := p.freeHead
		pg, err := p.GetPage(n)
		if err != nil {
			return 0, err
		}
		p.freeHead = binary.BigEndian.Uint32(pg.Data[:4])
		for i := range pg.Data {
			pg.Data[i] = 0
		}
		p.MarkDirty(n)
		p.writeHeader()
		return n, nil
	}
	p.numPages++
	n := p.numPages
	pg := &Page{Num: n, Data: make([]byte, p.pageSize)}
	// 先把零页写到文件占位，保证文件长度与总页数一致。
	if _, err := p.file.WriteAt(pg.Data, int64(n-1)*int64(p.pageSize)); err != nil {
		p.numPages--
		return 0, fmt.Errorf("分配页 %d 失败：%v", n, err)
	}
	p.cache[n] = pg
	p.order = append(p.order, n)
	p.MarkDirty(n)
	p.writeHeader()
	if err := p.evictIfNeeded(); err != nil {
		return 0, err
	}
	return n, nil
}

// FreePage 把一页放回空闲链表。头页（1）与 catalog 根页不能释放，
// 调用方（B+ 树）目前只在节点合并时释放——M2 不做合并，此函数
// 供后续里程碑与测试使用。
func (p *Pager) FreePage(n uint32) error {
	if n == 0 || n > p.numPages {
		return fmt.Errorf("页号 %d 越界（总页数 %d）", n, p.numPages)
	}
	if n == 1 {
		return fmt.Errorf("头页不能释放")
	}
	pg, err := p.GetPage(n)
	if err != nil {
		return err
	}
	for i := range pg.Data {
		pg.Data[i] = 0
	}
	binary.BigEndian.PutUint32(pg.Data[:4], p.freeHead)
	p.freeHead = n
	p.MarkDirty(n)
	p.writeHeader()
	return nil
}

// Flush 把全部脏页作为一个事务提交进 WAL：逐页写镜像帧、
// 写提交帧、fsync WAL。fsync 成功这一刻事务才算提交——
// 此后崩溃，恢复会把这批页镜像重放回来。主文件不在这里写，
// 由 Checkpoint 回写。没有脏页时直接返回。
// WAL 超过阈值时顺手 Checkpoint，避免 WAL 无限增长。
func (p *Pager) Flush() error {
	if len(p.dirty) == 0 {
		return nil
	}
	nums := make([]uint32, 0, len(p.dirty))
	for n := range p.dirty {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	txn := p.nextTxn
	startSize := p.walSize
	pendingIndex := make(map[uint32]int64, len(nums))
	txnCRC := crc32.NewIEEE()
	writeFrame := func(pageNum uint32, payload []byte) error {
		frame := encodeFrame(pageNum, txn, payload)
		if _, err := p.wal.WriteAt(frame, p.walSize); err != nil {
			return fmt.Errorf("写 WAL 帧（页 %d）失败：%v", pageNum, err)
		}
		if pageNum != commitPageNum {
			pendingIndex[pageNum] = p.walSize + walHdrSize
			txnCRC.Write(frame)
		}
		p.walSize += int64(len(frame))
		return nil
	}
	rollback := func(err error) error {
		// 写一半失败：把 WAL 截回事务开始处，避免残帧挡住
		// 后续事务的恢复扫描。脏页保留，调用方可以重试。
		if terr := p.wal.Truncate(startSize); terr == nil {
			p.wal.Sync()
			p.walSize = startSize
		}
		return err
	}
	for _, n := range nums {
		pg, ok := p.cache[n]
		if !ok {
			return rollback(fmt.Errorf("脏页 %d 不在缓存中（内部错误）", n))
		}
		if err := writeFrame(n, pg.Data); err != nil {
			return rollback(err)
		}
	}
	commitPayload := make([]byte, commitPaySize)
	binary.BigEndian.PutUint32(commitPayload[0:], uint32(len(nums)))
	binary.BigEndian.PutUint32(commitPayload[4:], txnCRC.Sum32())
	if err := writeFrame(commitPageNum, commitPayload); err != nil {
		return rollback(err)
	}
	if err := p.wal.Sync(); err != nil {
		return rollback(fmt.Errorf("fsync WAL 失败：%v", err))
	}
	// 提交成功：合并索引，脏页转干净（镜像以 WAL 为准）。
	for pg, off := range pendingIndex {
		p.walIndex[pg] = off
	}
	p.nextTxn++
	p.dirty = make(map[uint32]bool)
	if p.walSize >= p.checkpointBytes {
		return p.Checkpoint()
	}
	return nil
}

// Checkpoint 把 WAL 里已提交的页镜像回写主文件并清空 WAL：
// 数据页升序、头页最后，fsync 主文件后才截断 WAL。
// 写一半崩溃也没关系——WAL 还在，重启重放一遍结果一致。
func (p *Pager) Checkpoint() error {
	if err := applyWALIndex(p.file, p.wal, p.walIndex, p.pageSize); err != nil {
		return err
	}
	if p.walSize > 0 {
		if err := p.wal.Truncate(0); err != nil {
			return fmt.Errorf("清空 WAL 失败：%v", err)
		}
		if err := p.wal.Sync(); err != nil {
			return fmt.Errorf("fsync WAL 失败：%v", err)
		}
		p.walSize = 0
	}
	p.walIndex = make(map[uint32]int64)
	return nil
}

// Close 提交未刷脏页、checkpoint 并关闭两个文件。
func (p *Pager) Close() error {
	if err := p.Flush(); err != nil {
		p.closeFiles()
		return err
	}
	if err := p.Checkpoint(); err != nil {
		p.closeFiles()
		return err
	}
	return p.closeFiles()
}

// openWALFile 打开（或新建）数据库旁的 WAL 文件：<db 路径>.wal。
func openWALFile(dbPath string) (*os.File, error) {
	wal, err := os.OpenFile(dbPath+".wal", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开 WAL 文件失败：%v", err)
	}
	return wal, nil
}

// closeFiles 关闭主文件与 WAL，返回第一个错误。
func (p *Pager) closeFiles() error {
	var firstErr error
	if p.wal != nil {
		if err := p.wal.Close(); err != nil {
			firstErr = err
		}
		p.wal = nil
	}
	if p.file != nil {
		if err := p.file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		p.file = nil
	}
	return firstErr
}

// writeHeader 把内存中的头字段写进缓存里的头页副本并标记脏。
func (p *Pager) writeHeader() {
	hdr, ok := p.cache[1]
	if !ok {
		// 头页被驱逐了：重新读入（它必然在文件里）。
		var err error
		hdr, err = p.GetPage(1)
		if err != nil {
			return
		}
	}
	copy(hdr.Data, headerMagic)
	binary.BigEndian.PutUint32(hdr.Data[offPageSize:], uint32(p.pageSize))
	binary.BigEndian.PutUint32(hdr.Data[offNumPages:], p.numPages)
	binary.BigEndian.PutUint32(hdr.Data[offFreeHead:], p.freeHead)
	binary.BigEndian.PutUint32(hdr.Data[offCatalogRoot:], p.catalogRoot)
	binary.BigEndian.PutUint32(hdr.Data[offVersion:], formatVersion)
	p.MarkDirty(1)
}

// touch 把页号移到 LRU 队尾（最近使用）。
func (p *Pager) touch(n uint32) {
	for i, x := range p.order {
		if x == n {
			p.order = append(p.order[:i], p.order[i+1:]...)
			p.order = append(p.order, n)
			return
		}
	}
}

// evictIfNeeded 在缓存超过上限时驱逐最久未用的干净页。
// 头页不驱逐（它小且常被改）；脏页不驱逐——未提交的脏页写回
// 主文件会破坏事务原子性，宁可让缓存暂时超上限，Flush 后
// 它们转干净自然可驱逐。已提交未 checkpoint 的干净页驱逐后
// 靠 WAL 索引读回，不丢数据。
func (p *Pager) evictIfNeeded() error {
	for len(p.cache) > p.cacheCap {
		victim := uint32(0)
		for _, n := range p.order {
			if n != 1 && !p.dirty[n] {
				victim = n
				break
			}
		}
		if victim == 0 {
			return nil
		}
		delete(p.cache, victim)
		for i, x := range p.order {
			if x == victim {
				p.order = append(p.order[:i], p.order[i+1:]...)
				break
			}
		}
	}
	return nil
}
