package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sinascience/rizome/internal/core/model"
)

func schemaOf(t *testing.T, files map[string]string) *model.Schema {
	t.Helper()
	s := model.NewSchema()
	for _, name := range sortedKeys(files) {
		stmts, errs := ParseFile(name, files[name])
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		for _, st := range stmts {
			if err := s.Add(st); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s
}

func built(t *testing.T, s *Scratch, sch *model.Schema) *TempDB {
	t.Helper()
	db := tempDB(t, s)
	if errs := Build(context.Background(), db.DB, sch); len(errs) > 0 {
		t.Fatal(errs)
	}
	return db
}

const accountText = `CREATE TABLE account (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  org text,
  email text
);
-- @rizome:online
CREATE INDEX account_org_email ON account (org, email);
CREATE VIEW account_view AS SELECT id, org, email FROM account;`

// The PRD's running example: email text -> citext under a view and an
// online index. The view is dropped and recreated in the transaction, the
// index rebuilt CONCURRENTLY afterwards.
func TestPlanAlterWithDependents(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		before := schemaOf(t, map[string]string{"a.sql": accountText})
		after := schemaOf(t, map[string]string{"a.sql": "CREATE EXTENSION citext;\n" + strings.Replace(accountText, "email text", "email citext", 1)})
		online := map[string]bool{"index:public.account_org_email": true}
		declared := func(id string) bool { return before.Nodes[id] != nil || after.Nodes[id] != nil }
		p, errs := MakePlan(context.Background(), built(t, s, before), built(t, s, after), declared, online)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		var hz []string
		for _, h := range p.Hazards {
			hz = append(hz, h.Type)
		}
		got := p.SQL() + fmt.Sprintf("-- cost: %s\n-- hazards: %s\n-- recreated: %s\n", p.Cost, strings.Join(hz, ", "), strings.Join(p.Dropped, ", "))
		golden(t, fmt.Sprintf("plan-citext-pg%d.txt", s.Major), got)
		if len(p.Steps) != 2 || !p.Steps[1].Online || !strings.Contains(p.Steps[1].Statements[0], "CONCURRENTLY") {
			t.Errorf("want a transaction and an online step:\n%s", got)
		}
	})
}

func TestPlanNoChange(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		sch := acmeSchema(t)
		p, errs := MakePlan(context.Background(), built(t, s, sch), built(t, s, sch), func(id string) bool { return sch.Nodes[id] != nil }, nil)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		if !p.Empty() {
			t.Errorf("plan for identical schemas:\n%s", p.SQL())
		}
	})
}

// Render -> parse -> build reproduces the catalog (pull and clones rely on it).
func TestRenderRoundTrip(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		src := acmeSchema(t)
		a := analyze(t, s, src)
		stmts := a.Catalog.Render(a.Order, nil, func(id string) *model.Node { return src.Nodes[id] })
		files := map[string]string{}
		for _, st := range stmts {
			files["schema/"+st.File] += st.SQL + ";\n"
		}
		if s.Major == 18 {
			golden(t, "acme-render-pg18.sql", Script(stmts))
		}
		again := schemaOf(t, files)
		b := analyze(t, s, again)
		for id, h := range a.Hashes {
			if b.Hashes[id] != h {
				t.Errorf("%s: %s after round trip, want %s\n%s\n%s", id, b.Hashes[id].Full, h.Full, b.Catalog.Graph.Nodes[id].Def, a.Catalog.Graph.Nodes[id].Def)
			}
			if again.Nodes[id] == nil || again.Nodes[id].Feature != src.Nodes[id].Feature {
				t.Errorf("%s: annotations lost", id)
			}
		}
	})
}
