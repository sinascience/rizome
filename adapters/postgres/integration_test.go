package postgres

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sinascience/rizome/internal/core/graph"
	"github.com/sinascience/rizome/internal/core/model"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Integration tests run one scratch container per Postgres major
// (RIZOME_TEST_PG, default "14,18") from the rizome-scratch:<major> image.
// They only ever talk to containers they start.

var (
	scratchMu  sync.Mutex
	scratches  = map[string]*Scratch{}
	containers []*tcpg.PostgresContainer
)

func TestMain(m *testing.M) {
	code := m.Run()
	for _, c := range containers {
		_ = testcontainers.TerminateContainer(c)
	}
	os.Exit(code)
}

func majors() []string {
	if v := os.Getenv("RIZOME_TEST_PG"); v != "" {
		return strings.Split(v, ",")
	}
	return []string{"14", "18"}
}

func scratchFor(t *testing.T, v string) *Scratch {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (needs Docker)")
	}
	scratchMu.Lock()
	defer scratchMu.Unlock()
	if s := scratches[v]; s != nil {
		return s
	}
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "rizome-scratch:"+v, tcpg.WithDatabase("postgres"),
		tcpg.WithUsername("postgres"), tcpg.WithPassword("postgres"), tcpg.BasicWaitStrategies())
	if err != nil {
		t.Fatalf("start rizome-scratch:%s (build it with: docker build -t rizome-scratch:%s --build-arg PG=%s - < adapters/postgres/scratch.Dockerfile): %v", v, v, v, err)
	}
	containers = append(containers, c)
	url, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenScratch(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	scratches[v] = s
	return s
}

func forEachPG(t *testing.T, fn func(t *testing.T, s *Scratch)) {
	for _, v := range majors() {
		t.Run("pg"+v, func(t *testing.T) { fn(t, scratchFor(t, v)) })
	}
}

func tempDB(t *testing.T, s *Scratch) *TempDB {
	t.Helper()
	db, err := s.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Drop)
	return db
}

func acmeSchema(t *testing.T) *model.Schema {
	t.Helper()
	s, err := ParseDir(os.DirFS("../../testdata/acme-db"), "schema")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func analyze(t *testing.T, s *Scratch, src *model.Schema) *Analysis {
	t.Helper()
	a, errs := Analyze(context.Background(), tempDB(t, s), src)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	return a
}

func describeAnalysis(a *Analysis) string {
	var b strings.Builder
	g := a.Catalog.Graph
	for _, id := range a.Order {
		h := a.Hashes[id]
		fmt.Fprintf(&b, "%s full=%s iface=%s\n", id, h.Full, h.Iface)
		for _, u := range g.Uses(id) {
			fmt.Fprintf(&b, "    uses %s\n", u)
		}
	}
	for _, w := range a.Warnings {
		fmt.Fprintf(&b, "warning %s\n", w.Error())
	}
	return b.String()
}

func TestAcmeHashes(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		a := analyze(t, s, acmeSchema(t))
		got := describeAnalysis(a)
		golden(t, fmt.Sprintf("acme-graph-pg%d.txt", s.Major), got)
		if again := describeAnalysis(analyze(t, s, acmeSchema(t))); again != got {
			t.Error("second analysis differs (determinism)")
		}
		if !a.Verified {
			t.Error("plpgsql_check missing from scratch image")
		}
	})
}

// acmeHistory reaches the acme end state through a different history and
// spelling (ALTERs, aliases, explicit schemas), as a live database would.
const acmeHistory = `
create table public.account (
  id int8 generated always as identity primary key,
  username TEXT not null unique,
  created_at timestamp with time zone not null default NOW()
);
CREATE TABLE public.invoice (
  id int8 GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id int8 NOT NULL,
  org text,
  total_cents int8 NOT NULL,
  issued_at timestamp with time zone NOT NULL DEFAULT now()
);
ALTER TABLE invoice ADD CONSTRAINT invoice_account_fk FOREIGN KEY (account_id) REFERENCES public.account(id);
CREATE INDEX invoice_by_account ON public.invoice USING btree (account_id, issued_at);
CREATE VIEW invoice_summary AS
  SELECT org, date_trunc('month'::text, issued_at) AS month, sum(total_cents) AS total_cents, count(*) AS invoices
  FROM invoice GROUP BY org, (date_trunc('month'::text, issued_at));
ALTER TABLE account ADD COLUMN org text;
ALTER TABLE account ADD COLUMN email text;
CREATE VIEW account_view AS SELECT id, username, org, email FROM account;
CREATE INDEX account_org_email ON account (org, email);
ALTER TABLE account ADD COLUMN phone text;
CREATE OR REPLACE VIEW account_view AS SELECT id, username, org, email, phone FROM account;
CREATE EXTENSION vector;
CREATE TABLE document_embedding (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id bigint NOT NULL,
  content text NOT NULL,
  embedding vector(1536) NOT NULL,
  CONSTRAINT document_embedding_account_fk FOREIGN KEY (account_id) REFERENCES account (id)
);
CREATE INDEX document_embedding_hnsw ON document_embedding USING hnsw (embedding vector_cosine_ops);
CREATE EXTENSION citext;
CREATE TABLE audit_log (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id bigint NOT NULL,
  old_email citext,
  new_email citext,
  changed_at timestamptz NOT NULL DEFAULT now()
);
DROP VIEW account_view;
DROP INDEX account_org_email;
ALTER TABLE account ALTER COLUMN email TYPE citext;
CREATE VIEW account_view AS SELECT id, username, org, email, phone FROM account;
CREATE INDEX account_org_email ON account (org, email);
CREATE FUNCTION public.normalize_email(e public.citext) RETURNS public.citext
  LANGUAGE sql IMMUTABLE
  BEGIN ATOMIC SELECT lower(trim(e::text))::citext; END;
`

// TestSourceMatchesLive is GR-5: the same schema reached through source
// files and through a live history hashes the same, node by node.
func TestSourceMatchesLive(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		src := acmeSchema(t)
		want := analyze(t, s, src)

		ctx := context.Background()
		live := tempDB(t, s)
		history := acmeHistory
		for _, f := range []string{"functions/log_email_change.sql", "triggers/account_audit_email.sql"} {
			b, err := os.ReadFile("../../testdata/acme-db/schema/" + f)
			if err != nil {
				t.Fatal(err)
			}
			history += string(b)
		}
		if _, err := live.DB.ExecContext(ctx, history); err != nil {
			t.Fatal(err)
		}
		cat, err := ReadCatalog(ctx, live.DB, func(id string) bool { return src.Nodes[id] != nil })
		if err != nil {
			t.Fatal(err)
		}
		if EnsurePlpgsqlCheck(ctx, live.DB) {
			if _, err := cat.AddPlpgsqlEdges(ctx, live.DB); err != nil {
				t.Fatal(err)
			}
		}
		if errs := cat.Graph.Attach(src); len(errs) > 0 {
			t.Fatal(errs)
		}
		got := cat.Graph.Compute()
		for _, id := range want.Catalog.Graph.IDs() {
			w, g := want.Hashes[id], got[id]
			if w != g {
				t.Errorf("%s: source %s, live %s\n source def %s\n live def   %s", id, w.Full, g.Full,
					want.Catalog.Graph.Nodes[id].Def, cat.Graph.Nodes[id].Def)
			}
		}
		if len(got) != len(want.Hashes) {
			t.Errorf("live has %d nodes, source %d", len(got), len(want.Hashes))
		}
		// Live hashes (definition only) match too.
		for id, n := range cat.Graph.Nodes {
			if graph.LiveHash(n) != graph.LiveHash(want.Catalog.Graph.Nodes[id]) {
				t.Errorf("%s: live hash differs", id)
			}
		}
	})
}

func TestBuildReportsMissingDependency(t *testing.T) {
	forEachPG(t, func(t *testing.T, s *Scratch) {
		stmts, perrs := ParseFile("schema/v.sql", "CREATE TABLE t (a int);\nCREATE VIEW v AS SELECT a, b FROM t;")
		if len(perrs) > 0 {
			t.Fatal(perrs)
		}
		sch := model.NewSchema()
		for _, st := range stmts {
			if err := sch.Add(st); err != nil {
				t.Fatal(err)
			}
		}
		_, errs := Analyze(context.Background(), tempDB(t, s), sch)
		if len(errs) != 1 || errs[0].Code != CodeMissingDependency || errs[0].Pos.Line != 2 || errs[0].Node != "view:public.v" {
			t.Fatalf("got %v", errs)
		}
	})
}
