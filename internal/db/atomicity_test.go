package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// 语句级原子性（M3）：多行 INSERT 里任何一行不合法，
// 一行都不写——内存里看不见，重启后也看不见。

func TestInsertErrorAtomicity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("CREATE TABLE t (id INT, v TEXT)"); err != nil {
		t.Fatal(err)
	}
	// 第 2 行类型错误：整批拒绝。
	if _, err := d.Exec("INSERT INTO t VALUES (1, 'a'), ('bad', 'b'), (3, 'c')"); err == nil {
		t.Fatal("类型错误的多行 INSERT 应报错")
	}
	if got := mustCount(t, d, "t"); got != 0 {
		t.Errorf("报错后表里有 %d 行，期望 0（写了一半）", got)
	}
	// 超大行（超过页容量）：整批拒绝，且前面的好行也不写。
	big := strings.Repeat("x", 5000)
	if _, err := d.Exec("INSERT INTO t VALUES (1, 'a'), (2, '" + big + "')"); err == nil {
		t.Fatal("超大行的多行 INSERT 应报错")
	}
	if got := mustCount(t, d, "t"); got != 0 {
		t.Errorf("超大行报错后表里有 %d 行，期望 0", got)
	}
	// 合法批次正常写入，重启后仍在。
	if _, err := d.Exec("INSERT INTO t VALUES (1, 'a'), (2, 'b')"); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()
	if got := mustCount(t, d2, "t"); got != 2 {
		t.Errorf("重启后 %d 行，期望 2", got)
	}
}
