# Phase 0 spike: pgschema vs pg-schema-diff

Date: 2026-11-18 · Candidates: `github.com/pgplex/pgschema` v1.14.1 (Apache-2.0),
`github.com/stripe/pg-schema-diff` v1.0.9 (MIT) · Postgres 14 and 18 via
testcontainers-go, scratch image = `postgres:N` + plpgsql_check + pgvector
(`scratch/Dockerfile`).

Run it: `docker build --build-arg PG=14 -t rizome-scratch:14 scratch` (and 18), then
`go test -count=1 ./...` in `spike/` (`SPIKE_PG=14` to run one version). Every
result quoted below is written to `out/pg<N>/*.txt` by the tests.

## TL;DR

| Test | pgschema | pg-schema-diff | Our own code needed |
|---|---|---|---|
| 1. edges exposed by the API | **No** | **No** | `pg_depend` query, column-level, works on 14 and 18 |
| 1. plan for `text → citext` under a view + index | **Wrong SQL**, not validated | **Refused** by its own validation | Two-pass plan (see 1b): works with pg-schema-diff, not with pgschema |
| 2. PL/pgSQL dependency | No | No | plpgsql_check: **table-level** edges + validation catches broken columns |
| 3. rename kept from drop + add | No (drop + add, no hazard) | No (drop + add, `DELETES_DATA` hazard) | Rename as our own pre-step, then plan: works with both |
| 4. per-object model, source == live | **Yes** (`ir` package): 38/39 nodes identical | **No**: model is internal, only a whole-schema hash, which differs | Hash layer on top of `ir`; one reference Postgres major for views |

**Neither candidate passes the exit rule as written** (tests 1 and 4 through the
library API). Test 1's edges are not exposed by either library. Postgres exposes
them itself through `pg_depend`, at column level, in about 15 lines of SQL. That is
better than what either library computes internally (pgschema text-matches view
definitions; pg-schema-diff tracks views per table). So test 1 moves to our own
code, the way the PRD already expects for tests 2 and 3.

On test 4, the real gate, **only pgschema's `ir` passes**.

Recommendation (details at the end): **pgschema `ir` for the node model and
hashing, pg-schema-diff `pkg/diff` for plan generation, hazards and plan
validation.** Neither library needs a fork. This needs your OK because it means
two planner libraries.

---

## Test 1: alter `account.email` text → citext while a view and an index depend on it

Fixture (`tests_test.go`, `accountBefore`):

```sql
CREATE TABLE account (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, org text, email text);
CREATE INDEX account_org_email ON account (org, email);
CREATE VIEW account_view AS SELECT id, org, email FROM account;
-- desired: CREATE EXTENSION citext; email citext; same index and view
```

### Edges through the library API: neither has them

- **pgschema** `ir.View` has `Definition` and `Columns` only. Dependencies are
  worked out inside `internal/diff/view.go` by matching identifiers in the view
  text (`containsIdentifier(view.Definition, tableName)`), at table level, and
  that code isn't importable. `ir.Function.Dependencies` lists only other
  functions.
- **pg-schema-diff** keeps `View.TableDependencies` in `internal/schema`. The
  public `pkg/schema` says *"We do not expose the Schema struct yet because it is
  subject to change"*. The only outputs are plan statements and a whole-schema hash.

### Edges from Postgres itself (our adapter code), `out/pg14/t1-own-edges.txt`

```sql
SELECT pg_describe_object(d.classid, d.objid, d.objsubid)          AS dependent,
       pg_describe_object(d.refclassid, d.refobjid, d.refobjsubid) AS uses, d.deptype
FROM pg_depend d
JOIN pg_class rc ON rc.oid = d.refobjid AND d.refclassid = 'pg_class'::regclass
WHERE rc.relnamespace = 'public'::regnamespace AND d.refobjsubid > 0
  AND d.deptype IN ('n','a') AND NOT (d.classid = 'pg_class'::regclass AND d.objid = d.refobjid)
```

```
function email_of(bigint)          column email of table account   n   <- BEGIN ATOMIC body (FN-1)
index account_org_email            column email of table account   a
rule _RETURN on view account_view  column email of table account   n
trigger t_email on table account   column email of table account   n   <- UPDATE OF email
constraint account_pkey            column id of table account      a
```

Every P0 edge source in GR-2 is there at column level: views, indexes,
constraints/FKs, trigger `UPDATE OF`, and SQL-standard function bodies.
Identical on 14 and 18, except that **PG18 adds `constraint account_id_not_null`**:
since PG18, NOT NULL is a real `pg_constraint` row. That is relevant to the
"NOT NULL as its own node" decision.

### Plans

**pgschema** (`out/pg14/t1-pgschema-plan-preinstalled.txt`): the whole plan is one line.

```sql
ALTER TABLE account ALTER COLUMN email TYPE citext USING email::citext;
-- applying the plan: ERROR: cannot alter type of a column used by a view or rule (SQLSTATE 0A000)
```

The plan isn't validated, so the error only appears when it's applied. It also
has no `CREATE EXTENSION`: pgschema doesn't manage extensions (they aren't in
its IR).

**pg-schema-diff** (`out/pg14/t1-pgsd-plan.txt`): `Generate` fails, because it
validates every plan on a temp DB:

```
validating migration plan: ... ALTER TABLE "public"."account" ALTER COLUMN "email" SET DATA TYPE citext ...:
ERROR: cannot alter type of a column used by a view or rule (SQLSTATE 0A000)
```

### 1b. Two-pass plan, our own composition (`TestT1bTwoPassDependents`)

We know the dependents from `pg_depend`, so we plan twice:
(1) desired = current schema minus the dependents of the changed node;
(2) desired = target. AP-4 asks for exactly this order: drop dependents, alter,
recreate.

- **pg-schema-diff: works** on 14 and 18. The end state matches the target node
  by node (`out/pg14/t1b-pgsd-two-pass.txt`):
  ```sql
  -- pass 1
  DROP VIEW "public"."account_view";
  DROP INDEX CONCURRENTLY "public"."account_org_email";      -- hazard INDEX_DROPPED
  -- pass 2
  ALTER TABLE "public"."account" ALTER COLUMN "email" SET DATA TYPE citext ...  -- hazard ACQUIRES_ACCESS_EXCLUSIVE_LOCK
  ANALYZE "public"."account" ("email");
  CREATE INDEX CONCURRENTLY account_org_email ON public.account USING btree (org, email);  -- hazard INDEX_BUILD
  CREATE VIEW "public"."account_view" AS SELECT ...;
  ```
  (Pass 1 in the spike also dropped and re-added `citext` because the fixture
  left the extension out. In the product, pass 1 is the full current schema
  minus the dependents only.)
- **pgschema: fails** (`out/pg14/t1b-pgschema-two-pass.txt`):
  ```sql
  -- pass 1
  DROP VIEW IF EXISTS account_view CASCADE;     -- CASCADE silently drops other dependents (breaks AP-5)
  DROP INDEX IF EXISTS account_org_email;
  -- pass 2
  CREATE OR REPLACE VIEW account_view AS ...;   -- created BEFORE the column alter
  ALTER TABLE account ALTER COLUMN email TYPE citext ...;   -- ERROR 0A000
  ```
  Pass 2 orders "new view" before "modified table", and the plan isn't validated.

## Test 2: PL/pgSQL function using a column

`account_emails()` runs `RETURN QUERY SELECT email FROM account`.

| Source | What it sees |
|---|---|
| pgschema `ir.Function` | `Dependencies=[]` |
| pg-schema-diff plan for `email → citext` | Nothing about the function; no hazard (`out/pg14/t2-pgsd-plan.txt`) |
| `pg_depend` | Only `language plpgsql`, `schema public`: Postgres records nothing for PL/pgSQL bodies |
| `plpgsql_show_dependency_tb('account_emails()')` | `RELATION public.account`: **table level, not column** |
| `plpgsql_show_dependency_tb('log_email_change()','account')` (acme, dynamic `EXECUTE format(..., 'audit_log')`) | `RELATION public.audit_log`: it folds the constant `format()` argument. Truly dynamic names stay invisible, so `@engine:uses` stays |
| After `RENAME email → mail`, `plpgsql_check_function_tb('account_emails()')` | `line 3, 42703, column "email" does not exist` |

Conclusions:
- **FN-2 edges are table level.** A PL/pgSQL function becomes a dependent of every
  column of the tables it touches, unless `@engine:uses` narrows it. FN-4
  validation (`plpgsql_check_function_tb` on the scratch DB) is what catches a
  broken column. Both behave the same on 14 and 18.
- Neither library helps here. As the PRD expected, this is our code (about 40 lines).

## Test 3: column rename `email → contact_email`

- **pgschema**: `DROP VIEW`, `ALTER TABLE account DROP COLUMN email`,
  `ADD COLUMN contact_email`, concurrent index rebuild, recreate view. No hazard
  is reported for the data loss.
- **pg-schema-diff**: same shape, plus a hazard
  `DELETES_DATA: Deletes all values in the column`.
- Neither has a rename hint in its API.
- **Our pre-step works with both**: run `ALTER TABLE account RENAME COLUMN email
  TO contact_email` ourselves, then plan. The remaining plan only recreates the
  view, whose output column name changed (`out/pg14/t3-own-prestep-*.txt`).
  Indexes follow the rename automatically. The `@engine:renamed-from` annotation
  (P1) drives the pre-step. In plan-only mode the pre-step runs on a scratch
  clone first.

## Test 4: stable per-object definition, source files vs live catalog

Setup (`TestT4Hashing`):
- **src** = `testdata/acme-db/schema/*.sql` loaded verbatim.
- **live** = the same schema reached the way production reaches it: the
  changesets' history in order, with different spelling throughout. That means
  `int8` for `bigint`, `timestamp with time zone`, `NOW()`, lowercase keywords,
  `public.`-qualified names, a later `ALTER TABLE … ADD CONSTRAINT` FK,
  `CREATE OR REPLACE VIEW`, `ALTER COLUMN email TYPE citext` after the fact,
  `'month'::text` casts, and a different column order.
- Both are introspected with pgschema `ir.NewInspector(db, nil).BuildIR(ctx, "public")`.
- The IR is split into nodes (`nodesFromIR` in `candidates_test.go`): table,
  column, constraint, fk, index, trigger, view, function. Each node is hashed
  as sha256 of its JSON, with column position dropped.

### Result: 38 of 39 nodes identical on PG14, and the same on PG18 (`out/pg14/t4-hashing.txt`)

```
ok   column:public.account.email                             b942d8bc8535
ok   fk:public.invoice.invoice_account_fk                    cbe4fb23e899
ok   index:public.account_org_email                          7db25e175837
ok   view:public.invoice_summary                             99ce4bd30bdf   <- group by / casts / date_trunc normalised
ok   function:public.log_email_change()                      61f3dcb76d8e   <- SECURITY DEFINER + SET search_path in the model (FN-6)
ok   trigger:public.account.audit_email_change               08bd07935713
...
DIFF function:public.normalize_email(citext)
  src : "BEGIN ATOMIC\n SELECT (lower(TRIM(BOTH FROM (e)::text)))::citext AS lower;\nEND"
  live: "BEGIN ATOMIC\n SELECT (lower(btrim((e)::text)))::citext AS lower;\nEND"
```

- The one diff is real, not noise. I wrote `btrim(x)` in the live history and the
  source says `trim(x)`. Postgres 14+ keeps the SQL-syntax form of `trim` when it
  deparses, so two spellings that mean the same thing stay different. A live DB
  is built from our own plans, which come from the source text, so this only
  shows up for hand-made changes. In that case it's a fair drift report.
- Introspecting twice gives identical JSON (the determinism check in the test).
- **pg-schema-diff**: `schema.GetSchemaHash` gives one hash per schema:
  `src=a9bb61d20758e3ee live=e201b0d3a0c6ee83`. They differ, and the API can't say
  which object differs or why. **Fails** test 4.

### Cross-version finding: view definitions differ between PG14 and PG18 (`out/t4-cross-version.txt`)

```
14: " SELECT account.id,\n    account.username, ... FROM account"
18: " SELECT id,\n    username, ... FROM account"
```

From PG16 on, `pg_get_viewdef` drops table qualifiers in single-table views. Every
other node kind is identical across 14 and 18. Consequence for GR-5: **a view's
hash depends on which Postgres major deparsed it.** Fix: canonicalise through one
reference major. Load the definition (source file, or a live PG14 view's text)
into the scratch DB of a fixed major and hash what *that* catalog prints. This is
the PRD's own mitigation ("canonicalise through the catalog on the scratch DB for
both sides"), pinned to one major. Golden tests per kind on 14 and 18 will guard it.

### What `ir` does not cover (we add it in the adapter)

- **Extensions:** not in the IR. A `pg_extension` query (name, version, schema) is
  enough.
- **Function owner and grants (FN-6):** grants are in `Schema.Privileges`; the owner
  isn't modelled. We add one query.
- **Interface vs full hash (GR-4):** not a library concept. We derive it from `ir`
  fields (column: type, nullability, collation; function: name, args, return
  type). That's straightforward.
- **Bonus:** `ir.Index` has `IsValid` (`pg_index.indisvalid`), which is the
  detection half of AP-6 (INVALID index after a failed `CONCURRENTLY`).

## Test 5: skipped

pgroll is out of scope. One relevant note: pg-schema-diff already marks rewrites
(`ACQUIRES_ACCESS_EXCLUSIVE_LOCK` on a type change, with a note on trivial versus
rewriting conversions). That gives the rewrite cost class (AP-2) a hook before
pgroll ever comes in.

## API and packaging notes

| | pgschema | pg-schema-diff |
|---|---|---|
| Public model | `ir`: full typed model, JSON tags, inspector | none (`internal/schema`) |
| Plan entry point | `cmd/plan.GeneratePlan(*PlanConfig, provider)`: CLI-shaped. Takes a file path, host/port/password, reads `.pgschemaignore` from the cwd, returns an `internal/plan.Plan` (usable, not nameable) | `diff.Generate(ctx, from, to SchemaSource, ...PlanOpt)`: clean, with `DBSchemaSource`, `DirSchemaSource`, `DDLSchemaSource` and a temp-DB factory |
| Plan validation on a temp DB | no | yes, by default |
| Hazards | none | 12 named types (`DELETES_DATA`, `INDEX_BUILD`, `INDEX_DROPPED`, `ACQUIRES_ACCESS_EXCLUSIVE_LOCK`, `HAS_UNTRACKABLE_DEPENDENCIES`, …) |
| Extensions | not managed | managed |
| Concurrent index | yes, with transaction groups | yes |
| Third-party deps (only what we'd import) | `ir`: `lib/pq`, `x/sync` | `pkg/diff`: pgx **v4**, go-cmp, kr/pretty, google/uuid, hashstructure, `lib/pq` |
| `cmd/plan` would also pull | embedded-postgres (downloads Postgres binaries), cobra, toml, xz | — |
| Library-use problems found | `DROP VIEW … CASCADE`; views created before table alters; no validation | dependents of an altered column not handled (fixed by our two-pass) |

Speed: the full acme schema takes about 2 s per version to introspect and hash.
A planner call with temp-DB validation takes about 2 to 5 s. Both are fine for
`check` and `verify` on a warm scratch container.

## Recommendation

1. **Node model and hashing: pgschema `ir`** (Apache-2.0, imported alone, two
   small deps). It is the only candidate that passes test 4 through its public API.
   Extensions, owner and grants are added by our adapter.
2. **Plan generation, hazards, validation: pg-schema-diff `pkg/diff`** (MIT). It has
   a clean API, a validated plan and named hazards. It handles dependents correctly
   once our two-pass composition feeds it. The PRD's build-vs-reuse table already
   lists pg-schema-diff for hazards and plan validation.
3. **Ours, in `adapters/postgres`**: the `pg_depend` column-level edges (test 1),
   plpgsql_check edges and validation (test 2), the rename pre-step (test 3),
   the two-pass dependents plan (AP-4), and canonicalising views through one
   reference Postgres major (test 4).

Alternatives considered:
- **pgschema only:** we'd have to fork `internal/diff` to fix the ordering and
  CASCADE bugs and to add validation and hazards. That's a fork plus our own
  hazard engine.
- **pg-schema-diff only:** we'd have to write or fork introspection for every
  object kind to get a per-node model. That's the expensive part the PRD tells us
  to reuse.

Risks to watch:
- Two models of the same catalog (pgschema's and pg-schema-diff's) could disagree.
  Mitigation: after applying a plan on the scratch DB, re-introspect with `ir` and
  compare node hashes against the target. That is the plan-validation check
  `verify` runs anyway.
- pg-schema-diff brings pgx **v4** while we use v5. It compiles side by side; the
  cost is binary size only.
- If one library is required, it's pgschema, and we fork its `internal/diff`.

## Open items for you

1. **OK to depend on both** pgschema (`ir` only) and pg-schema-diff (`pkg/diff`,
   `pkg/tempdb`)? The rule allowed "the chosen planner"; this chooses two.
2. **Reference Postgres major for canonical hashes:** I propose 18, the newest
   supported, in the scratch image. Every hash is computed from what PG18 prints.
   A PG14 target is read, its definitions are replayed into the PG18 scratch DB,
   and then hashed.
3. **Hashing needs the scratch DB:** `check` and `change` need a running scratch
   container. With your git-like store (`.rizome/` object cache keyed by the
   statement's normalised text), unchanged files hash offline. A new or edited
   statement needs the scratch DB once. The pre-push hook (TL-13, "offline")
   would fall back to the cache and fail closed with a clear error when an edited
   statement isn't cached and Docker isn't available. Is that acceptable?
4. **PG18 models NOT NULL as a named constraint** (`account_id_not_null`). This
   fits your "an altered NOT NULL becomes its own node" rule. I'll pin down the
   exact rule with you at M1.
