# PRD: Rizome, version control for database schemas

Nov 17, 2026 · @Anis Fajar Fakhruddin · Status: Draft v1

## 1. Overview

We will build Rizome, a database migration engine (PostgreSQL first) that versions each schema object on its own, computes the dependencies between objects, and lets one codebase ship different schema subsets to different customers. In one line: **per-node version control for Postgres schemas, with Git-style branching and conflicts on schema objects, Terraform-style plan/apply and drift detection, built on an existing open-source planner.**

**Name and editions.** The brand is **Rizome**: a rhizome is a root network with no single trunk, like the dependency graph that replaces a single line of migrations. The brand is database-neutral and editions carry the database: Rizome for Postgres (`rizome-pg`) first, later Rizome for MySQL (`rizome-mysql`) and SQL Server (`rizome-mssql`). **Rizome Studio** is the local GUI and **Rizome Cloud** the central manager. Commands in this PRD are written as `engine …`; the shipped CLI is `rizome …` and the config file `rizome.hcl`.

### The problem

Today's migration tools order changes as one global line of files (`v1`, `v2`, or timestamps). That line breaks under parallel work:

- Two branches start from `v1`. Branch A adds `v2`; branch B adds `v2` and `v3` and merges first.
- **Checksum lock:** with Atlas, both branches append to `atlas.sum`. Git picks a side or conflicts, the sum no longer matches the directory, and CI fails.
- **Order lock:** A's file has an older timestamp than B's applied files. The default linear execution mode refuses it as out of order, so force-merging does not help.
- The root cause: A's migration was written against a database state (main at `v1`) that no longer exists. Unrelated changes collide only because they share one sequence.

A second problem has no answer in sequential tools at all: on-prem customers who buy **some features and not others**. With a sequence you cannot take migration 5 without 1 to 4, even when they belong to features the customer never bought.

### The product

- The schema is described as **state**, in plain SQL, one object per file.
- Every object (table, column, index, view, function, trigger, extension…) is a **node** with a content hash, its **migration hash**.
- Dependencies between nodes form a **graph**, computed at column level. Execution order comes from the graph, never from file names or timestamps.
- Conflicts are detected **per node**, at rebase time, before the PR. Branches that touch different nodes never conflict.
- Any subset of nodes that includes its dependencies can be selected as a **profile** and pinned as an immutable **version**, so each customer gets exactly the schema they bought.
- It runs as a CLI inside one service repo, or as a **central database manager** with a GUI that syncs with code repos.

**Positioning.** Rizome is built for AI coding agents working in parallel Git worktrees, where numbered migrations would collide many times a day. With no sequence to collide on, agents only conflict when they really change the same node (section 7.5).

## 2. Goals, non-goals and success metrics

### Goals

1. Parallel branches that touch **different** nodes never conflict.
2. Branches that touch the **same** node conflict at rebase time, on that node only, with a three-way view.
3. Dependencies (FKs, indexes, views, functions, triggers) are computed, not maintained by hand.
4. One codebase can produce **different schemas** by selecting nodes, for on-prem customers with different feature sets.
5. Every database can be checked against the truth, including manual hotfixes (drift).
6. Each migration stays **readable by eye** in the repo: what changed, why, and the exact SQL.
7. Works for code-first teams (CLI) and for teams that prefer a GUI, in one repo or centrally.

### Non-goals

- Databases other than PostgreSQL in the first release. The core is database-neutral; other databases come later as adapters (section 13).
- Data migrations, seeders and business backfills (a separate data app; see section 11).
- Automatic "down migrations". Removal is always explicit.
- Generating fixes for dependents. The engine detects; the user writes.
- Deployment orchestration: rollout waves, fleets, app deploy coordination. The engine produces plans, SQL and bundles; your deploy tooling runs them.
- Sharding topology (deciding which databases are shards).

### Success metrics

| Metric | Target |
| --- | --- |
| Migration conflicts caused by numbering or timestamps | 0 (no sequence exists) |
| Same-node conflicts found before merge (at rebase or in CI) | 100% |
| Profiles that ship a node without its dependencies | 0 (blocked by resolve and verify) |
| PL/pgSQL functions broken by a missing column, found before tagging a version | 100% where plpgsql\_check is available |
| Hand-written ALTER/DROP SQL for routine changes | 0 |
| Time from schema edit to reviewable PR for a routine change | Under 5 minutes |

The last target is an estimate to confirm during the spike.

## 3. Users and personas

| Persona | What they do with the engine | Main surface |
| --- | --- | --- |
| Backend developer | Edits schema files, runs `check`, records changesets, resolves node conflicts on rebase | CLI, editor, PR |
| GUI / non-SQL user | Edits tables, columns and views through forms; changes become changesets or PRs | Local GUI or central manager |
| Release / product owner | Maintains profiles (which features each edition gets) and tags versions | GUI, `engine version` |
| DBA / platform engineer | Owns targets, approvals, drift monitoring and production applies; reviews hazards | Central manager, CLI |
| On-prem customer IT | Installs or upgrades a bundle on their own Postgres; fixes server requirements | Engine binary + bundle |
| Data team | Writes backfills and seeders in the data app, pinned to column hashes | Data app, `engine hashes` |
| Reviewer | Reads the changeset, plan SQL, hazards and affected profiles in the PR comment | PR |

## 4. Core concepts and glossary

The model is Git for schema objects: nodes are files, migration hashes are commits, profiles are branches and versions are tags.

| Term | Meaning | Git analogy | Changes? |
| --- | --- | --- | --- |
| Node | One schema object: table, column, index, FK, view, function, trigger, extension, publication, custom object. ID format `kind:schema.object(.column)`, e.g. `column:public.account.email` | A file | Yes |
| Edge | "Node X uses something node Y creates." Computed, never hand-drawn (except declared `uses`) | — | Recomputed |
| Migration hash | Hash of a node's canonical definition plus the **interface hashes** of what it uses, e.g. `account.email@9ab` | Commit hash | New hash per change |
| Interface hash | The part other nodes rely on: a column's type, a function's name, arguments and return type. Body edits do not change it | — | Only on interface change |
| Changeset | A reviewed change: which nodes moved from which base hash to which new hash, the intent, the SQL plan, a scoped diagram | Commit + message | Immutable once merged |
| Base | The migration hash a change started from. Used for the per-node conflict check | Parent commit | — |
| Base schema | All nodes at a ref (the "as-is" schema) | `main` | Moves forward |
| Feature | Optional label that groups nodes (`@engine:feature billing`). Never required: unlabeled nodes work everywhere and can be selected one by one | — | Free |
| Profile | A named, editable selection of nodes (by feature and/or node ID). Can extend another profile | A branch | Moves forward |
| Profile revision | The counter bumped on every profile save; used to block stale concurrent saves and to roll back a selection | Branch history | +1 per save |
| Version | A name pinned to one exact set of migration hashes, e.g. `clinic-basic/2.4.0`, identified by a snapshot hash | A tag | Never |
| Product release | Pins one version per database for a multi-service product, e.g. `clinic-pro/2026.11` | A release manifest | Never |
| Target | A database the engine plans against and applies to (local, dev, stg, prod, a customer DB) | A remote | Its own state |
| Drift | A target whose live hashes differ from what the engine recorded | Uncommitted remote change | — |

## 5. Editions and deployment modes

One engine core runs under every edition; users pick how much they need, and a project can move between modes without changing its files.

| Edition | For | Includes |
| --- | --- | --- |
| Core (CLI) | One service, one database, code-first teams | Schema model, check, changesets, plan/apply, drift, profiles, versions, bundles |
| Local GUI (`engine ui`) | Teams that prefer forms to SQL | Visual editing, node graph, profile checkboxes, version tagging, pull/push with diff preview. Writes the same files as the CLI |
| Central manager | Many services and databases, or databases with no code repo | Hosted GUI, repo sync, managed targets and credentials, continuous drift monitoring, product releases, users, roles, approvals, audit |

### Rule: the GUI is another editor, not another source of truth

Every GUI change is written to the same `schema/` SQL files a developer edits, through the same engine core. Code users and GUI users share files, changesets, conflict rules and history.

### Sync modes in the central manager (per project)

- **Mode A, repo is the authority (default).** A GUI edit never writes to a database directly; it opens a PR in the service repo with the changed files and changeset. When a PR merges, a webhook updates the manager.
- **Mode B, central is the authority (opt-in).** The schema lives in the manager, backed by its own internal Git history. The manager exports read-only copies to the repo (schema files, later generated types); CI rejects edits to exported files.
- Switching between modes is an explicit action, never automatic.

### Where the files live

- The **engine** has its own repo and ships as a binary and Docker image.
- Each **schema project** lives in the repo of the service that owns the database, as a `db/` folder. One database = one schema project.
- If two services read or write the same database, it is still one schema project, owned by one of them or kept in its own repo.
- The **data app** is separate and talks to the engine only through hashes.

## 6. Functional requirements: schema model

Requirement IDs are used in the release plan. **P0** = first release, **P1** = next, **P2** = later.

### 6.1 State files

| ID | Requirement | Priority |
| --- | --- | --- |
| SM-1 | The schema is described in plain SQL `CREATE` statements under `schema/`. Postgres can run every file as-is | P0 |
| SM-2 | State files contain no `ALTER`, `DROP` or data statements. `CREATE OR REPLACE` is accepted and treated as `CREATE` | P0 |
| SM-3 | One object per file is the convention, not a requirement (a table with its indexes is fine) | P0 |
| SM-4 | Comment annotations are optional. An annotation applies to the next statement, or inside `CREATE TABLE` to the next column | P0 |
| SM-5 | `engine pull` imports an existing database into state files plus a baseline changeset | P0 |

### 6.2 Annotations

| Annotation | Purpose | Priority |
| --- | --- | --- |
| `@engine:feature <label>` | Optional grouping label; a profile can select a whole group at once | P0 |
| `@engine:uses <node>, …` | Declared edges the engine cannot see (dynamic SQL, non-SQL languages) | P0 |
| `@engine:online` | Build an index `CONCURRENTLY`, outside the transaction | P0 |
| `@engine:assert <sql> \| <message>` | Data gate checked before the change | P1 |
| `@engine:requires <sql> \| <message>` | Server requirement checked at plan time | P0 |
| `@engine:renamed-from <node>` | Rename instead of drop + add | P1 |

### 6.3 Graph and hashing

| ID | Requirement | Priority |
| --- | --- | --- |
| GR-1 | Every object becomes a node with a stable ID `kind:schema.object(.column)` | P0 |
| GR-2 | Edges are computed at column level from what each node creates and uses (views, indexes, FKs, constraints, trigger `UPDATE OF`/`WHEN`) | P0 |
| GR-3 | The migration hash is computed on the internal model, never on text: reformatting or switching between SQL and rendered formats changes nothing | P0 |
| GR-4 | Each node has an interface hash and a full hash. Dependents include only the interface hash of what they use, so a function body edit does not ripple | P0 |
| GR-5 | Hash canonicalisation makes source files and live catalog produce identical hashes (Postgres rewrites view SQL, defaults, casts) | P0 |
| GR-6 | Execution order is a topological sort of the graph. No file name or timestamp affects order | P0 |

### 6.4 Where hashes live

Hashes are computed from the schema, never typed by hand; copies are stored only where a specific job needs them.

| Where | What is stored | Why | Committed |
| --- | --- | --- | --- |
| `schema/` files | Nothing | Hashes are computed from the SQL on every `check`, `change` and `verify` | — |
| Changeset files | `base` → `new` hash per changed node | History and the per-node conflict check | Yes |
| Version files | Every node → hash pin, plus the snapshot hash | Defines exactly what a version is, forever | Yes |
| Each target database, `engine` schema | Applied hash per node, current version and snapshot, audit log | Drift check, base check before apply, hashes for the data app | In the database |
| `.engine/` cache | Computed graph and hashes | Speed only; safe to delete | No |
| Central manager | Index of projects, targets and hashes | Fleet views, continuous drift monitoring | Its own database |

At apply time the engine compares the **stored hash** (what it last applied, from `engine.node_state`) with the **live hash** (computed from the target's catalog). A difference is drift and blocks the apply.

```sql
CREATE TABLE engine.node_state (
  node_id     text PRIMARY KEY,   -- 'column:public.account.email'
  hash        text NOT NULL,      -- '9ab'
  version     text,               -- 'clinic-pro/1.2.0'
  changeset   text,               -- 'case-insensitive-email-for-login'
  applied_at  timestamptz NOT NULL
);
-- plus engine.target (current version, snapshot) and engine.audit
```

There is deliberately no file in Git listing every node with its current hash: every PR would edit it and conflict, which is the `atlas.sum` problem again. The current hash of each node on a ref is always recomputed from `schema/` (CF-6).

### 6.5 Object tiers

- **Tier 1, native:** tables, columns, constraints, indexes, FKs, views, materialized views, sequences, enums, domains, functions, procedures, triggers, extensions, publications, declarative partitioning (new tables), RLS policies, grants. Full diff, hash and plan. P0 for tables through extensions; P1 for the rest.
- **Tier 2, custom node:** a black box with declared `uses`, `apply` SQL, a `check` query (for existence, drift and hashing) and optional `remove` SQL. Example: a Citus `create_distributed_table` call. P1.
- **Tier 3, operation:** one-time imperative steps inside a changeset, anchored to `from` and `to` hashes, with a `verify` query. Runs once per database. Example: converting an existing table to partitioned. P1.
- `engine check` nudges users up the tiers when a native form exists. Tier 3 shows a distinct badge in the GUI and the PR comment.
- Runtime-created objects (pg\_partman partitions, extension-owned functions, in-flight pgroll objects) are excluded by ignore patterns so they never count as drift.

### 6.6 Functions and triggers

| ID | Requirement | Priority |
| --- | --- | --- |
| FN-1 | SQL-standard bodies (`BEGIN ATOMIC`): edges come from Postgres's own dependency tracking | P0 |
| FN-2 | PL/pgSQL: edges come from plpgsql\_check (`plpgsql_show_dependency_tb`) on the scratch DB | P0 |
| FN-3 | Dynamic SQL and other languages: declared `@engine:uses`; `check` warns when a function contains `EXECUTE` without `uses`; CI verifies declared edges cover detected ones | P0 |
| FN-4 | Every version is built on a scratch DB and every function and trigger is checked with plpgsql\_check before tagging | P0 |
| FN-5 | Changing argument types = a new node (overloading). Changing the return type = drop + recreate with dependents | P0 |
| FN-6 | `SECURITY DEFINER`, `SET search_path`, owner and grants are part of the hash | P0 |
| FN-7 | Triggers are behavioural nodes: when a profile leaves one out, `resolve` lists it as a warning | P0 |
| FN-8 | Renaming a trigger that shares a table and event with another is flagged (firing order is alphabetical) | P1 |
| FN-9 | plpgsql\_check is needed only on the scratch DB (shipped in the engine's scratch image), never on dev, stg, prod or on-prem. Without it, PL/pgSQL functions are marked **unverified** | P0 |

## 7. Functional requirements: changesets, conflicts and developer workflow

### 7.1 Changesets

| ID | Requirement | Priority |
| --- | --- | --- |
| CS-1 | `engine change "<intent>" [--feature <label>]` writes `changes/<slug>.change`, named by slug, never by number or timestamp | P0 |
| CS-2 | A changeset lists every changed node with `base` and `new` migration hash and a one-line description of the change | P0 |
| CS-3 | It carries the generated plan SQL for the target ref, cost class, hazards, gates, requirements, check results and a scoped Mermaid diagram of the affected nodes | P0 |
| CS-4 | Only the intent line is hand-written. `engine change --update` regenerates the rest; CI rejects a changeset that no longer matches `schema/` | P0 |
| CS-5 | An optional `override` block holds hand-written SQL; CI verifies it reaches the same end state as the state files | P1 |
| CS-6 | Where a changeset is applied is engine state, not file content (`engine status <changeset>`) | P0 |
| CS-7 | `engine log <node>` and `engine blame <table>` show per-node history and which changeset and feature produced each node | P0 |

### 7.2 Conflict detection

| ID | Requirement | Priority |
| --- | --- | --- |
| CF-1 | Each changed node records its base hash, taken from the merge base with the target ref | P0 |
| CF-2 | On rebase, check and CI, the engine compares each base with the current hash on the target ref; a mismatch blocks on that node only | P0 |
| CF-3 | A conflict shows base, theirs and yours for the node, plus the changeset that moved it | P0 |
| CF-4 | Two branches making an identical change produce identical hashes and do not conflict | P0 |
| CF-5 | The same check guards applies: a target whose node is not at the expected base is blocked | P0 |
| CF-6 | There is no shared index or lock file in Git. Every view (`show`, `blame`, `feature`, `matrix`) is computed from `schema/`, `changes/` and engine state | P0 |

### 7.3 Developer workflow

1. Branch, then edit `schema/` (for example change `email text` to `email citext`).
2. `engine check`: lists dependents that must be updated or dropped, with file and line; then shows cost class, hazards and gates. The same check runs in the GUI and on save in the editor.
3. `engine plan --db local` and `engine apply --db local` to try it on a local database. Nothing is recorded yet.
4. `engine change "Case-insensitive email for login" --feature login-v2` writes the changeset.
5. Push and open a PR. CI runs `engine verify` (changeset matches state, bases match main, plan validated on the scratch DB, plpgsql\_check), `engine resolve --all-profiles`, and posts a PR comment listing changed nodes, cost, hazards and **which profiles are affected**.
6. Merge. Tagging versions is a release step, not the developer's.

Detours the workflow must support:

- **Same node changed on main first:** `git rebase main`, then `engine check` shows the three-way conflict; resolve in the file and run `engine change --update`.
- **New node:** `check` reports it is in the base schema only and lists which profiles will pick it up through a feature label they already select.
- **Removing a node:** blocked while anything uses it, listing dependents and affected profiles; the PR comment shows a data-loss warning for dropped columns and tables.

Developers never number files, think about order, edit a checksum file, or write ALTER/DROP for routine changes.

### 7.4 Project tooling installed by `engine init`

`engine init` sets up the guard rails with the project, so the workflow is enforced from the first commit: an agent skill, a CI pipeline and a pre-push hook. Each can be skipped or added later.

```
engine init [--ci github|gitlab|bitbucket|none] [--hooks git|lefthook|none] [--agents claude,cursor,codex|none]
```

**Agent skills.** Coding agents edit schema the way they edit code, so they need the same rules as developers.

| ID | Requirement | Priority |
| --- | --- | --- |
| TL-1 | `init` writes an agent skill (`.claude/skills/engine/SKILL.md`) plus matching rule files for other agents (`AGENTS.md` section, `.cursor/rules/engine.mdc`) | P0 |
| TL-2 | The skill teaches the workflow: edit `CREATE` statements in `schema/`, never write ALTER/DROP; run `engine check` and fix the dependents it lists; record with `engine change`; never edit `versions/` or the generated parts of a changeset; use `@engine:uses` for dynamic SQL | P0 |
| TL-3 | The skill lists the commands with `--json` output so agents can read results, and tells agents to stop and ask before `force`, removals that drop data, or applies to non-local targets | P0 |
| TL-4 | `engine skills update` refreshes the files when the engine version changes, keeping local additions in a marked section | P1 |

**CI templates.**

| ID | Requirement | Priority |
| --- | --- | --- |
| TL-5 | `init --ci github` writes `.github/workflows/schema.yml`: on PRs touching `db/**`, run `engine verify --against <base branch>`, `engine resolve --all-profiles`, `engine pr-comment --post` | P0 |
| TL-6 | The same pipeline for GitLab CI (`.gitlab-ci.yml` include) | P0 |
| TL-7 | Bitbucket Pipelines and a generic shell script for other CI systems | P1 |
| TL-8 | An optional release job: `engine version create` and `engine bundle push` on a release tag | P1 |
| TL-9 | `engine ci init <provider>` adds or regenerates a template later | P0 |

**Pre-push hook.** Catches the problems CI would catch, before the push leaves the machine.

| ID | Requirement | Priority |
| --- | --- | --- |
| TL-10 | The hook runs only when `db/**` changed and calls `engine check --strict` (dependents, base conflicts against the upstream branch, annotation errors) and `engine change --verify` (every changeset matches `schema/`) | P0 |
| TL-11 | `--hooks git` installs a plain `.git/hooks/pre-push` script; `engine hooks install` reinstalls it after a clone | P0 |
| TL-12 | `--hooks lefthook` adds an entry to `lefthook.yml` instead, merged into an existing file without touching other hooks | P0 |
| TL-13 | The hook works offline; the scratch-DB checks (plpgsql\_check, plan validation) stay in CI, so a push takes seconds | P0 |
| TL-14 | Skipping is possible with the standard `git push --no-verify`; CI still enforces everything | P0 |

The lefthook entry `init` writes:

```yaml
pre-push:
  commands:
    engine-check:
      glob: "db/**"
      run: engine check --strict --upstream && engine change --verify
```

### 7.5 AI agents and parallel worktrees

Several agents working at once, each in its own Git worktree, produce the parallel-branch problem many times a day; Rizome must make that safe without a human coordinating them.

| ID | Requirement | Priority |
| --- | --- | --- |
| AG-1 | **Database per worktree:** `rizome dev up` gives each worktree its own local database or Postgres schema, named after its branch, created from the base schema at the worktree's merge base. `rizome dev down` removes it | P1 |
| AG-2 | `rizome apply --db local` resolves to the current worktree's own database automatically, so agents never apply to each other's | P1 |
| AG-3 | **Cross-worktree conflict check:** `rizome check --worktrees` reads every local worktree of the repo and warns before anyone pushes when two of them change the same node ("`agent-3` and `agent-5` both changed `view:public.account_view`") | P1 |
| AG-4 | The cross-worktree check also flags **dependency overlaps**: one worktree removes or alters a node that another worktree's new node uses | P1 |
| AG-5 | **MCP server:** `rizome mcp` exposes `check`, `plan`, `show`, `resolve`, `log` and `blame` as tools with structured results; write actions beyond the local worktree database are not exposed | P1 |
| AG-6 | **Agent-readable errors:** every block carries a stable code, the node, the file and line, and the next command to run (for example `DEPENDENT_BLOCKS: update schema/views/account_view.sql:4, then rizome check`) | P0 |
| AG-7 | `--json` on every command, with the same codes as AG-6 | P0 |
| AG-8 | Commands are safe to run concurrently from several worktrees: local caches are per worktree, the shared scratch image is reused read-only, and each scratch database is private to one run | P1 |
| AG-9 | Agents never get production access through Rizome: the agent skill (TL-1) and MCP server refuse `force`, non-local applies and removals that drop data, and tell the agent to ask a person | P0 |

Worked example: five agents in five worktrees add five features. Three touch different nodes and merge in any order with no conflict. Two both edit `account_view`: `rizome check --worktrees` warns both before they push, and whichever merges second resolves the view on rebase.

## 8. Functional requirements: profiles, versions, bundles and products

The deploy unit is a **node selection**, not a changeset. Changesets are the history; a version is what ships.

### 8.1 Selection rules

- **Nodes are opt-in.** A node ships only if the profile selects it, directly or through a feature label.
- **A node ships only if all of its dependencies ship.** Selecting a node whose dependency is missing is refused with the reason ("needs `column:public.account.phone` from feature *profile*").
- **Exclusion cascades.** A node left out takes its dependents with it, down the graph.
- **The engine never adds anything silently.** Shared nodes with mixed features (for example a view using columns from two features) have no special handling: they ship only when selected and when every dependency is in the profile.
- New nodes appear in a profile only through a feature label it already selects, never by surprise.

Feature labels are only a way to group nodes. A profile can select by group, by individual node, or both, and a project with no labels at all works fully.

### 8.2 Profiles

| ID | Requirement | Priority |
| --- | --- | --- |
| PF-1 | A profile file in `profiles/` selects by `features`, `nodes` and optional `exclude` | P0 |
| PF-2 | `extends` inherits another profile, including its future edits | P0 |
| PF-3 | Every save bumps `revision`; a save based on an older revision is blocked, same rule as node bases | P0 |
| PF-4 | `engine resolve <profile>` prints shipped nodes, left-out nodes with reasons, and behavioural nodes left out | P0 |
| PF-5 | Rolling back a profile revision restores the selection; applying it to a database still follows the removal rules (section 9) | P1 |

### 8.3 Versions

| ID | Requirement | Priority |
| --- | --- | --- |
| VR-1 | `engine version create <profile> <x.y.z>` writes an immutable file in `versions/<profile>/` pinning every resolved node to its migration hash, plus profile revision, ref, commit and snapshot hash | P0 |
| VR-2 | A version is built on the scratch DB and passes plpgsql\_check before it is written | P0 |
| VR-3 | The base schema can be tagged too (`base/2026.11`) | P0 |
| VR-4 | `engine diff <profile>/<a>..<b>` lists nodes added, changed and removed | P0 |
| VR-5 | Rollback = plan to an older version; removal rules still apply | P0 |

### 8.4 Bundles and on-prem

| ID | Requirement | Priority |
| --- | --- | --- |
| BD-1 | `engine bundle <version>` packages the selected schema subset, relevant changesets, the version file and a signature | P0 |
| BD-2 | The engine binary plans and applies a bundle offline: `engine plan --bundle … --db …` | P0 |
| BD-3 | Server requirements (for example pgvector installed) are checked before any step runs, with a message for the customer's IT | P0 |
| BD-4 | Adding a feature later = a new version and bundle; the engine adds only the new nodes and leaves nodes already at the right hash untouched | P0 |
| BD-5 | `engine bundle push/pull` publishes and fetches bundles from an OCI registry | P1 |

### 8.5 Multi-service products

- Each database has its own schema project in its owning service. There are no edges across databases.
- Services use the **same profile names** by convention; each profile selects that service's own nodes.
- A **product release** file pins one version per database and lives in the team's release or deploy repo.
- `engine product install <product>/<release> --db name=url …` runs every check on every database before changing any of them (P1).

## 9. Functional requirements: plan and apply safety

Every apply runs the same guarded sequence; nothing executes until every check has passed.

### 9.1 The apply sequence

1. Take a Postgres advisory lock for the target (one apply per database at a time).
2. **Drift check:** compare stored hashes with live hashes read from the catalog. Drift blocks with a precise report.
3. **Base check:** every node to change must be at its expected base.
4. **Requirements:** server checks (extensions available, settings such as `wal_level`, privileges).
5. **Gates:** data assertions (for example no duplicate emails before a unique index).
6. Execute: one transaction for catalog-only steps; separate steps for `CONCURRENTLY` builds; pgroll for rewrites.
7. Record new hashes and an audit entry in the engine's own schema; release the lock.

### 9.2 Requirements

| ID | Requirement | Priority |
| --- | --- | --- |
| AP-1 | `engine plan --to <version or ref> --db <target>` computes the plan against the live database every time and flags when it differs from the reviewed plan | P0 |
| AP-2 | Every step is classified: **catalog-only** (in the transaction), **online** (own step, e.g. `CREATE INDEX CONCURRENTLY`, `NOT VALID` + `VALIDATE`), **rewrite** (expand/contract) | P0 |
| AP-3 | Hazards are named and need explicit approval (index gap, table rewrite, long lock, data loss) | P0 |
| AP-4 | Alter is forward-only: changing a node blocks until the user updates or drops every dependent; the plan then drops and recreates dependents in dependency order inside one transaction | P0 |
| AP-5 | Removal is explicit and blocked while anything depends on the node (like `DROP … RESTRICT`); dropping a column or table warns about data loss | P0 |
| AP-6 | A failed `CREATE INDEX CONCURRENTLY` leaves an INVALID index; the engine detects and drops it | P0 |
| AP-7 | Rewrite class uses expand/contract at column level: add the shadow column + sync trigger, batched backfill, concurrent index, short swap transaction, contract later as its own step | P1 |
| AP-8 | `--skip-backfill` is allowed at the user's risk; contract still refuses while rows have the old value set and the new one null, unless `--force` | P1 |
| AP-9 | Interrupted expand/contract resumes from its recorded phase | P1 |
| AP-10 | `engine pull --db <target>` turns drift into a PR (mode A) or a pending change (mode B); only trusted targets may be pulled; in-flight engine objects are ignored | P0 |
| AP-11 | `engine force --db <target> --ref <ref>` resets nodes and dependents to a ref, may drop data, and is allowed only where `allow_force` is set (dev) | P0 |
| AP-12 | Output strategies: apply directly, export SQL, or export a bundle, so any deploy tool can run it | P0 |
| AP-13 | Expand and contract phases are exposed separately (`--phase expand\|contract`) so deploy tooling can run contract after the app rollout | P1 |

## 10. Functional requirements: GUI and central manager

The GUI ships local first (`engine ui`); the hosted central manager follows with sync, targets and access control.

### 10.1 GUI (local and hosted)

| ID | Requirement | Priority |
| --- | --- | --- |
| UI-1 | Edit tables, columns, indexes and views through forms; every edit is written to the `schema/` SQL files | P1 |
| UI-2 | Run `check` live: changed nodes highlighted, blocked dependents in red with a link to open them | P1 |
| UI-3 | Save = create or update a changeset; the user types the intent line | P1 |
| UI-4 | Node card: definition, migration hash, depends on, used by, feature, version history, applied version per target | P1 |
| UI-5 | Graph view of the selected subgraph, coloured by feature; full-schema views are scoped (`--depth`, one table, one changeset) | P1 |
| UI-6 | Profile editor: a checkbox tree of features and nodes; unchecking a needed node is refused with the reason; left-out nodes greyed with the reason | P1 |
| UI-7 | Version tagging and version diff | P1 |
| UI-8 | Pull (database → schema) and push (schema → database) both show a diff, cost, hazards and gates before anything is written | P1 |
| UI-9 | Renders: SQL, schema-file view (HCL), Mermaid ERD, Mermaid node graph. Diagrams are output only | P0 (CLI `engine render`), P1 (GUI) |

### 10.2 Central manager

| ID | Requirement | Priority |
| --- | --- | --- |
| CM-1 | Register projects with an authority mode: A (repo) or B (central) | P2 |
| CM-2 | Mode A: GUI edits open PRs in the service repo; merges update the manager by webhook | P2 |
| CM-3 | Mode B: schema kept in the manager's internal Git; one-way export of read-only files to the repo; CI rejects edits to exported files | P2 |
| CM-4 | Managed targets with stored credentials, environments and per-target policies (approval required, force allowed) | P2 |
| CM-5 | Continuous drift monitoring across all targets, with alerts | P2 |
| CM-6 | Product view: product releases, which version each database is pinned to, multi-database install | P2 |
| CM-7 | Users and roles: who may edit schema, edit profiles, tag versions, apply to each target, force, pull | P2 |
| CM-8 | Audit log of every edit, tag, plan approval and apply | P2 |

## 11. Data migration contract

Data migrations, seeders and business backfills live in a separate data app; the engine only tells it which migration hash each column is at.

- A job declares the columns it **reads** and **writes**, each pinned to a migration hash: `reads = ["column:public.account.id@a1f"]`, `writes = ["column:public.account.org@7d2"]`.
- The job runs only if every pinned column is at exactly that hash on the target. Pins are per column, so unrelated changes (a new index, a new column elsewhere) do not invalidate them.
- The engine exposes hashes per target: `engine hashes --db <target>` and a read-only view in the engine schema (P0).
- The mechanical copy step of expand/contract is **not** a data migration: the engine owns it (AP-7).
- Gates are the boundary: if a schema change needs clean data first (duplicates before a unique index), the engine's assertion fails with a clear message and fixing the data is the business's job.

## 12. Non-functional requirements

| Area | Requirement |
| --- | --- |
| Postgres support | PostgreSQL 14 to 18 (14 is the first with `BEGIN ATOMIC` dependency tracking) |
| Determinism | The same inputs always produce the same hashes, graph order and plan SQL |
| Atomicity | Catalog-only steps run in one transaction; a failure leaves the target unchanged |
| Concurrency | One apply per target via advisory lock; concurrent edits to a node or profile are caught by base and revision checks |
| Performance | `engine check` on a schema of 500 tables returns in under 10 s on a laptop, scratch DB warm (target to confirm in the spike) |
| Live hashing | Hash only the nodes in the plan and their dependents before apply; full drift scans run separately |
| Offline | Core CLI and bundles work with no network access (on-prem) |
| Security | Credentials never written to repo files (env vars or the manager's secret store); bundles signed; `force` and prod applies gated by role |
| Footprint on targets | Only an `engine` schema with state and audit tables; no extensions required on targets |
| Packaging | Single static binary (Linux, macOS, Windows) + Docker image + scratch image with plpgsql\_check |
| Compatibility | Projects created by the Core CLI open unchanged in the GUI and the central manager |
| Observability | Every apply writes an audit entry; `--json` output on every command for CI |

## 13. Architecture and build strategy

We combine and extend rather than build from scratch: a thin graph and versioning layer of our own, on top of an open-source Postgres planner, pgroll and plpgsql\_check.

&#91;embedded content: architecture · 3 front-ends, 1 core we build, 3 reused tools\]

All three front-ends call the same core, so a project moves between CLI, GUI and central manager without changing its files.

### Core and database adapters

The core is database-neutral; everything that depends on one database's SQL and catalog lives in an adapter. The reused tools in the diagram form the **Postgres adapter** (`rizome-pg`), the only one in the first release.

| Database-neutral core | Supplied by each adapter |
| --- | --- |
| Node model, IDs, migration and interface hashes | Parsing that database's SQL dialect into nodes |
| Dependency graph and topological order | Introspection of the live catalog, live hashes |
| Changesets, base checks, conflicts | Plan generation and SQL rendering |
| Profiles, selection rules, versions, bundles, product releases | Cost classes and hazards (what locks, what rewrites) |
| Drift logic (stored vs live), engine state tables | Function and trigger analysis (plpgsql\_check is Postgres-only) |
| CLI, Studio, Cloud, hooks, CI templates, agent skill, MCP server | Online techniques (`CONCURRENTLY` and pgroll for Postgres; tools such as gh-ost for MySQL) |

Guarantees differ per database and each adapter's docs state them. The "one atomic transaction" guarantee (AP-4) holds for Postgres, whose DDL is transactional; MySQL commits each DDL statement on its own, so a MySQL adapter must offer resumable steps instead.

Adapter commands follow one pattern, as sqldef does with one command per database: `rizome-pg`, `rizome-mysql`, `rizome-mssql`, all with the same subcommands.

### Build vs reuse

| Layer | Decision | Tool |
| --- | --- | --- |
| Node model, content hashes, per-node base checks | Build | Ours (the core value) |
| Selection, profiles, versions, bundles, product releases | Build | Ours |
| Changesets, renders, PR comment, drift-to-PR flow | Build (thin) | Ours, wrapping the planner's dump and introspection |
| Declarative diff, dependency ordering, introspection | Reuse | pgschema or pg-schema-diff |
| Hazards, plan validation on a temporary DB | Reuse + extend | pg-schema-diff hazards + our assertions and requirements |
| Expand/contract, backfill, versioned views | Reuse | pgroll, rewrite class only |
| PL/pgSQL dependencies and validation | Reuse | plpgsql\_check on the scratch DB |
| GUI and central manager | Build | Ours |

Why not from scratch: the expensive part of a migration engine is correct introspection and ordering of every Postgres object type across versions 14 to 18. The planners above already cover it. What nobody ships is the per-node versioning, conflict detection and selection layer, so that is where our effort goes.

### Spike (1 to 2 weeks) and exit criteria

Run pgschema and pg-schema-diff through the same five tests, each with a stub of our hash layer:

1. Alter `email` while a view and an index depend on it: are the dependency edges exposed to us?
2. A PL/pgSQL function that uses a column: is the dependency visible (with plpgsql\_check)?
3. A column rename: can it be kept from becoming drop + add?
4. Hashing: is there a stable, normalised per-object definition, identical from source files and from a live database?
5. A rewrite-class change handed to pgroll end to end.

Exit: a candidate that passes tests 1, 4 and 5 through its library API without forking becomes the planner. Tests 2 and 3 are expected to need our own code either way. Only if both fail test 4 do we fork the better one; we do not start from zero.

### Prior art considered

| Tool | What it covers | Why it is not the base |
| --- | --- | --- |
| Atlas | Declarative apply, linting, drift detection | Global linear history is the problem we are solving; drift detection is a paid tier |
| Bytebase | Declarative SDL for Postgres, approvals, export, GitOps | A large multi-engine platform with timestamp versions, not an extensible library; could sit above our engine for approvals |
| Supabase pg-delta | Catalog-based dependency graph, wide object coverage, one file per object | Shipped through npm; library use unclear; no drift detection |
| Sqitch | Changes with declared dependencies | SQL-script based; useful as a reference only |
| PlanetScale branching | Three-way merge of schema branches | Built into their platform; a design reference for our conflict check |

Also watch **Prisma 8** (release candidate): its migrations no longer form one timestamp-ordered list; each records the schema state it starts from and produces, forming a graph ([docs](https://www.prisma.io/docs/orm/v8/migrations/the-migration-graph)). That confirms the direction, but it works per migration rather than per node, has no profiles or selection, and is tied to Prisma's ORM.

Sources: [pgschema](https://github.com/pgplex/pgschema) · [pg-schema-diff](https://github.com/stripe/pg-schema-diff/) · [pgroll](https://xata.io/open-source/pgroll) · [plpgsql\_check](https://pgxn.org/dist/plpgsql_check/2.7.14/) · [Bytebase state-based workflow](https://docs.bytebase.com/gitops/state-based-workflow/overview) · [Supabase pg-delta](https://supabase.com/blog/declarative-schemas-2-0-pg-delta.md) · [Atlas drift detection](https://atlasgo.io/versioned/drift-detection) · [PlanetScale three-way merge](https://planetscale.com/blog/database-branching-three-way-merge-schema-changes)

## 14. Release plan and milestones

The first release is the Core CLI with every P0 requirement; the GUI and the central manager follow, each behind a gate.

&#91;embedded content: release plan · 4 phases, 3 gates\]

Requirements marked P0, P1 and P2 in sections 6 to 10 belong to phases 1, 2 and 3. Phase durations after the spike are set once the planner is chosen.

## 15. Risks and open questions

### Risks

| Risk | Impact | Mitigation |
| --- | --- | --- |
| Planner does not expose a stable per-object model through its library API | No reliable hashing; the core idea fails | Spike test 4 is the gate; fallback is to fork the better candidate |
| Hash canonicalisation misses a Postgres rewrite (view SQL, defaults, casts) | False drift on every check | Canonicalise through the catalog on the scratch DB for both sides; golden tests per object type |
| Hidden dependencies in PL/pgSQL or dynamic SQL | A profile ships a broken function | plpgsql\_check edges + validation on every version; `EXECUTE` without `uses` warns |
| Two state owners (planner and pgroll) | Inconsistent state after a failed rewrite | pgroll used only for rewrite class; engine records the phase; `pull` ignores pgroll objects |
| Upstream tool slows down or changes direction | Maintenance burden | Pick an Apache-2.0 Go library so forking stays possible |
| Renames look like drop + add | Data loss | `@engine:renamed-from` (P1); `check` flags a drop + add of the same type in one change |
| Profiles multiply | Too many versions to test | Every version is built and checked on the scratch DB in CI |

### Open questions

- [ ] Planner backend: pgschema or pg-schema-diff (decided by the spike).
- [ ] Node identity across renames: stable IDs separate from names, or the rename annotation only?
- [ ] Changeset retention: keep every changeset, or fold changesets applied everywhere into a checkpoint baseline?
- [ ] Product releases: do services always ship together, or can a customer upgrade one service alone (needing compatibility rules)?
- [ ] Licensing model across Core, GUI and central manager.
- [ ] Expand/contract and versioned views: adopt pgroll's `search_path` versioning for app compatibility, or leave app coordination to deploy tooling only?

* [ ] Trademark clearance for Rizome in Nice classes 9 and 42; secure domains and a GitHub organisation (the `rizome` username is taken).

## 16. Appendix: CLI reference and file layout

### Commands

| Command | Does | Priority |
| --- | --- | --- |
| `engine init` | Create `engine.hcl`, folders and `.gitignore` | P0 |
| `engine pull --db <target>` | Import a database into state files, or turn drift into a PR | P0 |
| `engine check` | Dependents to fix, cost, hazards, gates, conflicts | P0 |
| `engine change "<intent>" [--feature <label>] [--update]` | Write or refresh a changeset | P0 |
| `engine verify [--against <ref>]` | CI: changesets match state, bases match, plan on scratch DB, plpgsql\_check | P0 |
| `engine plan --to <version\|ref> --db <target>` | Plan against the live database | P0 |
| `engine apply --to <version\|ref> --db <target> [--phase expand\|contract]` | Guarded apply | P0 |
| `engine status [<changeset>] --db <target>` | Applied version, drift, where a changeset is applied | P0 |
| `engine show <node>` / `log <node>` / `blame <table>` | Node card, history, ownership | P0 |
| `engine feature <label>` / `matrix` | Nodes per feature; nodes × targets | P1 |
| `engine resolve <profile> \| --all-profiles` | Shipped and left-out nodes with reasons | P0 |
| `engine version create <profile> <x.y.z>` / `diff <a>..<b>` | Tag and compare versions | P0 |
| `engine bundle <version>` / `bundle push\|pull` | On-prem packages, registry | P0 / P1 |
| `engine render --format sql\|hcl\|mermaid-erd\|mermaid-graph` | Other views of the model | P0 |
| `engine force --db <target> --ref <ref>` | Reset nodes on dev only | P0 |
| `engine hashes --db <target>` | Hashes for the data app | P0 |
| `engine product install <product>/<release>` | Multi-database install | P1 |
| `engine ui` | Local GUI | P1 |
| `engine pr-comment --post` | CI summary on the PR | P0 |

Project tooling commands (`engine init` flags, `engine hooks install`, `engine skills update`, `engine ci init`) are in section 7.4.

### File layout (one schema project, in the owning service repo)

```
billing-service/
  .github/workflows/schema.yml   CI template from engine init                   (generated once, committed)
  lefthook.yml                   pre-push entry, if --hooks lefthook               (generated once, committed)
  .claude/skills/engine/SKILL.md agent skill (+ AGENTS.md, .cursor/rules)         (generated, committed)
  db/
    engine.hcl            config: planner, scratch image, targets, drift ignores   (hand, committed)
    schema/               state: plain SQL, one object per file                  (hand, committed)
    changes/              changesets, named by slug                              (engine + intent, committed)
    profiles/             named node selections                                  (GUI or hand, committed)
    versions/<profile>/   immutable version files                                (engine, committed)
    .engine/              renders, plans, PR comments                            (engine, gitignored)
    dist/                 bundles                                                (engine, gitignored)
```

A complete sample project with every file type is in the Migration Engine Project Explorer built alongside this PRD.
