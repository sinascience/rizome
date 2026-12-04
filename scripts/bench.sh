#!/bin/bash
# Benchmark rizome check on a generated 500-table schema (PRD: < 10 s on a
# laptop with the scratch DB warm). Needs Docker and the rizome-scratch:18
# image. Run from the repo root:  bash scripts/bench.sh [tables]
set -eu
N=${1:-500}
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT=${OUT:-$(mktemp -d)}
R=$OUT/rizome$(go env GOEXE)
(cd "$ROOT" && go build -o "$R" ./cmd/rizome)
W=$OUT/bench
rm -rf "$W"; mkdir -p "$W/schema/tables" "$W/schema/views"; cd "$W"
git init -q -b main && git config core.autocrlf false && git config user.name bench && git config user.email bench@example.invalid
"$R" init . >/dev/null
for i in $(seq 1 "$N"); do
  fk=""
  if [ "$i" -gt 1 ]; then fk=",
  CONSTRAINT t${i}_parent_fk FOREIGN KEY (parent_id) REFERENCES t$((i-1)) (id)"; fi
  cat > "schema/tables/t$i.sql" <<EOF
-- @rizome:feature f$((i % 10))
CREATE TABLE t$i (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  parent_id  bigint,
  name       text NOT NULL,
  email      text UNIQUE,
  amount     numeric(12,2) NOT NULL DEFAULT 0,
  status     text NOT NULL CHECK (status <> ''),
  created_at timestamptz NOT NULL DEFAULT now(),
  note       text$fk
);
CREATE INDEX t${i}_name ON t$i (name, created_at);
EOF
  if [ $((i % 10)) -eq 0 ]; then
    echo "CREATE VIEW v$i AS SELECT id, name, amount FROM t$i WHERE status = 'active';" > "schema/views/v$i.sql"
  fi
done
git add -A && git commit -qm base
# t runs rizome and prints its wall time; exit 2 (could not run) aborts.
t() {
  local s e rc
  s=$(date +%s%N)
  "$R" "$@" >"$OUT/last.txt" 2>&1 && rc=0 || rc=$?
  e=$(date +%s%N)
  if [ "$rc" -ge 2 ]; then echo "rizome $* failed:" >&2; cat "$OUT/last.txt" >&2; exit 1; fi
  echo "$(( (e - s) / 1000000 ))ms (exit $rc)"
}
echo "tables: $N"
v=$(t check --no-plan); echo "warm-up (scratch start, base tree):      $v"
sed -i 's/  note       text/  note       varchar(200)/' schema/tables/t250.sql
rm -rf .rizome
v=$(t check --no-plan); echo "first check on a branch, nothing cached: $v"
sed -i 's/  note       text/  note       varchar(300)/' schema/tables/t251.sql
v=$(t check --no-plan); echo "base cached, another column edited:      $v"
v=$(t check --no-plan); echo "fully cached:                            $v"
v=$(t check); echo "check with plan (computes the plan):     $v"
v=$(t check); echo "check with plan (plan cached):           $v"
