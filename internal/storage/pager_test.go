package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPagerNewFileHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	p, err := OpenPager(path)
	if err != nil {
		t.Fatalf("OpenPager failed: %v", err)
	}
	defer p.Close()
	if p.NumPages() != 1 {
		t.Errorf("NumPages() = %d, want 1", p.NumPages())
	}
	if p.PageSizeBytes() != PageSize {
		t.Errorf("PageSizeBytes() = %d, want %d", p.PageSizeBytes(), PageSize)
	}
	if p.CatalogRoot() != 0 {
		t.Errorf("CatalogRoot() = %d, want 0", p.CatalogRoot())
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != PageSize {
		t.Errorf("file size = %d, want %d", st.Size(), PageSize)
	}
}

func TestPagerAllocFlushReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alloc.db")
	p, err := OpenPager(path)
	if err != nil {
		t.Fatal(err)
	}
	n1, err := p.AllocPage()
	if err != nil {
		t.Fatal(err)
	}
	n2, err := p.AllocPage()
	if err != nil {
		t.Fatal(err)
	}
	if n1 != 2 || n2 != 3 {
		t.Fatalf("AllocPage = %d, %d; want 2, 3", n1, n2)
	}
	pg, err := p.GetPage(n1)
	if err != nil {
		t.Fatal(err)
	}
	copy(pg.Data, "hello pager")
	p.MarkDirty(n1)
	p.SetCatalogRoot(n2)
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	p2, err := OpenPager(path)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer p2.Close()
	if p2.NumPages() != 3 {
		t.Errorf("NumPages() after reopen = %d, want 3", p2.NumPages())
	}
	if p2.CatalogRoot() != n2 {
		t.Errorf("CatalogRoot() after reopen = %d, want %d", p2.CatalogRoot(), n2)
	}
	pg2, err := p2.GetPage(n1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pg2.Data, []byte("hello pager")) {
		t.Errorf("page %d content = %q, want prefix %q", n1, pg2.Data[:16], "hello pager")
	}
}

func TestPagerFreeListReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "free.db")
	p, err := OpenPager(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	a, _ := p.AllocPage()
	b, _ := p.AllocPage()
	if err := p.FreePage(a); err != nil {
		t.Fatal(err)
	}
	c, err := p.AllocPage()
	if err != nil {
		t.Fatal(err)
	}
	if c != a {
		t.Errorf("AllocPage after Free = %d, want reused %d", c, a)
	}
	if p.NumPages() != 3 {
		t.Errorf("NumPages() = %d, want 3 (reuse must not grow file)", p.NumPages())
	}
	_ = b
	if err := p.FreePage(1); err == nil {
		t.Error("FreePage(1) should fail (header page)")
	}
	if _, err := p.GetPage(99); err == nil {
		t.Error("GetPage(99) should fail")
	}
}

func TestPagerEvictionWritesBackDirty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evict.db")
	// 缓存上限 3 页：顺序写 10 页，脏页被驱逐时必须写回。
	p, err := openPager(path, 256, 3)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		n, err := p.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		pg, err := p.GetPage(n)
		if err != nil {
			t.Fatal(err)
		}
		pg.Data[0] = byte(i + 1)
		p.MarkDirty(n)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	p2, err := openPager(path, 256, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	for i := 0; i < 10; i++ {
		pg, err := p2.GetPage(uint32(i + 2))
		if err != nil {
			t.Fatal(err)
		}
		if pg.Data[0] != byte(i+1) {
			t.Errorf("page %d byte0 = %d, want %d", i+2, pg.Data[0], i+1)
		}
	}
}

func TestPagerTornTailTruncated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torn.db")
	p, err := openPager(path, 256, 8)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := p.AllocPage()
	pg, _ := p.GetPage(n)
	pg.Data[0] = 42
	p.MarkDirty(n)
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	// 模拟撕裂写：文件尾部多出半页垃圾。
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	f.Close()

	p2, err := openPager(path, 256, 8)
	if err != nil {
		t.Fatalf("reopen with torn tail failed: %v", err)
	}
	defer p2.Close()
	st, _ := os.Stat(path)
	if st.Size() != 512 {
		t.Errorf("file size after truncation = %d, want 512", st.Size())
	}
	pg2, err := p2.GetPage(n)
	if err != nil {
		t.Fatal(err)
	}
	if pg2.Data[0] != 42 {
		t.Errorf("page %d byte0 = %d, want 42", n, pg2.Data[0])
	}
}

func TestPagerRejectsForeignFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foreign.db")
	if err := os.WriteFile(path, []byte("this is not a minidb file, just some text padding....."), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenPager(path); err == nil {
		t.Error("OpenPager on foreign file should fail")
	}
}
