package app

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sinascience/rizome/adapters/postgres"
	"github.com/sinascience/rizome/internal/core/changeset"
	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/profile"
	"github.com/sinascience/rizome/internal/core/state"
	"github.com/sinascience/rizome/internal/core/version"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// These tests need Docker and the rizome-scratch:14 and :18 images. They
// only talk to containers they start.

var (
	mu         sync.Mutex
	scratches  = map[string]*postgres.Scratch{}
	containers []*tcpg.PostgresContainer
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, c := range containers {
		_ = testcontainers.TerminateContainer(c)
	}
	os.Exit(code)
}

func scratch(t *testing.T, v string) *postgres.Scratch {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (needs Docker)")
	}
	mu.Lock()
	defer mu.Unlock()
	if s := scratches[v]; s != nil {
		return s
	}
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "rizome-scratch:"+v, tcpg.WithDatabase("postgres"),
		tcpg.WithUsername("postgres"), tcpg.WithPassword("postgres"), tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatalf("start rizome-scratch:%s: %v", v, err)
	}
	containers = append(containers, c)
	url, _ := c.ConnectionString(ctx, "sslmode=disable")
	s, err := postgres.OpenScratch(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	scratches[v] = s
	return s
}

// acmeProject copies the sample into a temp dir (the cache must not land
// in testdata) and opens it with test scratch servers.
func acmeProject(t *testing.T) *Project {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../../testdata/acme-db")); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(dir, ".rizome"))
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	p.UseScratch(scratch(t, "14"))
	return p
}

// The sample round-trips: parse -> hash -> compare with the hashes its
// changesets and versions record.
func TestAcmeRoundTrip(t *testing.T) {
	ctx := context.Background()
	p := acmeProject(t)
	l, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, id := range l.Tree.Order {
		h := changeset.History(l.Changesets, id)
		if len(h) == 0 {
			t.Errorf("%s: no changeset", id)
			continue
		}
		if last := h[len(h)-1]; last.New != l.Tree.Nodes[id].Hash {
			t.Errorf("%s: schema hashes to %s, latest changeset %s says %s", id, l.Tree.Nodes[id].Hash, last.Changeset, last.New)
		}
	}
	for _, v := range l.Versions {
		for id, h := range v.Nodes {
			if v.Name != "clinic-basic/2.3.0" && l.Tree.Hash(id) != h {
				t.Errorf("%s pins %s@%s, schema hashes to %s", v.Name, id, h, l.Tree.Hash(id))
			}
		}
		if graph.Snapshot(v.Nodes) != v.Snapshot {
			t.Errorf("%s: snapshot mismatch", v.Name)
		}
	}
	res, perrs := profile.Resolve("clinic-basic", l.Profiles, l.Tree)
	if len(perrs) > 0 || len(res.Shipped) != 14 || len(res.Behavioural) != 1 {
		t.Errorf("clinic-basic: %d shipped, behavioural %v, errors %v", len(res.Shipped), res.Behavioural, perrs)
	}
	pro, _ := profile.Resolve("clinic-pro", l.Profiles, l.Tree)
	if !pro.Ships("view:public.account_view") || len(pro.LeftOut) != 0 {
		t.Errorf("clinic-pro left out %v", pro.LeftOut)
	}

	// Determinism: a fresh store computes the identical tree.
	p.UseCache(t.TempDir())
	again, errs := p.Load(ctx, p.WorkingTree())
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if graph.Snapshot(hashesOf(again.Tree)) != graph.Snapshot(hashesOf(l.Tree)) || strings.Join(again.Tree.Order, ",") != strings.Join(l.Tree.Order, ",") {
		t.Error("second computation differs")
	}
}

func targetDB(t *testing.T, v string) string {
	t.Helper()
	s := scratch(t, v)
	db, err := s.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Drop)
	return db.URL
}

func TestApplyVersions(t *testing.T) {
	for _, v := range []string{"14", "18"} {
		t.Run("pg"+v, func(t *testing.T) {
			ctx := context.Background()
			p := acmeProject(t)
			url := targetDB(t, v)
			o := PlanOptions{DB: url, DesiredOptions: DesiredOptions{To: "clinic-basic/2.4.0"}}
			r, errs := p.Apply(ctx, o, "test")
			if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
				t.Fatalf("apply 2.4.0: %v %v", errs, r)
			}
			// Same version again: nothing to do.
			pr, errs := p.Plan(ctx, o)
			if len(errs) > 0 || !pr.Plan.Empty() || len(pr.Changes) != 0 {
				t.Fatalf("re-plan: %v\n%s", errs, pr.SQL)
			}
			// Upgrade to clinic-pro: adds features, recreates nothing it should not.
			o.To, o.AllowHazards = "clinic-pro/1.2.0", []string{"all"}
			r, errs = p.Apply(ctx, o, "test")
			if len(errs) > 0 || len(r.Errors) > 0 || !r.Applied {
				t.Fatalf("apply clinic-pro: %v %v", errs, r.Errors)
			}
			hs, errs := p.Hashes(ctx, url)
			if len(errs) > 0 || len(hs) != 36 {
				t.Fatalf("hashes: %d %v", len(hs), errs)
			}
			// Drift blocks; force is refused without allow_force.
			db, _ := sql.Open("pgx/v5", url)
			defer db.Close()
			if _, err := db.Exec("ALTER TABLE invoice ALTER COLUMN org SET DEFAULT 'x'"); err != nil {
				t.Fatal(err)
			}
			pr, _ = p.Plan(ctx, o)
			if len(pr.Errors) == 0 || pr.Errors[0].Code != CodeDrift || pr.Errors[0].Node != "column:public.invoice.org" {
				t.Fatalf("want drift, got %v", pr.Errors)
			}
			if _, errs := p.Apply(ctx, PlanOptions{DB: url, Force: true}, "test"); len(errs) == 0 || errs[0].Code != CodeNotAllowed {
				t.Fatalf("force on a URL target: %v", errs)
			}
		})
	}
}

func TestBundleOffline(t *testing.T) {
	ctx := context.Background()
	p := acmeProject(t)
	keyBase := filepath.Join(t.TempDir(), "k")
	key, pub, errs := Keygen(keyBase)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	dir, errs := p.Bundle(ctx, BundleOptions{Version: "clinic-basic/2.4.0", Out: t.TempDir(), Key: key})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	b, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	b.UseScratch(scratch(t, "18"))
	b.UseScratch(scratch(t, "14"))
	b.UseCache(t.TempDir())
	url := targetDB(t, "14")
	r, errs := b.Apply(ctx, PlanOptions{DB: url, DesiredOptions: DesiredOptions{Bundle: dir, PubKey: pub}}, "test")
	if len(errs) > 0 || !r.Applied {
		t.Fatalf("bundle apply: %v %v", errs, r)
	}
	if err := os.WriteFile(filepath.Join(dir, "schema", "tables", "account.sql"), []byte("CREATE TABLE x (a int);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errs := VerifyBundle(dir, pub); len(errs) == 0 || errs[0].Code != CodeSignature {
		t.Fatalf("tampered bundle accepted: %v", errs)
	}
	if v := version.Find(r.Desired.Loaded.Versions, "clinic-basic/2.4.0"); v == nil {
		t.Error("bundle lacks its version file")
	}
}

// Pull imports a database with a non-public schema and function privileges;
// pulling the same database again finds nothing to change.
func TestPullRoundTrip(t *testing.T) {
	ctx := context.Background()
	url := targetDB(t, "14")
	db, _ := sql.Open("pgx/v5", url)
	defer db.Close()
	setup := `DO $r$ BEGIN CREATE ROLE app_reader NOLOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $r$;
CREATE SCHEMA billing;
CREATE TABLE billing.inv (id int PRIMARY KEY, seq bigserial, total int NOT NULL DEFAULT 0, note text UNIQUE);
CREATE TABLE billing.a_line (id int PRIMARY KEY, inv int REFERENCES billing.inv (id));
CREATE FUNCTION billing.total(i int) RETURNS int LANGUAGE sql SECURITY DEFINER SET search_path = billing
  BEGIN ATOMIC SELECT total FROM billing.inv WHERE id = i; END;
REVOKE ALL ON FUNCTION billing.total(int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION billing.total(int) TO app_reader;
CREATE VIEW billing.inv_view AS SELECT id, billing.total(id) AS t FROM billing.inv;`
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
		t.Fatal(errs)
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	p.UseScratch(scratch(t, "14"))
	r, errs := p.Pull(ctx, url, false)
	if len(errs) > 0 || r.Baseline == "" {
		t.Fatalf("first pull: %v %+v", errs, r)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "schema", "billing", "functions", "total.sql"))
	if !strings.Contains(string(b), "GRANT EXECUTE ON FUNCTION billing.total(integer) TO app_reader") {
		t.Errorf("function file lacks its privileges:\n%s", b)
	}
	r, errs = p.Pull(ctx, url, false)
	if len(errs) > 0 || len(r.Changed) != 0 {
		t.Fatalf("second pull changed %v (%v)", r.Changed, errs)
	}
	// Adopting the target records it without changing anything.
	a, errs := p.Apply(ctx, PlanOptions{DB: url}, "test")
	if len(errs) > 0 || len(a.Errors) > 0 || !a.Plan.Empty() {
		t.Fatalf("adopt: %v %v\n%s", errs, a.Errors, a.SQL)
	}
	// Read back: nothing to do, no drift, privileges included.
	pr, errs := p.Plan(ctx, PlanOptions{DB: url})
	if len(errs) > 0 || len(pr.Errors) > 0 || len(pr.Drift) > 0 || !pr.Plan.Empty() || len(pr.Changes) > 0 {
		t.Fatalf("after adopt: %v %v drift %v changes %v\n%s", errs, pr.Errors, pr.Drift, pr.Changes, pr.SQL)
	}
	// render --format sql runs top to bottom on an empty database, though
	// billing.a_line sorts before the billing.inv it references.
	script, errs := p.Render(ctx, "sql", "")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	empty, _ := sql.Open("pgx/v5", targetDB(t, "14"))
	defer empty.Close()
	if _, err := empty.Exec(script); err != nil {
		t.Fatalf("rendered script: %v\n%s", err, script)
	}
	// Privileges changed by hand: drift, and pull rewrites the function's GRANTs.
	if _, err := db.Exec("REVOKE EXECUTE ON FUNCTION billing.total(int) FROM app_reader"); err != nil {
		t.Fatal(err)
	}
	if pr, _ := p.Plan(ctx, PlanOptions{DB: url}); len(pr.Drift) != 1 || pr.Drift[0].Node != "function:billing.total(integer)" {
		t.Fatalf("privilege drift: %+v", pr.Drift)
	}
	if r, errs := p.Pull(ctx, url, false); len(errs) > 0 || len(r.Changed) == 0 {
		t.Fatalf("pull privileges: %v %+v", errs, r)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "schema", "billing", "functions", "total.sql"))
	if strings.Contains(string(b), "app_reader") || !strings.Contains(string(b), "REVOKE ALL ON FUNCTION billing.total(integer) FROM PUBLIC") {
		t.Errorf("function file after pull:\n%s", b)
	}
	if r, errs := p.Pull(ctx, url, false); len(errs) > 0 || len(r.Changed) != 0 {
		t.Fatalf("pull after privileges changed %v (%v)", r.Changed, errs)
	}
	// A column added by hand to a table rizome manages is drift.
	if _, err := db.Exec("ALTER TABLE billing.inv ADD COLUMN hotfix text"); err != nil {
		t.Fatal(err)
	}
	pr, _ = p.Plan(ctx, PlanOptions{DB: url})
	if !slices.ContainsFunc(pr.Drift, func(d state.DriftItem) bool { return d.Node == "column:billing.inv.hotfix" && d.Stored == "-" }) {
		t.Fatalf("hand-added column not drift: %+v", pr.Drift)
	}
}

// Serial columns whose sequence serial cannot spell: custom settings warn,
// a renamed sequence stops pull with the rename to run.
func TestPullSequences(t *testing.T) {
	ctx := context.Background()
	url := targetDB(t, "14")
	db, _ := sql.Open("pgx/v5", url)
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE s (id bigserial PRIMARY KEY, n serial);
ALTER SEQUENCE s_n_seq INCREMENT 5;`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, errs := Init(InitOptions{Dir: dir}); len(errs) > 0 {
		t.Fatal(errs)
	}
	p, errs := Open(dir, io.Discard)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	p.UseScratch(scratch(t, "18"))
	r, errs := p.Pull(ctx, url, true)
	if len(errs) > 0 || len(r.Warnings) != 1 || r.Warnings[0].Node != "column:public.s.n" || r.Warnings[0].Code != CodeSequence {
		t.Fatalf("custom settings: %v %+v", errs, r)
	}
	if _, err := db.Exec(`ALTER SEQUENCE s_id_seq RENAME TO s_old_seq`); err != nil {
		t.Fatal(err)
	}
	_, errs = p.Pull(ctx, url, true)
	if len(errs) != 1 || errs[0].Code != CodeSequence || !strings.Contains(errs[0].Fix, `RENAME TO s_id_seq`) {
		t.Fatalf("renamed: %v", errs)
	}
}

// A grantee missing on the target blocks before any step runs.
func TestMissingRoleBlocks(t *testing.T) {
	ctx := context.Background()
	p := acmeProject(t)
	f := filepath.Join(p.Dir, "schema", "functions", "normalize_email.sql")
	b, _ := os.ReadFile(f)
	b = append(b, []byte("\nGRANT EXECUTE ON FUNCTION normalize_email(citext) TO rizome_missing_role_x;\n")...)
	if err := os.WriteFile(f, b, 0o644); err != nil {
		t.Fatal(err)
	}
	// Roles are cluster-wide and scratch builds create grantees, so the
	// target lives on the PG14 server, checked before anything builds there.
	pr, errs := p.Plan(ctx, PlanOptions{DB: targetDB(t, "14"), AllowHazards: []string{"all"}})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	found := false
	for _, e := range pr.Errors {
		found = found || (e.Code == CodeRequirement && strings.Contains(e.Msg, "rizome_missing_role_x"))
	}
	if !found {
		t.Errorf("want REQUIREMENT_FAILED for the role, got %v", pr.Errors)
	}
	// clinic-basic does not ship normalize_email: its grantee is not needed.
	pr, errs = p.Plan(ctx, PlanOptions{DB: targetDB(t, "14"), AllowHazards: []string{"all"}, DesiredOptions: DesiredOptions{Profile: "clinic-basic"}})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, e := range pr.Errors {
		if strings.Contains(e.Msg, "rizome_missing_role_x") {
			t.Errorf("role of an unshipped function blocks: %v", e)
		}
	}
}
