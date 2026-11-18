#!/bin/bash
# End-to-end: replay the acme-db history with the real rizome binary against
# a throwaway local Postgres target. Needs Docker, git, python3 and the
# rizome-scratch:14/18 images (see CLAUDE.md). Run from the repo root:
#   bash scripts/e2e.sh            (log in $OUT/e2e.log)
# It starts the container rizome-e2e-target on 127.0.0.1:55414 and leaves it
# running; remove it with: docker rm -f rizome-e2e-target
set -u
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT=${OUT:-$(mktemp -d)}
S=$OUT
F=$ROOT/testdata/acme-db
STAGES=$ROOT/scripts/acme_stages.py
R=$OUT/rizome$(go env GOEXE)
(cd "$ROOT" && go build -o "$R" ./cmd/rizome) || exit 1
docker rm -f rizome-e2e-target >/dev/null 2>&1
docker run -d --name rizome-e2e-target -e POSTGRES_PASSWORD=pw -p 127.0.0.1:55414:5432 rizome-scratch:14 >/dev/null || exit 1
until docker exec rizome-e2e-target pg_isready -U postgres -q; do sleep 1; done; sleep 2
W=$OUT/e2e
rm -rf "$W"; mkdir -p "$W"; cd "$W" || exit 1
export DEV_DATABASE_URL="postgres://postgres:pw@127.0.0.1:55414/postgres?sslmode=disable"
git init -q -b main && git config core.autocrlf false && git config user.name "sina" && git config user.email "dev@example.invalid"
sed -e 's/^target "dev" {/target "dev" {\n  trusted     = true/' "$F/rizome.hcl" > rizome.hcl
printf '.rizome/\ndist/\n' > .gitignore
mkdir -p profiles changes versions

step() { echo; echo "################ $*"; }
run() { echo "\$ rizome $*"; "$R" "$@"; echo "[exit $?]"; }
commit() { git add -A && git commit -qm "$1"; }

profile_basic() {
cat > profiles/clinic-basic.profile <<EOF
# Profile: a named selection of nodes. Edited in the GUI or by hand. Committed.
# \`revision\` is bumped on every save; a save based on an older revision is blocked.

profile "clinic-basic" {
  revision    = $1
  description = "Billing for single clinics. No login, no contact data."

  features = [$2]
}
EOF
}

step "stage 0: baseline"
commit "Project config"
python "$STAGES" "$F/schema" . 0
profile_basic 2 '"core", "billing"'
run check --no-plan
run change "Init baseline"
cat changes/*.change
commit "Record baseline"
run version create clinic-basic 2.3.0
commit "Tag clinic-basic 2.3.0"
run apply --db dev --profile clinic-basic --allow-hazards all
run status --db dev

step "stage 1: add org"
git checkout -qb add-account-org
python "$STAGES" "$F/schema" . 1
profile_basic 3 '"core", "billing", "multi-tenant"'
run check
run change "Add account org" --feature multi-tenant
run change --verify
commit "Add org"
run verify
git checkout -q main && git merge -q --no-ff add-account-org -m "Merge add-account-org"
run version create clinic-basic 2.4.0
commit "Tag clinic-basic 2.4.0"
run diff clinic-basic/2.3.0..2.4.0
run plan --db dev --to clinic-basic/2.4.0
run apply --db dev --to clinic-basic/2.4.0
run hashes --db dev

for st in 2:add-account-email:"Add account email":onboarding 3:add-phone:"Add phone":profile 4:case-insensitive-email-for-login:"Case-insensitive email for login":login-v2 5:add-email-audit:"Add email audit":audit 6:add-document-embeddings:"Add document embeddings":ai; do
  IFS=: read -r n branch intent feat <<<"$st"
  step "stage $n: $branch"
  git checkout -qb "$branch"
  python "$STAGES" "$F/schema" . "$n"
  run check
  run change "$intent" --feature "$feat"
  commit "$intent"
  git checkout -q main && git merge -q --no-ff "$branch" -m "Merge $branch"
done
cat changes/case-insensitive-email-for-login.change

step "clinic-pro"
cat > profiles/clinic-pro.profile <<'EOF'
profile "clinic-pro" {
  revision    = 5
  extends     = "clinic-basic"     # gets everything clinic-basic gets, including future edits
  description = "Clinics with login, contact data, audit and document search."

  features = ["onboarding", "profile", "audit", "ai"]

  # Shared node with no feature label: selected explicitly.
  # Allowed because org (clinic-basic), email (onboarding) and phone (profile) are all in.
  nodes = ["view:public.account_view"]
}
EOF
commit "Add clinic-pro profile"
run resolve --all-profiles
run version create clinic-pro 1.2.0
commit "Tag clinic-pro 1.2.0"
# changes/ and versions/ here are what testdata/acme-db holds
rm -rf "$S/sample-out"; mkdir -p "$S/sample-out"; cp -r changes versions "$S/sample-out/"
run log column:public.account.email
run blame account
run show account.email
run render --format mermaid-erd
run render --format hcl --profile clinic-basic

step "upgrade dev to clinic-pro (adds features, recreates the view)"
run plan --db dev --to clinic-pro/1.2.0 --profile clinic-pro
run apply --db dev --to clinic-pro/1.2.0 --allow-hazards all
run status case-insensitive-email-for-login --db dev

step "drift"
psql_exec() { docker exec rizome-e2e-target psql -U postgres -qc "$1"; }
psql_exec "ALTER TABLE account ADD COLUMN nickname text; ALTER TABLE invoice ALTER COLUMN org SET DEFAULT 'x';"
run plan --db dev --to clinic-pro/1.2.0
run pull --db dev --dry-run
run force --db dev --ref clinic-pro/1.2.0 --profile clinic-pro
run status --db dev

step "conflict"
git checkout -qb feature-a
sed -i 's/SELECT id, username, org, email, phone/SELECT id, username, org, email, phone, created_at/' schema/views/account_view.sql
run change "Show created_at in account_view"
commit "A"
git checkout -q main && git checkout -qb feature-b
sed -i 's/SELECT id, username, org, email, phone/SELECT id, org, email, phone, username/' schema/views/account_view.sql
run change "Reorder account_view"
commit "B"
git checkout -q main && git merge -q --no-ff feature-b -m "Merge B"
git checkout -q feature-a
run check --no-plan
run --json check --no-plan
git checkout -q main

step "bundle"
rm -f "$S/e2e-key.key" "$S/e2e-key.pub"; run keygen "$S/e2e-key"
run bundle clinic-basic/2.4.0 --key "$S/e2e-key.key"
ls -R dist | head -30
docker exec rizome-e2e-target psql -U postgres -qc "CREATE DATABASE customer"
run plan --bundle dist/clinic-basic-2.4.0.bundle --pubkey "$S/e2e-key.pub" --db "postgres://postgres:pw@127.0.0.1:55414/customer?sslmode=disable"
run apply --bundle dist/clinic-basic-2.4.0.bundle --pubkey "$S/e2e-key.pub" --db "postgres://postgres:pw@127.0.0.1:55414/customer?sslmode=disable"
echo "tamper" >> dist/clinic-basic-2.4.0.bundle/schema/tables/account.sql
run plan --bundle dist/clinic-basic-2.4.0.bundle --pubkey "$S/e2e-key.pub" --db "postgres://postgres:pw@127.0.0.1:55414/customer?sslmode=disable"

step "pr-comment and init"
git checkout -q feature-a
run pr-comment
git checkout -q main
rm -rf "$S/e2e-init"; mkdir -p "$S/e2e-init" && cd "$S/e2e-init" && git init -q && run init db --ci github --hooks lefthook --agents claude,cursor,codex && find . -type f -not -path './.git/*' | sort
