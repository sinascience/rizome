# Rizome

PostgreSQL schema migration engine that versions each schema object (node) on
its own. Spec: `docs/PRD.md` (source of truth; it says `engine`, we ship
`rizome`). Sample project: `testdata/acme-db/`.

## Layout

- `cmd/rizome` – CLI entry point (from M3).
- `internal/core/model` – nodes, IDs, annotations, error type. Database-neutral.
- `internal/core/{graph,hash,changeset,profile,version,state}` – later milestones.
- `adapters/postgres` – everything Postgres-specific: state-file lexer and
  parser now; catalog, hashing, planning and apply later.
- `internal/cli` – command wiring (from M3).
- `spike/` – Phase 0 spike, its own Go module. Not part of the build.

`internal/core/...` must never import `adapters/...`. The CLI wires them.

## Commands

```
go build ./...
go vet ./...
golangci-lint run ./...
go test ./...
go test ./adapters/postgres -update   # rewrite golden files, then review the diff
```

Integration tests (from M2) use testcontainers and need Docker. They only ever
talk to containers they start. Never point a test or a dev run at a
non-local database.

## Conventions

- Node IDs: `kind:schema.object(.sub)`. Functions use regprocedure argument
  spelling: `function:public.f(integer,text)`.
- Annotations: `-- @rizome:<name>` or `-- @engine:<name>`, P0 names `feature`,
  `uses`, `online`, `requires`. They apply to the next statement, or inside
  `CREATE TABLE` to the next column/constraint (there, `feature` only).
  `requires` continues on the next comment line starting with `|`.
- Constraint rule: constraints written inside a column definition (NOT NULL,
  UNIQUE, PRIMARY KEY, CHECK, DEFAULT) belong to the column node. Table-level
  constraint clauses are their own `constraint:` node. Foreign keys are always
  `fk:` nodes. Unnamed CHECK/EXCLUDE constraints and indexes are errors (the
  name is the node ID).
- Errors: `*model.Error` with a stable `Code` (UPPER_SNAKE, never renamed),
  node, file:line, message and a fix. Collect all errors, don't stop at the first.
- Config file is `rizome.hcl`. Target state schema is `rizome_migration`.
  Local hash store is `.rizome/` (gitignored).
- Output must be deterministic: sort map keys before printing or hashing.
- Golden files live in `<package>/testdata/golden/`.
- New dependencies need the user's OK. Allowed: pgschema (`ir`),
  pg-schema-diff, pgx, testcontainers-go, go-git, cobra, an HCL parser, lint/test tools.
