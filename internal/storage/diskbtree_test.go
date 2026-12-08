package storage

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/sql"
)

// smallTree 建一棵 256 字节小页的磁盘 B+ 树，强制频繁分裂。
func smallTree(t *testing.T) (*Pager, *DiskBTree, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tree.db")
	p, err := openPager(path, 256, 16)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := NewDiskBTree(p)
	if err != nil {
		t.Fatal(err)
	}
	return p, tree, path
}

func TestDiskBTreeSplitsAndScanOrder(t *testing.T) {
	p, tree, _ := smallTree(t)
	defer p.Close()
	const n = 2000
	perm := rand.New(rand.NewSource(42)).Perm(n)
	for _, k := range perm {
		if err := tree.Insert(sql.IntVal(int64(k)), []byte(fmt.Sprintf("v%d", k))); err != nil {
			t.Fatalf("Insert(%d) failed: %v", k, err)
		}
	}
	if tree.Len() != n {
		t.Fatalf("Len() = %d, want %d", tree.Len(), n)
	}
	if h := tree.Height(); h < 3 {
		t.Errorf("Height() = %d, want >= 3 (2000 keys on 256B pages must split deep)", h)
	}
	kvs := tree.Scan()
	if err := tree.Err(); err != nil {
		t.Fatalf("Scan error: %v", err)
	}
	if len(kvs) != n {
		t.Fatalf("Scan returned %d entries, want %d", len(kvs), n)
	}
	for i, kv := range kvs {
		if kv.Key.Int != int64(i) {
			t.Fatalf("Scan()[%d].Key = %d, want %d", i, kv.Key.Int, i)
		}
		if string(kv.Val) != fmt.Sprintf("v%d", i) {
			t.Fatalf("Scan()[%d].Val = %q, want %q", i, kv.Val, fmt.Sprintf("v%d", i))
		}
	}
	for _, k := range []int64{0, 1, 999, 1999} {
		got, ok := tree.Get(sql.IntVal(k))
		if !ok || string(got) != fmt.Sprintf("v%d", k) {
			t.Errorf("Get(%d) = %q, %v; want %q, true", k, got, ok, fmt.Sprintf("v%d", k))
		}
	}
	if _, ok := tree.Get(sql.IntVal(2000)); ok {
		t.Error("Get(2000) should miss")
	}
}

func TestDiskBTreeReopen(t *testing.T) {
	p, tree, path := smallTree(t)
	for k := int64(0); k < 500; k++ {
		if err := tree.Insert(sql.IntVal(k), []byte(fmt.Sprintf("row-%d", k))); err != nil {
			t.Fatal(err)
		}
	}
	root := tree.RootPage()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	p2, err := openPager(path, 256, 16)
	if err != nil {
		t.Fatal(err)
	}
	defer p2.Close()
	tree2, err := OpenDiskBTree(p2, root)
	if err != nil {
		t.Fatal(err)
	}
	if tree2.Len() != 500 {
		t.Errorf("Len() after reopen = %d, want 500", tree2.Len())
	}
	got, ok := tree2.Get(sql.IntVal(499))
	if !ok || string(got) != "row-499" {
		t.Errorf("Get(499) after reopen = %q, %v; want %q, true", got, ok, "row-499")
	}
	kvs := tree2.Scan()
	if len(kvs) != 500 || kvs[0].Key.Int != 0 || kvs[499].Key.Int != 499 {
		t.Errorf("Scan after reopen: len=%d first/last wrong", len(kvs))
	}
}

func TestDiskBTreeUpsertDeleteRevive(t *testing.T) {
	p, tree, _ := smallTree(t)
	defer p.Close()
	_ = tree.Insert(sql.IntVal(7), []byte("a"))
	_ = tree.Insert(sql.IntVal(7), []byte("b")) // upsert
	if tree.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", tree.Len())
	}
	if got, _ := tree.Get(sql.IntVal(7)); string(got) != "b" {
		t.Errorf("Get after upsert = %q, want %q", got, "b")
	}
	if !tree.Delete(sql.IntVal(7)) {
		t.Fatal("Delete should return true")
	}
	if tree.Len() != 0 {
		t.Errorf("Len() after Delete = %d, want 0", tree.Len())
	}
	if _, ok := tree.Get(sql.IntVal(7)); ok {
		t.Error("Get after Delete should miss")
	}
	if tree.Delete(sql.IntVal(7)) {
		t.Error("second Delete should return false")
	}
	// 复活墓碑。
	_ = tree.Insert(sql.IntVal(7), []byte("c"))
	if tree.Len() != 1 {
		t.Errorf("Len() after revive = %d, want 1", tree.Len())
	}
	if got, ok := tree.Get(sql.IntVal(7)); !ok || string(got) != "c" {
		t.Errorf("Get after revive = %q, %v; want %q, true", got, ok, "c")
	}
	// 墓碑在 Scan 里不可见：删掉中间键后扫描跳过它。
	for k := int64(0); k < 10; k++ {
		_ = tree.Insert(sql.IntVal(k), []byte{byte(k)})
	}
	tree.Delete(sql.IntVal(5))
	kvs := tree.Scan()
	for _, kv := range kvs {
		if kv.Key.Int == 5 {
			t.Error("Scan must skip tombstoned key 5")
		}
	}
	if len(kvs) != 9 { // 0..9 共 10 键，删掉 5 后剩 9 个活键
		t.Errorf("Scan len = %d, want 9", len(kvs))
	}
	if tree.Len() != 9 {
		t.Errorf("Len() = %d, want 9", tree.Len())
	}
}

func TestDiskBTreeStringKeysAndOversized(t *testing.T) {
	p, tree, _ := smallTree(t)
	defer p.Close()
	for _, k := range []string{"banana", "apple", "cherry", "apple2"} {
		if err := tree.Insert(sql.StrVal(k), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	kvs := tree.Scan()
	want := []string{"apple", "apple2", "banana", "cherry"}
	if len(kvs) != len(want) {
		t.Fatalf("Scan len = %d, want %d", len(kvs), len(want))
	}
	for i, kv := range kvs {
		if kv.Key.Str != want[i] {
			t.Errorf("Scan()[%d].Key = %q, want %q", i, kv.Key.Str, want[i])
		}
	}
	// 256 字节页放不下 300 字节的值：必须报错而不是写坏页。
	if err := tree.Insert(sql.IntVal(1), []byte(strings.Repeat("y", 300))); err == nil {
		t.Error("oversized Insert should fail")
	}
	// 报错后树仍可用。
	if err := tree.Insert(sql.IntVal(1), []byte("ok")); err != nil {
		t.Errorf("Insert after oversized failure should work: %v", err)
	}
}

func TestDiskBTreeSequentialInserts(t *testing.T) {
	p, tree, _ := smallTree(t)
	defer p.Close()
	// 行号是顺序递增的：验证最右路径分裂正确（表的主写入模式）。
	const n = 5000
	for k := int64(1); k <= n; k++ {
		row := EncodeRow([]sql.Value{sql.IntVal(k), sql.StrVal(fmt.Sprintf("name-%d", k))})
		if err := tree.Insert(sql.IntVal(k), row); err != nil {
			t.Fatalf("Insert(%d) failed: %v", k, err)
		}
	}
	if tree.Len() != n {
		t.Fatalf("Len() = %d, want %d", tree.Len(), n)
	}
	raw, ok := tree.Get(sql.IntVal(2500))
	if !ok {
		t.Fatal("Get(2500) missed")
	}
	row, err := DecodeRow(raw)
	if err != nil {
		t.Fatal(err)
	}
	if row[1].Str != "name-2500" {
		t.Errorf("row 2500 name = %q, want %q", row[1].Str, "name-2500")
	}
}
