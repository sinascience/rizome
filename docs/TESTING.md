# Testing Rizome

## Once: build the scratch images

The scratch database is stock Postgres plus plpgsql_check and pgvector.
Rizome builds the image itself the first time it needs one, but tests expect
both majors to exist already:

```
docker build -t rizome-scratch:18 --build-arg PG=18 - < adapters/postgres/scratch.Dockerfile
docker build -t rizome-scratch:14 --build-arg PG=14 - < adapters/postgres/scratch.Dockerfile
```

## Automated tests

```
go test -short ./...    # unit tests, no Docker (seconds)
go test ./...           # + integration tests on PG14 and PG18 (~5 min)
golangci-lint run ./...
```

The integration tests cover:
- hashing: source vs live (GR-5), determinism, golden graphs
- the `text → citext` plan
- render round trip
- sample round trip: every node's hash equals its latest changeset and version pins
- apply of versions on PG14 and PG18 targets
- drift
- a signed bundle, including tamper detection

## End-to-end replay

```
bash scripts/e2e.sh
```

This replays the whole acme-db history in a throwaway Git repo with the real
binary:
- changesets and versions
- apply to a local PG14 container
- drift, `pull`, `force`
- a base conflict between two branches
- a signed bundle installed offline
- `pr-comment`, `init`

Read `e2e.log` in the printed temp dir. Twelve commands exit non-zero on
purpose: seven `check` runs before their changeset exists, one unapproved
hazard, drift, the conflict (text and JSON) and the tampered bundle.

## Try it by hand

```
go build -o rizome ./cmd/rizome
cd testdata/acme-db
../../rizome check --no-plan          # (outside a branch: no changes)
../../rizome show account.email
../../rizome log column:public.account.email
../../rizome resolve --all-profiles
../../rizome render --format mermaid-graph --profile clinic-basic
../../rizome --json check
```

Against a local database:

```
docker run -d --name pg -e POSTGRES_PASSWORD=pw -p 127.0.0.1:5433:5432 postgres:18
export LOCAL_DATABASE_URL=postgres://postgres:pw@127.0.0.1:5433/postgres?sslmode=disable
../../rizome plan  --db local --to clinic-basic/2.4.0
../../rizome apply --db local --to clinic-basic/2.4.0
../../rizome status --db local
../../rizome hashes --db local
```

The scratch container `rizome-scratch-<major>` stays running between
commands, so they stay fast. Remove it with `rizome scratch stop --pg 18`.

## Benchmark

```
bash scripts/bench.sh 500
```

Generates a 500-table project (indexes, foreign keys, views), then times
`check` cold, after a one-column edit with the base tree cached, and with
the plan. The PRD target is under 10 s with the scratch DB warm.

Measured on Docker Desktop (Windows), 500 tables, scratch warm:

| Run | Time |
|---|---|
| `check --no-plan`, first on a branch, nothing cached | 18 s |
| `check --no-plan`, base tree cached | 7.5–10.7 s |
| `check --no-plan` or `check`, nothing changed | ~1 s |
| `check` with the plan, first time | ~53 s (about 27 s in pg-schema-diff) |

Decision (2026-12-04): the 10 s target applies to `check --no-plan`, which
the pre-push hook runs. The plan is computed in CI (`verify`, `pr-comment`)
and cached in `.rizome/objects`, so later commands on the same schemas reuse
it. Revisit if plans on large schemas become a local bottleneck (options:
plan changed nodes plus their closure, or keep built trees as template DBs).

## Release

```
bash scripts/release.sh v0.1.0      # static binaries + SHA256SUMS in dist/release/
docker build --build-arg VERSION=v0.1.0 -t rizome .
```

The image reaches its scratch container over the Docker bridge network, so
run it with the socket mounted:

```
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -v "$PWD:/work" -w /work rizome check
```

The generated GitLab template needs a runner with Docker on the same host
(shell executor); `docker:dind` cannot reach the scratch container yet.

`.github/workflows/release.yml` does both on a `v*` tag and pushes the
`rizome` and `rizome-scratch:14..18` images to GHCR;
`.github/workflows/ci.yml` runs build, vet, lint and all tests on every PR.
Neither has run yet: the repository has no remote.
