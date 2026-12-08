package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// WAL 的验收测试（M3）：已提交事务崩溃后重放、未提交与撕裂尾
// 被丢弃、checkpoint 清空 WAL。崩溃模拟 = 直接关文件句柄，
// 不走 Close（Close 会 checkpoint，那就不是崩溃了）。

func crashPager(t *testing.T, p *Pager) {
	t.Helper()
	if err := p.wal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.file.Close(); err != nil {
		t.Fatal(err)
	}
}

func writePage(t *testing.T, p *Pager, n uint32, fill byte) {
	t.Helper()
	pg, err := p.GetPage(n)
	if err != nil {
		t.Fatal(err)
	}
	for i := range pg.Data {
		pg.Data[i] = fill
	}
	p.MarkDirty(n)
}

func readPage(t *testing.T, p *Pager, n uint32) []byte {
	t.Helper()
	pg, err := p.GetPage(n)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, len(pg.Data))
	copy(out, pg.Data)
	return out
}

func TestWALRecoveryReplaysCommitted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	n2, err := p.AllocPage()
	if err != nil {
		t.Fatal(err)
	}
	writePage(t, p, n2, 0xAB)
	if err := p.Flush(); err != nil { // 提交进 WAL，不 checkpoint
		t.Fatal(err)
	}
	if p.walSize == 0 {
		t.Fatal("Flush 后 WAL 应非空")
	}
	crashPager(t, p)

	p2, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatalf("恢复打开失败：%v", err)
	}
	defer p2.Close()
	if got := readPage(t, p2, n2); !bytes.Equal(got, bytes.Repeat([]byte{0xAB}, 256)) {
		t.Errorf("恢复后页 %d 内容不对（前 4 字节 %v）", n2, got[:4])
	}
	if p2.NumPages() != 2 {
		t.Errorf("恢复后总页数 = %d, 期望 2", p2.NumPages())
	}
	if p2.walSize != 0 {
		t.Errorf("恢复后 WAL 应被清空，walSize=%d", p2.walSize)
	}
}

func TestWALTornTailDiscarded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	n2, _ := p.AllocPage()
	writePage(t, p, n2, 0x11)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	// 在 WAL 尾部追加半截垃圾帧（模拟 kill -9 写一半）。
	if _, err := p.wal.WriteAt([]byte{0x00, 0x00, 0x00, 0x02, 0xFF}, p.walSize); err != nil {
		t.Fatal(err)
	}
	if err := p.wal.Sync(); err != nil {
		t.Fatal(err)
	}
	crashPager(t, p)

	p2, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatalf("撕裂尾恢复失败：%v", err)
	}
	defer p2.Close()
	if got := readPage(t, p2, n2); !bytes.Equal(got, bytes.Repeat([]byte{0x11}, 256)) {
		t.Error("撕裂尾之前的已提交数据应保留")
	}
}

func TestWALUncommittedDiscarded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	n2, _ := p.AllocPage()
	writePage(t, p, n2, 0x22)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := p.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	// 手工追加一个没有提交帧的数据帧（页镜像全 0x33）。
	frame := encodeFrame(n2, 99, bytes.Repeat([]byte{0x33}, 256))
	if _, err := p.wal.WriteAt(frame, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.wal.Sync(); err != nil {
		t.Fatal(err)
	}
	crashPager(t, p)

	p2, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if got := readPage(t, p2, n2); !bytes.Equal(got, bytes.Repeat([]byte{0x22}, 256)) {
		t.Error("未提交事务的页镜像不应被重放")
	}
}

func TestWALCorruptFrameDiscardsTxn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	n2, _ := p.AllocPage()
	writePage(t, p, n2, 0x44)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	// 第二个事务：手工拼帧 + 提交帧，但翻转数据帧载荷一字节。
	frame := encodeFrame(n2, 7, bytes.Repeat([]byte{0x55}, 256))
	frame[walHdrSize+10] ^= 0xFF // 破坏 CRC
	if _, err := p.wal.WriteAt(frame, p.walSize); err != nil {
		t.Fatal(err)
	}
	if err := p.wal.Sync(); err != nil {
		t.Fatal(err)
	}
	crashPager(t, p)

	p2, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if got := readPage(t, p2, n2); !bytes.Equal(got, bytes.Repeat([]byte{0x44}, 256)) {
		t.Error("CRC 损坏的事务应被整批丢弃，保留上一事务的数据")
	}
}

func TestCheckpointEmptiesWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	n2, _ := p.AllocPage()
	writePage(t, p, n2, 0x66)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := p.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path + ".wal")
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 0 {
		t.Errorf("checkpoint 后 WAL 大小 = %d, 期望 0", st.Size())
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p2, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	if got := readPage(t, p2, n2); !bytes.Equal(got, bytes.Repeat([]byte{0x66}, 256)) {
		t.Error("checkpoint 后重开数据应保留")
	}
}

func TestWALAutoCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.checkpointBytes = 1 // 任何 Flush 都触发自动 checkpoint
	n2, _ := p.AllocPage()
	writePage(t, p, n2, 0x77)
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if p.walSize != 0 {
		t.Errorf("自动 checkpoint 后 walSize = %d, 期望 0", p.walSize)
	}
	if got := readPage(t, p, n2); !bytes.Equal(got, bytes.Repeat([]byte{0x77}, 256)) {
		t.Error("自动 checkpoint 后数据应可读")
	}
}

func TestDirtyPagesPinnedAndWALReadback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	p, err := openPager(path, 256, 2) // 缓存只放 2 页
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var pages []uint32
	for i := 0; i < 6; i++ {
		n, err := p.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		writePage(t, p, n, byte(0xA0+i))
		pages = append(pages, n)
	}
	// 脏页钉住：缓存超上限也不丢未提交数据。
	for i, n := range pages {
		if got := readPage(t, p, n); got[0] != byte(0xA0+i) {
			t.Errorf("提交前页 %d = %#x, 期望 %#x", n, got[0], 0xA0+i)
		}
	}
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	// 提交后干净页可驱逐，驱逐后从 WAL 索引读回。
	for i, n := range pages {
		if got := readPage(t, p, n); !bytes.Equal(got, bytes.Repeat([]byte{byte(0xA0 + i)}, 256)) {
			t.Errorf("提交后页 %d 内容不对", n)
		}
	}
}

func TestScanWALEmptyAndGarbage(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.wal")
	f, err := os.Create(empty)
	if err != nil {
		t.Fatal(err)
	}
	res, err := scanWAL(f, 256)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.index) != 0 || res.nextTxn != 1 {
		t.Errorf("空 WAL 扫描 = %+v, 期望空索引 nextTxn=1", res)
	}
	f.Close()

	garbage := filepath.Join(dir, "garbage.wal")
	if err := os.WriteFile(garbage, bytes.Repeat([]byte{0xFF}, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	f2, err := os.Open(garbage)
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	res, err = scanWAL(f2, 256)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.index) != 0 {
		t.Errorf("垃圾 WAL 扫描索引应为空，得到 %v", res.index)
	}
}
