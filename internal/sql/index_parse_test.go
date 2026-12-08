package sql

import (
	"strings"
	"testing"
)

func TestParseCreateIndex(t *testing.T) {
	stmt, err := Parse("CREATE INDEX idx_age ON users (age)")
	if err != nil {
		t.Fatal(err)
	}
	ci, ok := stmt.(*CreateIndexStmt)
	if !ok {
		t.Fatalf("stmt is %T, want *CreateIndexStmt", stmt)
	}
	if ci.Name != "idx_age" || ci.Table != "users" || ci.Col != "age" || ci.Unique {
		t.Errorf("CreateIndexStmt = %+v", ci)
	}

	stmt, err = Parse("create unique index UQ_Name on Users (name);")
	if err != nil {
		t.Fatal(err)
	}
	ci, ok = stmt.(*CreateIndexStmt)
	if !ok || !ci.Unique || ci.Name != "UQ_Name" {
		t.Errorf("unique stmt = %+v (%T)", stmt, stmt)
	}
}

func TestParseDropIndexAndExplain(t *testing.T) {
	stmt, err := Parse("DROP INDEX idx_age")
	if err != nil {
		t.Fatal(err)
	}
	if di, ok := stmt.(*DropIndexStmt); !ok || di.Name != "idx_age" {
		t.Errorf("stmt = %+v (%T)", stmt, stmt)
	}

	stmt, err = Parse("EXPLAIN SELECT name FROM users WHERE age = 30")
	if err != nil {
		t.Fatal(err)
	}
	ex, ok := stmt.(*ExplainStmt)
	if !ok || ex.Select == nil || ex.Select.Table != "users" {
		t.Errorf("stmt = %+v (%T)", stmt, stmt)
	}
}

func TestParseIndexErrors(t *testing.T) {
	cases := []struct {
		src  string
		want string
	}{
		{"CREATE INDEX idx ON users (age, id)", "单列索引"},
		{"CREATE INDEX idx users (age)", "ON"},
		{"CREATE UNIQUE TABLE t (a INT)", "需要 INDEX"},
		{"CREATE FOO t (a INT)", "TABLE 或 [UNIQUE] INDEX"},
		{"CREATE INDEX ON users (age)", "索引名"},
		{"DROP TABLE users", "DROP INDEX"},
		{"DROP INDEX", "索引名"},
		{"EXPLAIN INSERT INTO users VALUES (1)", "EXPLAIN 后面需要 SELECT"},
		{"EXPLAIN", "EXPLAIN 后面需要 SELECT"},
	}
	for _, c := range cases {
		_, err := Parse(c.src)
		if err == nil {
			t.Errorf("Parse(%q) succeeded, want error containing %q", c.src, c.want)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("Parse(%q) error = %v, want containing %q", c.src, err, c.want)
		}
	}
}

func TestIsExplain(t *testing.T) {
	if !IsExplain("EXPLAIN SELECT * FROM t") || !IsExplain("  explain select 1") {
		t.Error("IsExplain should match EXPLAIN statements")
	}
	if IsExplain("SELECT * FROM t") || IsExplain("") {
		t.Error("IsExplain matched non-EXPLAIN")
	}
}
