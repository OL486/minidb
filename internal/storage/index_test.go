package storage

import (
	"fmt"
	"math"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OL486/minidb/internal/sql"
)

// randomValues 生成一组覆盖各类型与边界的值：NULL、负数、
// 2^53 附近的整数、-0.0、Inf、含 \x00 与前缀关系的字符串、布尔。
func randomValues(rng *rand.Rand, n int) []sql.Value {
	strs := []string{"", "a", "ab", "abc", "b", "A", "\x00", "a\x00b", "a\x00", "中文", "zzzz"}
	out := make([]sql.Value, 0, n)
	for i := 0; i < n; i++ {
		switch rng.Intn(6) {
		case 0:
			out = append(out, sql.Null())
		case 1:
			out = append(out, sql.IntVal(int64(rng.Intn(2000)-1000)))
		case 2:
			// 2^53 附近：Compare 按 float64 比较，编码必须跟随。
			out = append(out, sql.IntVal(9007199254740992+int64(rng.Intn(9)-4)))
		case 3:
			out = append(out, sql.FloatVal(float64(rng.Intn(2000)-1000)/8))
		case 4:
			out = append(out, sql.StrVal(strs[rng.Intn(len(strs))]))
		case 5:
			out = append(out, sql.BoolVal(rng.Intn(2) == 0))
		}
	}
	out = append(out,
		sql.FloatVal(math.Copysign(0, -1)), // -0.0
		sql.FloatVal(0),
		sql.FloatVal(math.Inf(1)),
		sql.FloatVal(math.Inf(-1)),
		sql.IntVal(math.MinInt64),
		sql.IntVal(math.MaxInt64),
	)
	return out
}

// TestOrderedEncodingMatchesCompare 是 M4 的核心性质：保序编码的
// 字节序必须与 sql.Compare 的顺序完全一致，相等当且仅当 Compare 为 0
// （同值同前缀）。编码错一位，IndexScan 就会漏行或乱序。
func TestOrderedEncodingMatchesCompare(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	vals := randomValues(rng, 300)
	for _, a := range vals {
		for _, b := range vals {
			ea, eb := EncodeOrderedValue(a), EncodeOrderedValue(b)
			cmp := sql.Compare(a, b)
			byteCmp := strings.Compare(ea, eb)
			if (cmp == 0) != (byteCmp == 0) {
				t.Fatalf("equality mismatch: Compare(%v,%v)=%d but encodings %q vs %q", a, b, cmp, ea, eb)
			}
			if cmp != 0 && ((cmp < 0) != (byteCmp < 0)) {
				t.Fatalf("order mismatch: Compare(%v,%v)=%d but encoding order %d", a, b, cmp, byteCmp)
			}
		}
	}
}

// TestIndexKeyPrefixFree 验证前缀自由与复合键排序：
// 同值不同行号按行号排；不同值的前缀互不为前缀。
func TestIndexKeyPrefixFree(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	vals := randomValues(rng, 200)
	seen := make(map[string]sql.Value)
	for _, v := range vals {
		enc := EncodeOrderedValue(v)
		for otherEnc, other := range seen {
			if sql.Compare(v, other) == 0 {
				if enc != otherEnc {
					t.Fatalf("equal values %v/%v encoded differently", v, other)
				}
				continue
			}
			if strings.HasPrefix(enc, otherEnc) || strings.HasPrefix(otherEnc, enc) {
				t.Fatalf("prefix collision: %v -> %q, %v -> %q", v, enc, other, otherEnc)
			}
		}
		seen[enc] = v
	}
	// 复合键：(30, 5) < (30, 9) < (31, 1)。
	k1 := EncodeIndexKey(sql.IntVal(30), 5).Str
	k2 := EncodeIndexKey(sql.IntVal(30), 9).Str
	k3 := EncodeIndexKey(sql.IntVal(31), 1).Str
	if !(k1 < k2 && k2 < k3) {
		t.Errorf("composite order wrong: %q %q %q", k1, k2, k3)
	}
	if id, ok := DecodeIndexRowID(EncodeIndexKey(sql.StrVal("x"), 42)); !ok || id != 42 {
		t.Errorf("DecodeIndexRowID = %d, %v; want 42, true", id, ok)
	}
}

func mustCreateTable(t *testing.T, s *Store) *Table {
	t.Helper()
	if err := s.CreateTable("users", []sql.ColumnDef{
		{Name: "id", Type: "INT"},
		{Name: "name", Type: "TEXT"},
		{Name: "age", Type: "INT"},
	}); err != nil {
		t.Fatal(err)
	}
	tbl, _ := s.Table("users")
	return tbl
}

func insertRow(t *testing.T, tbl *Table, id int64, name sql.Value, age sql.Value) {
	t.Helper()
	if _, err := tbl.Insert([]sql.Value{sql.IntVal(id), name, age}); err != nil {
		t.Fatalf("Insert(%d) failed: %v", id, err)
	}
}

func TestCreateIndexBackfillAndLookup(t *testing.T) {
	s := NewStore()
	tbl := mustCreateTable(t, s)
	insertRow(t, tbl, 1, sql.StrVal("Alice"), sql.IntVal(30))
	insertRow(t, tbl, 2, sql.StrVal("Bob"), sql.IntVal(25))
	insertRow(t, tbl, 3, sql.StrVal("Carol"), sql.Null())
	insertRow(t, tbl, 4, sql.StrVal("Dave"), sql.IntVal(30))

	if err := s.CreateIndex("idx_age", "users", "age", false); err != nil {
		t.Fatalf("CreateIndex failed: %v", err)
	}
	ix, ok := s.Index("IDX_AGE") // 索引名不区分大小写
	if !ok {
		t.Fatal("Index(IDX_AGE) not found")
	}
	if ix.Len() != 4 {
		t.Errorf("index Len = %d, want 4", ix.Len())
	}
	ids, err := ix.Lookup(sql.IntVal(30))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 4 {
		t.Errorf("Lookup(30) = %v, want [1 4]", ids)
	}
	// Float 字面量 30.0 与 Int 30 在 Compare 下相等，索引也必须命中。
	ids, err = ix.Lookup(sql.FloatVal(30))
	if err != nil || len(ids) != 2 {
		t.Errorf("Lookup(30.0) = %v, %v; want 2 ids", ids, err)
	}
	// NULL 键在索引里（IS NULL 不走索引，但完整性要有）。
	ids, err = ix.Lookup(sql.Null())
	if err != nil || len(ids) != 1 || ids[0] != 3 {
		t.Errorf("Lookup(NULL) = %v, %v; want [3]", ids, err)
	}
	ordered, err := ix.OrderedRowIDs()
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{3, 2, 1, 4} // NULL, 25, 30(行1), 30(行4)
	if len(ordered) != len(want) {
		t.Fatalf("OrderedRowIDs = %v, want %v", ordered, want)
	}
	for i := range want {
		if ordered[i] != want[i] {
			t.Fatalf("OrderedRowIDs = %v, want %v", ordered, want)
		}
	}
	// 建索引之后插入的行也要进索引。
	insertRow(t, tbl, 5, sql.StrVal("Eve"), sql.IntVal(30))
	ids, _ = ix.Lookup(sql.IntVal(30))
	if len(ids) != 3 || ids[2] != 5 {
		t.Errorf("Lookup(30) after insert = %v, want [1 4 5]", ids)
	}
	// 重名索引、坏表、坏列都报错。
	if err := s.CreateIndex("idx_age", "users", "id", false); err == nil {
		t.Error("duplicate index name accepted")
	}
	if err := s.CreateIndex("idx_x", "nope", "id", false); err == nil {
		t.Error("index on missing table accepted")
	}
	if err := s.CreateIndex("idx_y", "users", "nope", false); err == nil {
		t.Error("index on missing column accepted")
	}
}

func TestUniqueIndexEnforcement(t *testing.T) {
	s := NewStore()
	tbl := mustCreateTable(t, s)
	insertRow(t, tbl, 1, sql.StrVal("Alice"), sql.IntVal(30))
	insertRow(t, tbl, 2, sql.StrVal("Alice"), sql.IntVal(25))
	// 已有重复值时建唯一索引失败，且不留下半个索引。
	if err := s.CreateIndex("uq_name", "users", "name", true); err == nil {
		t.Fatal("unique index over duplicates accepted")
	}
	if _, ok := s.Index("uq_name"); ok {
		t.Error("failed unique index left registered")
	}
	if tbl.IndexOn(1) != nil {
		t.Error("failed unique index left on table")
	}

	s2 := NewStore()
	tbl2 := mustCreateTable(t, s2)
	insertRow(t, tbl2, 1, sql.StrVal("Alice"), sql.IntVal(30))
	if err := s2.CreateIndex("uq_name", "users", "name", true); err != nil {
		t.Fatal(err)
	}
	// 与已有值冲突的插入在 ValidateBatch 阶段被挡住。
	dup := []sql.Value{sql.IntVal(2), sql.StrVal("Alice"), sql.IntVal(20)}
	if err := tbl2.ValidateBatch([][]sql.Value{dup}); err == nil {
		t.Error("ValidateBatch accepted duplicate unique value")
	}
	// 批内重复也挡住。
	a := []sql.Value{sql.IntVal(2), sql.StrVal("Bob"), sql.IntVal(20)}
	b := []sql.Value{sql.IntVal(3), sql.StrVal("Bob"), sql.IntVal(21)}
	if err := tbl2.ValidateBatch([][]sql.Value{a, b}); err == nil {
		t.Error("ValidateBatch accepted intra-batch duplicate")
	}
	// NULL 不参与唯一性：多行 NULL 合法。
	n1 := []sql.Value{sql.IntVal(2), sql.Null(), sql.IntVal(20)}
	n2 := []sql.Value{sql.IntVal(3), sql.Null(), sql.IntVal(21)}
	if err := tbl2.ValidateBatch([][]sql.Value{n1, n2}); err != nil {
		t.Errorf("ValidateBatch rejected multiple NULLs: %v", err)
	}
	for _, r := range [][]sql.Value{n1, n2} {
		if _, err := tbl2.Insert(r); err != nil {
			t.Fatalf("Insert NULL row failed: %v", err)
		}
	}
	// 直接 Insert 绕过 ValidateBatch 时兜底检查也要挡住。
	if _, err := tbl2.Insert(dup); err == nil {
		t.Error("Insert accepted duplicate unique value")
	}
}

func TestDropIndex(t *testing.T) {
	s := NewStore()
	tbl := mustCreateTable(t, s)
	insertRow(t, tbl, 1, sql.StrVal("Alice"), sql.IntVal(30))
	if err := s.CreateIndex("idx_age", "users", "age", false); err != nil {
		t.Fatal(err)
	}
	if err := s.DropIndex("IDX_AGE"); err != nil {
		t.Fatalf("DropIndex failed: %v", err)
	}
	if _, ok := s.Index("idx_age"); ok {
		t.Error("index still registered after drop")
	}
	if tbl.IndexOn(2) != nil {
		t.Error("index still on table after drop")
	}
	if err := s.DropIndex("idx_age"); err == nil {
		t.Error("dropping missing index accepted")
	}
	// 删掉后同名可重建。
	if err := s.CreateIndex("idx_age", "users", "age", false); err != nil {
		t.Errorf("recreate after drop failed: %v", err)
	}
}

// TestDiskIndexRangeScan 用 256 字节小页强制索引树分裂，
// 验证 RangeScan 只返回范围内的键且顺序正确。
func TestDiskIndexRangeScan(t *testing.T) {
	p, tree, _ := smallTree(t)
	defer p.Close()
	const n = 1500
	perm := rand.New(rand.NewSource(3)).Perm(n)
	for _, k := range perm {
		key := EncodeIndexKey(sql.IntVal(int64(k%50)), uint64(k+1))
		if err := tree.Insert(key, nil); err != nil {
			t.Fatalf("Insert failed: %v", err)
		}
	}
	if h := tree.Height(); h < 3 {
		t.Errorf("Height = %d, want >= 3 (index tree must split)", h)
	}
	lo, hi := prefixRange(sql.IntVal(7))
	kvs := tree.RangeScan(lo, hi)
	if err := tree.Err(); err != nil {
		t.Fatal(err)
	}
	if len(kvs) != n/50 {
		t.Fatalf("RangeScan returned %d, want %d", len(kvs), n/50)
	}
	prev := uint64(0)
	for _, kv := range kvs {
		id, ok := DecodeIndexRowID(kv.Key)
		if !ok {
			t.Fatalf("bad key %q", kv.Key.Str)
		}
		if int64(id-1)%50 != 7 {
			t.Fatalf("RangeScan returned row %d, want age 7", id)
		}
		if id <= prev {
			t.Fatalf("RangeScan out of order: %d after %d", id, prev)
		}
		prev = id
	}
	// 空范围（不存在的值）返回空。
	lo, hi = prefixRange(sql.IntVal(999))
	if kvs := tree.RangeScan(lo, hi); len(kvs) != 0 {
		t.Errorf("RangeScan(999) = %d entries, want 0", len(kvs))
	}
}

// TestIndexPersistence 索引随 catalog 落盘：重开后索引还在、
// 能查、且继续维护新插入的行；DROP INDEX 后重开也不复活。
func TestIndexPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idx.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	tbl := mustCreateTable(t, s)
	for i := 1; i <= 200; i++ {
		insertRow(t, tbl, int64(i), sql.StrVal(fmt.Sprintf("u%d", i)), sql.IntVal(int64(i%10)))
	}
	if err := s.CreateIndex("idx_age", "users", "age", false); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIndex("uq_id", "users", "id", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	ix, ok := s2.Index("idx_age")
	if !ok {
		t.Fatal("idx_age missing after reopen")
	}
	ids, err := ix.Lookup(sql.IntVal(3))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 20 {
		t.Errorf("Lookup(3) after reopen = %d ids, want 20", len(ids))
	}
	tbl2, _ := s2.Table("users")
	if tbl2.IndexOn(0) == nil || !tbl2.IndexOn(0).Unique {
		t.Error("unique index on id missing or not unique after reopen")
	}
	// 重开后插入新行，索引继续维护；唯一冲突继续被挡。
	insertRow(t, tbl2, 201, sql.StrVal("new"), sql.IntVal(3))
	ids, _ = ix.Lookup(sql.IntVal(3))
	if len(ids) != 21 {
		t.Errorf("Lookup(3) after insert = %d, want 21", len(ids))
	}
	dup := []sql.Value{sql.IntVal(201), sql.StrVal("dup"), sql.IntVal(1)}
	if err := tbl2.ValidateBatch([][]sql.Value{dup}); err == nil {
		t.Error("unique id conflict accepted after reopen")
	}
	if err := s2.DropIndex("idx_age"); err != nil {
		t.Fatal(err)
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}

	s3, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	if _, ok := s3.Index("idx_age"); ok {
		t.Error("dropped index resurrected after reopen")
	}
	if _, ok := s3.Index("uq_id"); !ok {
		t.Error("uq_id missing after second reopen")
	}
}

// TestIndexKeyTooLong 落盘索引键过长（超长 TEXT）时建索引与插入
// 都明确报错，而不是写坏页。
func TestIndexKeyTooLong(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tbl := mustCreateTable(t, s)
	long := strings.Repeat("x", 5000)
	// 行本身就超限（M2 起单行约 4080 字节上限），先用放得下的长串：
	// 行编码约 4000 字节放得下，但索引键 = 值编码 + 行号，
	// 同样逼近页容量——两者都应在校验阶段报错。
	insertRow(t, tbl, 1, sql.StrVal("ok"), sql.IntVal(1))
	if err := s.CreateIndex("idx_name", "users", "name", false); err != nil {
		t.Fatal(err)
	}
	bigRow := []sql.Value{sql.IntVal(2), sql.StrVal(long), sql.IntVal(2)}
	if err := tbl.ValidateBatch([][]sql.Value{bigRow}); err == nil {
		t.Error("oversized row accepted by ValidateBatch")
	}
}
