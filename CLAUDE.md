# Rizome

PostgreSQL schema migration engine that versions each schema object (node) on
its own. Spec: `docs/PRD.md` (source of truth; it says `engine`, we ship
`rizome`). Sample project: `testdata/acme-db/`. Phase 0 spike: `spike/`
(own Go module, not part of the build).

## Layout

- `cmd/rizome` – binary entry point.
- `internal/cli` – cobra commands, text/JSON output, exit codes (0 ok, 1 blocked, 2 failed).
- `internal/app` – runs commands: wires core + adapter + Git + local store.
- `internal/config` – `rizome.hcl`.
- `internal/gitfs` – read project files at any ref, merge base (go-git, no checkout).
- `internal/core/model` – nodes, IDs, annotations, coded errors. Database-neutral.
- `internal/core/graph` – graph, topological order, cycles, hashes (GR-4), Tree, Diff.
- `internal/core/{changeset,profile,version}` – the HCL files and their rules.
- `internal/core/state` – `.rizome/` object store, target state types, drift.
- `internal/core/hclfile` – deterministic HCL writing.
- `adapters/postgres` – everything Postgres: state-file parser, scratch DB,
  build, catalog reader (pg_get_* + pg_depend + plpgsql_check), renderer,
  planner (pg-schema-diff + two-pass dependents + online indexes), prune,
  target state schema `rizome_migration`, apply executor.

`internal/core/...` never imports `adapters/...` or `internal/app`.

## How hashing works

State files are built on a private scratch database (reference major =
`project.postgres`, default 18) and read back from the catalog, so source and
live catalogs canonicalise the same way (GR-5). Migration hash = definition +
interface hashes of what the node uses. Targets also record a definition-only
`live_hash` per node, read from their own catalog; drift = live_hash changed,
or a column, constraint, index or trigger added by hand to a table rizome
manages (stored `-`). Other unknown objects are someone else's.
Trees are cached in `.rizome/objects/` keyed by schema file contents.

## Commands

```
go build ./...
go vet ./...
golangci-lint run ./...
go test -short ./...                  # unit tests only
go test ./...                         # + integration (Docker; images below)
go test ./adapters/postgres -update   # rewrite golden files, review the diff
docker build -t rizome-scratch:18 --build-arg PG=18 - < adapters/postgres/scratch.Dockerfile
docker build -t rizome-scratch:14 --build-arg PG=14 - < adapters/postgres/scratch.Dockerfile
```

Integration tests start their own containers (testcontainers). Never point a
test or a dev run at a non-local database. Scratch URLs must be localhost.

## Conventions

- Node IDs: `kind:schema.object(.sub)`. Functions use regprocedure argument
  spelling: `function:public.f(integer,text)`.
- Annotations: `-- @rizome:<name>` or `-- @engine:<name>`, P0 names `feature`,
  `uses`, `online`, `requires`; next statement, or next column/constraint
  inside `CREATE TABLE` (there, `feature` only). `requires` continues on a
  `--   | message` line.
- Constraint rule: constraints inside a column definition belong to the column
  node; table-level clauses are `constraint:` nodes; FKs are always `fk:` nodes.
  Without source (pull), single-column constraints with Postgres's default
  name fold into the column.
- Effective feature: own label, else the parent table's.
- Schemas other than public are `schema:<name>` nodes (`CREATE SCHEMA`), selected
  in profiles like any node. Objects in them depend on them. `pull` writes
  them under `schema/<name>/` (`schema.sql`, `tables/`, ...).
- Privileges: only `GRANT`/`REVOKE ... ON FUNCTION` (FN-6) are accepted; they
  create no node, run after every CREATE, and change the function's hash.
  Other GRANTs are P1. Grantees are created on scratch, never on targets
  (missing role = REQUIREMENT_FAILED). ACLs are read owner-independent.
- Errors: `*model.Error` with a stable UPPER_SNAKE `Code` (never renamed),
  node, file:line, message and fix. Collect all errors.
- Config `rizome.hcl`; target state schema `rizome_migration`; local store `.rizome/`.
- Output is deterministic: sort before printing or hashing.
- Golden files: `<package>/testdata/golden/`.
- New dependencies need the user's OK. In use: pg-schema-diff, pgx, cobra,
  hcl/v2, go-git, testcontainers-go (tests).
