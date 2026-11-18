package spike

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------- fixtures

const accountBefore = `
CREATE TABLE account (
  id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  org   text,
  email text
);
CREATE INDEX account_org_email ON account (org, email);
CREATE VIEW account_view AS SELECT id, org, email FROM account;
`

var accountCitext = map[string]string{
	"extensions/citext.sql": "CREATE EXTENSION citext;",
	"tables/account.sql": `CREATE TABLE account (
  id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  org   text,
  email citext
);
CREATE INDEX account_org_email ON account (org, email);`,
	"views/account_view.sql": "CREATE VIEW account_view AS SELECT id, org, email FROM account;",
}

const plpgsqlFn = `
CREATE FUNCTION account_emails() RETURNS SETOF text LANGUAGE plpgsql AS $$
BEGIN
  RETURN QUERY SELECT email FROM account;
END $$;`

const atomicFn = `
CREATE FUNCTION email_of(a_id bigint) RETURNS text LANGUAGE SQL STABLE
BEGIN ATOMIC SELECT email FROM account WHERE id = a_id; END;`

// ------------------------------------------------- test 1: alter + dependents

func TestT1AlterWithDependents(t *testing.T) {
	forEachPG(t, func(t *testing.T, p *pgInstance) {
		dir, single := writeFixture(t, accountCitext)

		t.Run("own-pg_depend-edges", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore, atomicFn,
				`CREATE FUNCTION trg() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;`,
				`CREATE TRIGGER t_email AFTER UPDATE OF email ON account FOR EACH ROW EXECUTE FUNCTION trg();`)
			record(t, p, "t1-own-edges", queryRows(t, db, columnEdgesSQL))
		})

		t.Run("pgschema-ir", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore)
			s, _ := irOf(t, db).GetSchema("public")
			v := s.Views["account_view"]
			record(t, p, "t1-pgschema-ir-view", mustJSON(v)+"\n(no dependency field on ir.View; table deps are text-matched inside internal/diff)")
		})

		t.Run("pgschema-plan", func(t *testing.T) {
			name, db := p.newDB(t)
			execSQL(t, db, accountBefore)
			out, err := pgschemaPlan(t, p, name, single)
			record(t, p, "t1-pgschema-plan", fmt.Sprintf("err=%v\n%s", err, out))
		})

		t.Run("pgschema-plan-citext-preinstalled", func(t *testing.T) {
			name, db := p.newDB(t)
			execSQL(t, db, "CREATE EXTENSION citext", accountBefore)
			out, raw, err := pgschemaPlanSQL(t, p, name, single)
			_, applyErr := db.Exec(raw) // pgschema does not validate plans; try it
			record(t, p, "t1-pgschema-plan-preinstalled", fmt.Sprintf("err=%v\napplying the plan: %v\n%s", err, applyErr, out))
		})

		t.Run("pg-schema-diff-plan", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore)
			out, err := pgsdPlan(t, p, db, dir)
			record(t, p, "t1-pgsd-plan", fmt.Sprintf("err=%v\n%s", err, out))
		})
	})
}

// ------------------------------------------------------ test 2: PL/pgSQL deps

func TestT2PlpgsqlDeps(t *testing.T) {
	forEachPG(t, func(t *testing.T, p *pgInstance) {
		t.Run("own-plpgsql_check", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, "CREATE EXTENSION plpgsql_check", accountBefore, plpgsqlFn,
				`CREATE TABLE audit_log (account_id bigint, old_email text, new_email text)`,
				acmeFile(t, "functions/log_email_change.sql"),
				`CREATE TRIGGER audit_email_change AFTER UPDATE OF email ON account FOR EACH ROW EXECUTE FUNCTION log_email_change()`)
			var b strings.Builder
			b.WriteString("== plpgsql_show_dependency_tb('account_emails()')\n")
			b.WriteString(queryRows(t, db, `SELECT * FROM plpgsql_show_dependency_tb('account_emails()')`))
			b.WriteString("== plpgsql_show_dependency_tb('log_email_change()', 'account') -- dynamic EXECUTE\n")
			b.WriteString(queryRows(t, db, `SELECT * FROM plpgsql_show_dependency_tb('log_email_change()', 'account')`))
			b.WriteString("== pg_depend rows for account_emails (Postgres tracks nothing for plpgsql bodies)\n")
			b.WriteString(queryRows(t, db, `SELECT pg_describe_object(refclassid, refobjid, refobjsubid) FROM pg_depend
				WHERE classid = 'pg_proc'::regclass AND objid = 'account_emails()'::regprocedure`))
			// Break the function: rename the column it reads, then validate.
			execSQL(t, db, `ALTER TABLE account RENAME COLUMN email TO mail`)
			b.WriteString("== after RENAME email->mail: plpgsql_check_function_tb('account_emails()')\n")
			b.WriteString(queryRows(t, db, `SELECT functionid, lineno, sqlstate, message FROM plpgsql_check_function_tb('account_emails()')`))
			record(t, p, "t2-own-plpgsql_check", b.String())
		})

		t.Run("pgschema-ir", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore, plpgsqlFn)
			s, _ := irOf(t, db).GetSchema("public")
			var b strings.Builder
			for k, fn := range s.Functions {
				fmt.Fprintf(&b, "key=%q Dependencies=%v TypeDependencies=%v\n", k, fn.Dependencies, fn.TypeDependencies)
			}
			record(t, p, "t2-pgschema-ir", b.String())
		})

		// No view here, so the plan is not blocked by test 1's problem.
		t.Run("pg-schema-diff-plan", func(t *testing.T) {
			const before = `CREATE TABLE account (id bigint PRIMARY KEY, email text);`
			_, db := p.newDB(t)
			execSQL(t, db, before, plpgsqlFn)
			dir, _ := writeFixture(t, map[string]string{
				"a.sql":  "CREATE EXTENSION citext;",
				"b.sql":  "CREATE TABLE account (id bigint PRIMARY KEY, email citext);",
				"fn.sql": plpgsqlFn,
			})
			out, err := pgsdPlan(t, p, db, dir)
			record(t, p, "t2-pgsd-plan", fmt.Sprintf("err=%v\n%s", err, out))
		})
	})
}

// ------------------------------------------------------------ test 3: rename

var accountRenamed = map[string]string{
	"tables/account.sql": `CREATE TABLE account (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  org           text,
  contact_email text
);
CREATE INDEX account_org_email ON account (org, contact_email);`,
	"views/account_view.sql": "CREATE VIEW account_view AS SELECT id, org, contact_email FROM account;",
}

func TestT3Rename(t *testing.T) {
	forEachPG(t, func(t *testing.T, p *pgInstance) {
		dir, single := writeFixture(t, accountRenamed)

		t.Run("pgschema-plan", func(t *testing.T) {
			name, db := p.newDB(t)
			execSQL(t, db, accountBefore)
			out, err := pgschemaPlan(t, p, name, single)
			record(t, p, "t3-pgschema-plan", fmt.Sprintf("err=%v\n%s", err, out))
		})
		t.Run("pg-schema-diff-plan", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore)
			out, err := pgsdPlan(t, p, db, dir)
			record(t, p, "t3-pgsd-plan", fmt.Sprintf("err=%v\n%s", err, out))
		})
		// Our approach: run the RENAME ourselves as a pre-step, then let the
		// planner diff the rest.
		t.Run("own-prestep-then-pgschema", func(t *testing.T) {
			name, db := p.newDB(t)
			execSQL(t, db, accountBefore, `ALTER TABLE account RENAME COLUMN email TO contact_email`)
			out, err := pgschemaPlan(t, p, name, single)
			record(t, p, "t3-own-prestep-pgschema", fmt.Sprintf("err=%v\n%s", err, out))
		})
		t.Run("own-prestep-then-pg-schema-diff", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore, `ALTER TABLE account RENAME COLUMN email TO contact_email`)
			out, err := pgsdPlan(t, p, db, dir)
			record(t, p, "t3-own-prestep-pgsd", fmt.Sprintf("err=%v\n%s", err, out))
		})
	})
}

// ---------------------------------------------------- test 4: stable hashing

func acmeFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "testdata", "acme-db", "schema", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// acmeSource loads testdata/acme-db/schema in a dependency-safe order.
func acmeSource(t *testing.T) []string {
	var out []string
	for _, f := range []string{
		"extensions/citext.sql", "extensions/vector.sql",
		"tables/account.sql", "tables/audit_log.sql", "tables/document_embedding.sql", "tables/invoice.sql",
		"functions/log_email_change.sql", "functions/normalize_email.sql",
		"views/account_view.sql", "views/invoice_summary.sql",
		"triggers/account_audit_email.sql",
	} {
		// The PGDG image ships a newer pgvector than the sample pins.
		out = append(out, strings.Replace(acmeFile(t, f), " VERSION '0.8.0'", "", 1))
	}
	return out
}

// acmeHistory reaches the same schema the way a real production database
// would: through the changesets, in history order, written with different
// spelling (qualified names, type aliases, casing, a column-type ALTER,
// CREATE OR REPLACE on a view). Hashes must still match the source.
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
  BEGIN ATOMIC SELECT (lower(btrim((e)::text)))::public.citext; END;
`

func TestT4Hashing(t *testing.T) {
	results := map[string]map[string]node{}
	forEachPG(t, func(t *testing.T, p *pgInstance) {
		_, src := p.newDB(t)
		execSQL(t, src, acmeSource(t)...)
		_, live := p.newDB(t)
		execSQL(t, live, acmeHistory)
		// trigger function + trigger last, verbatim from source
		execSQL(t, live, acmeFile(t, "functions/log_email_change.sql"), acmeFile(t, "triggers/account_audit_email.sql"))

		a, b := nodesFromIR(irOf(t, src)), nodesFromIR(irOf(t, live))
		results[p.version] = a
		var rep strings.Builder
		same, diffN := 0, 0
		for _, id := range sortedKeys(a) {
			nb, ok := b[id]
			switch {
			case !ok:
				diffN++
				fmt.Fprintf(&rep, "MISSING in live: %s\n", id)
			case nb.JSON != a[id].JSON:
				diffN++
				fmt.Fprintf(&rep, "DIFF %s\n  src : %s\n  live: %s\n", id, a[id].JSON, nb.JSON)
			default:
				same++
				fmt.Fprintf(&rep, "ok   %-55s %s\n", id, a[id].hash())
			}
		}
		for _, id := range sortedKeys(b) {
			if _, ok := a[id]; !ok {
				diffN++
				fmt.Fprintf(&rep, "EXTRA in live: %s\n", id)
			}
		}
		fmt.Fprintf(&rep, "\n%d nodes identical, %d differ\n", same, diffN)
		fmt.Fprintf(&rep, "pg-schema-diff whole-schema hash: src=%s live=%s\n", pgsdHash(t, src), pgsdHash(t, live))
		record(t, p, "t4-hashing", rep.String())

		// Determinism: introspect again, same JSON.
		again := nodesFromIR(irOf(t, src))
		for id, n := range a {
			if again[id].JSON != n.JSON {
				t.Errorf("non-deterministic IR for %s", id)
			}
		}
	})

	// Cross-version: is a node's canonical form identical on PG14 and PG18?
	if a, b := results["14"], results["18"]; a != nil && b != nil {
		var rep strings.Builder
		for _, id := range sortedKeys(a) {
			if b[id].JSON != a[id].JSON {
				fmt.Fprintf(&rep, "DIFF %s\n  14: %s\n  18: %s\n", id, a[id].JSON, b[id].JSON)
			}
		}
		if rep.Len() == 0 {
			rep.WriteString("all nodes identical across PG14 and PG18\n")
		}
		_ = os.WriteFile(filepath.Join("out", "t4-cross-version.txt"), []byte(rep.String()), 0o644)
		t.Log(rep.String())
	}
}

// ------------------------------- test 1b: dependents via two planner passes
//
// Neither planner drops/recreates a view or index when a column they use
// changes type. Our idea: we know the dependents (pg_depend), so we plan in
// two passes: (1) desired = current schema minus the dependents, (2) desired =
// target. Both passes are plain planner calls. We own CREATE EXTENSION.

const accountTableOnly = `CREATE TABLE account (
  id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  org   text,
  email text
);`

func TestT1bTwoPassDependents(t *testing.T) {
	forEachPG(t, func(t *testing.T, p *pgInstance) {
		_, phase1 := writeFixture(t, map[string]string{"t.sql": accountTableOnly})
		dir2, phase2 := writeFixture(t, accountCitext)
		phase1Dir := filepath.Join(filepath.Dir(phase1), "schema")

		// expected end state
		_, want := p.newDB(t)
		execSQL(t, want, "CREATE EXTENSION citext", accountCitext["tables/account.sql"], accountCitext["views/account_view.sql"])
		wantNodes := nodesFromIR(irOf(t, want))

		check := func(t *testing.T, name string, got map[string]node, sqlText string) {
			var b strings.Builder
			b.WriteString(sqlText)
			for _, id := range sortedKeys(wantNodes) {
				if got[id].JSON != wantNodes[id].JSON {
					fmt.Fprintf(&b, "\nMISMATCH %s", id)
					t.Errorf("%s: %s differs from target", name, id)
				}
			}
			record(t, p, name, b.String())
		}

		t.Run("pgschema", func(t *testing.T) {
			name, db := p.newDB(t)
			execSQL(t, db, accountBefore, "CREATE EXTENSION citext")
			var all strings.Builder
			for i, f := range []string{phase1, phase2} {
				_, raw, err := pgschemaPlanSQL(t, p, name, f)
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&all, "-- pass %d\n%s\n", i+1, raw)
				record(t, p, "t1b-pgschema-two-pass", all.String())
				if _, err := db.Exec(raw); err != nil {
					record(t, p, "t1b-pgschema-two-pass", fmt.Sprintf("%s\n-- applying pass %d FAILED: %v", all.String(), i+1, err))
					t.Skipf("pgschema pass %d does not apply: %v", i+1, err) // expected; documented in REPORT.md
				}
			}
			check(t, "t1b-pgschema-two-pass", nodesFromIR(irOf(t, db)), all.String())
		})
		t.Run("pg-schema-diff", func(t *testing.T) {
			_, db := p.newDB(t)
			execSQL(t, db, accountBefore, "CREATE EXTENSION citext")
			var all strings.Builder
			for i, d := range []string{phase1Dir, dir2} {
				out, err := pgsdPlan(t, p, db, d)
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&all, "-- pass %d\n%s\n", i+1, out)
				for _, stmt := range strings.Split(out, ";\n") {
					if s := stripComments(stmt); s != "" {
						execSQL(t, db, s)
					}
				}
			}
			check(t, "t1b-pgsd-two-pass", nodesFromIR(irOf(t, db)), all.String())
		})
	})
}

func stripComments(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			keep = append(keep, l)
		}
	}
	return strings.TrimSuffix(strings.TrimSpace(strings.Join(keep, "\n")), ";")
}
