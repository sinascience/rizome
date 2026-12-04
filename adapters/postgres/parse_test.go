package postgres

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sinascience/rizome/internal/core/model"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != got {
		t.Errorf("%s differs from golden (run go test -update to accept):\n%s", name, got)
	}
}

func describe(s *model.Schema) string {
	var b strings.Builder
	for _, id := range s.IDs() {
		n := s.Nodes[id]
		fmt.Fprintf(&b, "%-55s %s", id, n.Pos)
		if n.Parent != "" {
			fmt.Fprintf(&b, " parent=%s", n.Parent)
		}
		if n.Feature != "" {
			fmt.Fprintf(&b, " feature=%s", n.Feature)
		}
		if n.Online {
			b.WriteString(" online")
		}
		if len(n.Uses) > 0 {
			fmt.Fprintf(&b, " uses=%s", strings.Join(n.Uses, ","))
		}
		for _, r := range n.Requires {
			fmt.Fprintf(&b, " requires=[%s | %s]", r.SQL, r.Message)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestParseAcme(t *testing.T) {
	s, err := ParseDir(os.DirFS("../../testdata/acme-db"), "schema")
	if err != nil {
		t.Fatal(err)
	}
	got := describe(s)
	golden(t, "acme-nodes.txt", got)

	// Determinism: a second parse gives the same result.
	s2, err := ParseDir(os.DirFS("../../testdata/acme-db"), "schema")
	if err != nil {
		t.Fatal(err)
	}
	if describe(s2) != got {
		t.Error("second parse differs")
	}
}

func parse(t *testing.T, src string) ([]*model.Statement, model.Errors) {
	t.Helper()
	return ParseFile("schema/x.sql", src)
}

func ids(stmts []*model.Statement) []string {
	var out []string
	for _, st := range stmts {
		for _, n := range st.Nodes {
			out = append(out, n.ID)
		}
	}
	return out
}

func TestParseObjects(t *testing.T) {
	src := `
-- @rizome:feature x
CREATE TABLE IF NOT EXISTS app."Order" (
  id   int PRIMARY KEY,
  -- @engine:feature y
  cust bigint CONSTRAINT order_cust REFERENCES app.customer (id),
  note varchar(20) NOT NULL DEFAULT 'a;b' CHECK (note <> ''),
  ref  int REFERENCES other (id),
  UNIQUE (cust, note),
  CONSTRAINT order_ck CHECK (id > 0),
  FOREIGN KEY (cust) REFERENCES app.customer (id)
);
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS order_note ON ONLY app."Order" (note);
CREATE OR REPLACE VIEW v AS SELECT 1 AS "a;b";
CREATE FUNCTION f(a int, double precision, OUT r text, VARIADIC xs text[] DEFAULT '{}') RETURNS record
LANGUAGE plpgsql AS $body$ BEGIN -- @rizome:feature ignored-inside-body
  r := 'x;'; END $body$;
CREATE FUNCTION g(timestamp(3) with time zone, public.citext, character varying(9)) RETURNS int
LANGUAGE SQL BEGIN ATOMIC
  SELECT CASE WHEN true THEN 1 ELSE 2 END;
  SELECT 3;
END;
CREATE CONSTRAINT TRIGGER tg AFTER UPDATE OF note ON app."Order" FOR EACH ROW EXECUTE FUNCTION h();
CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA ext;
/* block /* nested */ comment; */
`
	stmts, errs := parse(t, src)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	want := []string{
		"table:app.Order",
		"column:app.Order.id",
		"column:app.Order.cust", "fk:app.Order.order_cust",
		"column:app.Order.note",
		"column:app.Order.ref", "fk:app.Order.Order_ref_fkey",
		"constraint:app.Order.Order_cust_note_key",
		"constraint:app.Order.order_ck",
		"fk:app.Order.Order_cust_fkey",
		"index:app.order_note",
		"view:public.v",
		"function:public.f(integer,double precision,text[])",
		"function:public.g(timestamp with time zone,citext,character varying)",
		"trigger:app.Order.tg",
		"extension:ext.pgcrypto",
	}
	if got := ids(stmts); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("ids:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	tbl := stmts[0].Nodes
	if tbl[0].Feature != "x" || tbl[2].Feature != "y" || tbl[3].Feature != "y" || tbl[1].Feature != "" {
		t.Errorf("features: %q %q %q %q", tbl[0].Feature, tbl[1].Feature, tbl[2].Feature, tbl[3].Feature)
	}
	if tbl[2].Pos.Line != 6 || stmts[0].Pos.Line != 3 {
		t.Errorf("positions: column %d, table %d", tbl[2].Pos.Line, stmts[0].Pos.Line)
	}
	if !stmts[1].Nodes[0].Online {
		t.Error("CONCURRENTLY index should be online")
	}
	if !strings.HasSuffix(stmts[4].SQL, "END") || !strings.HasPrefix(stmts[4].SQL, "CREATE FUNCTION g") {
		t.Errorf("atomic statement text: %q", stmts[4].SQL)
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		src  string
		code string
		line int
	}{
		{"ALTER TABLE t ADD COLUMN c int;", model.CodeForbiddenStatement, 1},
		{"\n\nDROP VIEW v;", model.CodeForbiddenStatement, 3},
		{"INSERT INTO t VALUES (1);", model.CodeForbiddenStatement, 1},
		{"GRANT SELECT ON t TO x;", model.CodeUnsupportedStmt, 1},
		{"CREATE SEQUENCE s;", model.CodeUnsupportedStmt, 1},
		{"CREATE TEMP TABLE t (a int);", model.CodeUnsupportedStmt, 1},
		{"CREATE TABLE t (a int) PARTITION BY RANGE (a);", model.CodeUnsupportedStmt, 1},
		{"CREATE INDEX ON t (a);", model.CodeUnnamedObject, 1},
		{"CREATE TABLE t (a int,\n CHECK (a > 0));", model.CodeUnnamedObject, 2},
		{"-- @rizome:colour red\nCREATE VIEW v AS SELECT 1;", model.CodeUnknownAnnotation, 1},
		{"CREATE VIEW v AS SELECT 1;\n-- @rizome:feature x\n", model.CodeDanglingAnnotation, 2},
		{"CREATE TABLE t (\n a int\n -- @rizome:feature x\n);", model.CodeDanglingAnnotation, 3},
		{"CREATE VIEW v AS\n -- @rizome:feature x\n SELECT 1;", model.CodeMisplacedAnnotation, 2},
		{"CREATE TABLE t (\n a int -- @rizome:feature x\n NOT NULL);", model.CodeMisplacedAnnotation, 2},
		{"CREATE TABLE t (\n -- @rizome:online\n a int);", model.CodeMisplacedAnnotation, 2},
		{"CREATE TABLE t (a int);\nCREATE TABLE t (b int);", model.CodeDuplicateNode, 2},
		{"CREATE VIEW v AS SELECT 'oops;", model.CodeSyntax, 1},
		{"CREATE FUNCTION f(int) AS $$ x", model.CodeSyntax, 1},
	}
	for _, c := range cases {
		stmts, errs := parse(t, c.src)
		if len(errs) == 0 {
			s := model.NewSchema()
			for _, st := range stmts {
				if err := s.Add(st); err != nil {
					errs = append(errs, err)
				}
			}
		}
		if len(errs) != 1 || errs[0].Code != c.code || errs[0].Pos.Line != c.line || errs[0].Pos.File != "schema/x.sql" {
			t.Errorf("%q:\n got %v\n want one %s at line %d", c.src, errs, c.code, c.line)
		}
		if len(errs) == 1 && errs[0].Fix == "" && errs[0].Code != model.CodeSyntax {
			t.Errorf("%q: error has no fix", c.src)
		}
	}
}
