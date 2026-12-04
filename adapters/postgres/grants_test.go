package postgres

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/sinascience/rizome/internal/core/model"
)

const billingSchema = "CREATE SCHEMA billing;"

const billingTable = `-- @rizome:feature billing
CREATE TABLE billing.inv (id int PRIMARY KEY, total int);`

const billingFunc = `CREATE FUNCTION billing.total(i int) RETURNS int
LANGUAGE sql SECURITY DEFINER SET search_path = billing
BEGIN ATOMIC SELECT total FROM billing.inv WHERE id = i; END;`

const billingGrants = `
REVOKE ALL ON FUNCTION billing.total(integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION billing.total(int4) TO app_reader;`

func billing(withGrants bool) map[string]string {
	f := billingFunc
	if withGrants {
		f += billingGrants
	}
	return map[string]string{"schema/schemas/billing.sql": billingSchema, "schema/tables/inv.sql": billingTable, "schema/functions/total.sql": f}
}

const totalID = "function:billing.total(integer)"

func TestSchemasAndGrants(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		ctx := context.Background()
		plain, granted := schemaOf(t, billing(false)), schemaOf(t, billing(true))
		if len(granted.Grants) != 2 || granted.Grants[1].Grant.Targets[0] != totalID || granted.Grants[1].Grant.Roles[0] != "app_reader" {
			t.Fatalf("grants: %+v", granted.Grants)
		}
		a, b := analyze(t, s, plain), analyze(t, s, granted)
		g := b.Catalog.Graph
		if g.Nodes["schema:billing"] == nil || !slices.Contains(g.Uses("table:billing.inv"), "schema:billing") {
			t.Fatalf("schema node or edge missing: %v", g.Uses("table:billing.inv"))
		}
		if a.Hashes[totalID].Full == b.Hashes[totalID].Full {
			t.Error("privileges must be part of the function's hash (FN-6)")
		}
		if a.Hashes["table:billing.inv"] != b.Hashes["table:billing.inv"] {
			t.Error("a function grant must not change the table")
		}
		if got := b.Catalog.Functions[totalID].ACL; got != "app_reader=EXECUTE" {
			t.Errorf("acl %q", got)
		}

		// Render -> parse -> build reproduces schema, function and privileges.
		files := map[string]string{}
		for _, st := range b.Catalog.Render(b.Order, nil, func(id string) *model.Node { return granted.Nodes[id] }) {
			files["schema/"+st.File] += st.SQL + ";\n"
		}
		again := analyze(t, s, schemaOf(t, files))
		for id, h := range b.Hashes {
			if again.Hashes[id] != h {
				t.Errorf("%s changed in the render round trip", id)
			}
		}

		// Plans in both directions validate; the grant one carries AUTHZ_UPDATE.
		declared := func(id string) bool { return granted.Nodes[id] != nil }
		p, errs := MakePlan(ctx, built(t, s, plain), built(t, s, granted), declared, nil)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		sql := p.SQL()
		if !strings.Contains(sql, "REVOKE ALL ON FUNCTION billing.total(integer) FROM PUBLIC") ||
			!strings.Contains(sql, "GRANT EXECUTE ON FUNCTION billing.total(integer) TO app_reader") || !hasHazard(p, "AUTHZ_UPDATE") {
			t.Errorf("grant plan:\n%s", sql)
		}
		if p, errs = MakePlan(ctx, built(t, s, granted), built(t, s, plain), declared, nil); len(errs) > 0 {
			t.Fatal(errs)
		} else if !strings.Contains(p.SQL(), "GRANT EXECUTE ON FUNCTION billing.total(integer) TO PUBLIC") {
			t.Errorf("revoke plan:\n%s", p.SQL())
		}
		if p, errs = MakePlan(ctx, built(t, s, granted), built(t, s, granted), declared, nil); len(errs) > 0 || !p.Empty() {
			t.Errorf("same schema planned %v\n%s", errs, p.SQL())
		}
		empty := tempDB(t, s)
		if p, errs = MakePlan(ctx, empty, built(t, s, granted), declared, nil); len(errs) > 0 {
			t.Fatalf("create from nothing: %v", errs)
		} else if !strings.Contains(p.SQL(), `CREATE SCHEMA "billing"`) {
			t.Errorf("no CREATE SCHEMA:\n%s", p.SQL())
		}
	})
}

func TestUndeclaredSchemaFails(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		sch := schemaOf(t, map[string]string{"schema/t.sql": "CREATE TABLE billing.inv (id int);"})
		_, errs := Analyze(context.Background(), tempDB(t, s), sch)
		if len(errs) != 1 || errs[0].Code != CodeMissingDependency {
			t.Fatalf("got %v", errs)
		}
	})
}

func TestGrantParseErrors(t *testing.T) {
	for src, code := range map[string]string{
		"GRANT SELECT ON TABLE t TO app;":                             model.CodeUnsupportedStmt,
		"GRANT app TO bob;":                                           model.CodeUnsupportedStmt,
		"GRANT EXECUTE ON FUNCTION f() TO CURRENT_USER;":              model.CodeUnsupportedStmt,
		"-- @rizome:feature x\nGRANT EXECUTE ON FUNCTION f() TO app;": model.CodeMisplacedAnnotation,
	} {
		_, errs := ParseFile("schema/g.sql", src)
		if len(errs) == 0 || errs[0].Code != code {
			t.Errorf("%q: got %v, want %s", src, errs, code)
		}
	}
	s := schemaOf(t, map[string]string{"g.sql": "GRANT EXECUTE ON FUNCTION nope(int) TO app;"})
	if errs := CheckGrants(s); len(errs) != 1 || errs[0].Node != "function:public.nope(integer)" || errs[0].Pos.Line != 1 {
		t.Errorf("undeclared target: %v", errs)
	}
	if _, ok := model.ParseID("schema:billing"); !ok {
		t.Error("schema IDs must parse")
	}
}

func hasHazard(p *Plan, typ string) bool {
	for _, h := range p.Hazards {
		if h.Type == typ {
			return true
		}
	}
	return false
}
