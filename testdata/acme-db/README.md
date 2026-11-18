# acme-db

Sample project for the graph-based schema migration engine.
Every file below is marked by **who writes it** and **whether it is committed**.

| Folder | What it is | Written by | Committed |
|---|---|---|---|
| `schema/` | **State**: what should exist. Plain SQL, one object per file | Developers | Yes |
| `changes/` | **Changesets**: each migration, readable (nodes, base → new hash, SQL plan, diagram) | `engine change` + developer's intent line | Yes |
| `profiles/` | **Profiles**: named selections of nodes (by feature label or node ID) | GUI or by hand | Yes |
| `versions/` | **Versions**: tags pinning a profile to exact migration hashes. Never edited | `engine version create` | Yes |
| `engine.hcl` | Project config: planner, scratch DB, targets, drift ignores | Hand | Yes |
| `.engine/` | Renders, plans, PR comments, caches | Engine | **No** (gitignored) |
| `dist/` | Bundles for on-prem | `engine bundle` | **No** (gitignored) |

## Rules
- Edit `schema/` only. Never write ALTER/DROP there; edit the `CREATE` statement.
- Annotations (`-- @engine:...`) apply to the next statement, or inside `CREATE TABLE` to the next column.
- Changeset files are named by slug, never by number or timestamp. Order comes from the dependency graph.
- There is no shared index/lock file. Everything else is computed from `schema/`, `changes/` and the database.

## Developer loop
```
edit schema/…  →  engine check  →  engine apply --db local  →  engine change "…"  →  PR
```

## Release loop
```
engine version create clinic-basic 2.4.0
engine plan  --to clinic-basic/2.4.0 --db customer-a
engine bundle clinic-basic/2.4.0          # on-prem
```
