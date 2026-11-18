package spike

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pgplex/pgschema/cmd/plan"
	"github.com/pgplex/pgschema/ir"
	"github.com/stripe/pg-schema-diff/pkg/diff"
	"github.com/stripe/pg-schema-diff/pkg/schema"
	"github.com/stripe/pg-schema-diff/pkg/tempdb"
)

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// ---------- pgschema ----------

// pgschemaPlan plans live DB (public) -> desired SQL file, using a second
// database on the same instance as pgschema's "plan database".
func pgschemaPlan(t *testing.T, p *pgInstance, liveDB, desiredFile string) (string, error) {
	human, _, err := pgschemaPlanSQL(t, p, liveDB, desiredFile)
	return human, err
}

// pgschemaPlanSQL also returns the raw SQL so a test can try to apply it.
func pgschemaPlanSQL(t *testing.T, p *pgInstance, liveDB, desiredFile string) (string, string, error) {
	t.Helper()
	planDB, _ := p.newDB(t)
	cfg := &plan.PlanConfig{
		Host: p.host, Port: p.port, DB: liveDB, User: "postgres", Password: "postgres",
		Schema: "public", File: desiredFile, ApplicationName: "rizome-spike", SSLMode: "disable",
		PlanDBHost: p.host, PlanDBPort: p.port, PlanDBDatabase: planDB,
		PlanDBUser: "postgres", PlanDBPassword: "postgres", PlanDBSSLMode: "disable",
	}
	provider, err := plan.CreateDesiredStateProvider(cfg)
	if err != nil {
		return "", "", fmt.Errorf("provider: %w", err)
	}
	defer func() { _ = provider.Stop() }()
	pl, err := plan.GeneratePlan(cfg, provider)
	if err != nil {
		return "", "", err
	}
	// "raw" is the untyped value of pgschema's internal plan.SQLFormatRaw.
	return pl.HumanColored(false), pl.ToSQL("raw"), nil
}

// irOf introspects the public schema with pgschema's public ir package.
func irOf(t *testing.T, db *sql.DB) *ir.IR {
	t.Helper()
	m, err := ir.NewInspector(db, nil).BuildIR(context.Background(), "public")
	if err != nil {
		t.Fatalf("BuildIR: %v", err)
	}
	return m
}

// node is the stub of our hash layer: an ID and the canonical JSON the hash
// is computed from.
type node struct {
	ID   string
	JSON string
}

func (n node) hash() string {
	s := sha256.Sum256([]byte(n.JSON))
	return hex.EncodeToString(s[:])[:12]
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// nodesFromIR splits pgschema's IR into per-node canonical definitions.
// Column position is dropped on purpose: column order is not part of a
// column node's identity (adding columns in a different order on a live DB
// must not be drift).
func nodesFromIR(m *ir.IR) map[string]node {
	out := map[string]node{}
	add := func(id string, v any) { out[id] = node{ID: id, JSON: mustJSON(v)} }
	s, ok := m.GetSchema("public")
	if !ok {
		return out
	}
	for _, tname := range sortedKeys(s.Tables) {
		tb := *s.Tables[tname]
		for _, c := range tb.Columns {
			cc := *c
			cc.Position = 0
			add(fmt.Sprintf("column:public.%s.%s", tname, c.Name), cc)
		}
		for _, cn := range sortedKeys(tb.Constraints) {
			c := tb.Constraints[cn]
			kind := "constraint"
			if c.Type == ir.ConstraintTypeForeignKey {
				kind = "fk"
			}
			add(fmt.Sprintf("%s:public.%s.%s", kind, tname, cn), c)
		}
		for _, in := range sortedKeys(tb.Indexes) {
			add("index:public."+in, tb.Indexes[in])
		}
		for _, tr := range sortedKeys(tb.Triggers) {
			add(fmt.Sprintf("trigger:public.%s.%s", tname, tr), tb.Triggers[tr])
		}
		tb.Columns, tb.Constraints, tb.Indexes, tb.Triggers = nil, nil, nil, nil
		add("table:public."+tname, tb)
	}
	for _, v := range sortedKeys(s.Views) {
		add("view:public."+v, s.Views[v])
	}
	for _, f := range sortedKeys(s.Functions) {
		fn := s.Functions[f]
		add(fmt.Sprintf("function:public.%s(%s)", fn.Name, fn.GetArguments()), fn)
	}
	return out
}

// ---------- pg-schema-diff ----------

func pgsdFactory(t *testing.T, p *pgInstance) tempdb.Factory {
	t.Helper()
	f, err := tempdb.NewOnInstanceFactory(context.Background(), func(ctx context.Context, dbName string) (*sql.DB, error) {
		return sql.Open("pgx", p.dsn(dbName))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func pgsdPlan(t *testing.T, p *pgInstance, live *sql.DB, desiredDir string) (string, error) {
	t.Helper()
	src, err := diff.DirSchemaSource([]string{desiredDir})
	if err != nil {
		return "", err
	}
	pl, err := diff.Generate(context.Background(), diff.DBSchemaSource(live), src,
		diff.WithTempDbFactory(pgsdFactory(t, p)), diff.WithIncludeSchemas("public"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, s := range pl.Statements {
		b.WriteString(s.ToSQL() + "\n")
		for _, h := range s.Hazards {
			b.WriteString("  -- hazard " + h.String() + "\n")
		}
	}
	return b.String(), nil
}

func pgsdHash(t *testing.T, db *sql.DB) string {
	t.Helper()
	h, err := schema.GetSchemaHash(context.Background(), db, schema.WithIncludeSchemas("public"))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// ---------- our own code (adapter side) ----------

// columnEdges lists column-level dependencies recorded by Postgres itself in
// pg_depend: views (via their _RETURN rule), indexes, constraints/FKs,
// trigger UPDATE OF columns, SQL-standard function bodies, defaults.
const columnEdgesSQL = `
SELECT pg_describe_object(d.classid, d.objid, d.objsubid)          AS dependent,
       pg_describe_object(d.refclassid, d.refobjid, d.refobjsubid) AS uses,
       d.deptype
FROM pg_depend d
JOIN pg_class rc ON rc.oid = d.refobjid AND d.refclassid = 'pg_class'::regclass
WHERE rc.relnamespace = 'public'::regnamespace
  AND d.refobjsubid > 0
  AND d.deptype IN ('n', 'a')
  AND NOT (d.classid = 'pg_class'::regclass AND d.objid = d.refobjid)   -- skip column->own table
ORDER BY 2, 1`
