"""Write the acme-db schema as it was at each stage of its history.

usage: python acme_stages.py <final schema dir> <out project dir> <stage 0..6>
"""
import os, re, shutil, sys

src, out, stage = sys.argv[1], sys.argv[2], int(sys.argv[3])

def read(p):
    return open(os.path.join(src, p), encoding="utf-8").read()

files = {}

account = read("tables/account.sql")
if stage < 4:
    account = account.replace("email      citext", "email      text")
if stage < 3:
    account = account.replace("\n  -- @engine:feature profile\n  phone      text\n", "\n")
    account = account.replace("email      text,\n", "email      text\n")
if stage < 2:
    account = account.replace("\n  -- @engine:feature onboarding\n  email      text\n", "\n")
    account = account.split("\n-- @engine:feature onboarding\n-- @engine:online")[0]
    account = account.replace("org        text,\n", "org        text\n")
if stage < 1:
    account = account.replace("created_at timestamptz NOT NULL DEFAULT now(),\n\n  -- @engine:feature multi-tenant\n  org        text\n",
                              "created_at timestamptz NOT NULL DEFAULT now()\n")
account = re.sub(r",(\s*\n\s*\))", r"\1", account)
account = re.sub(r"\n\n+\);", "\n);", account)
files["tables/account.sql"] = account
files["tables/invoice.sql"] = read("tables/invoice.sql")
files["views/invoice_summary.sql"] = read("views/invoice_summary.sql")
if stage >= 2:
    v = read("views/account_view.sql")
    if stage < 3:
        v = v.replace("org, email, phone", "org, email")
    files["views/account_view.sql"] = v
if stage >= 4:
    files["extensions/citext.sql"] = read("extensions/citext.sql")
    files["functions/normalize_email.sql"] = read("functions/normalize_email.sql")
if stage >= 5:
    files["tables/audit_log.sql"] = read("tables/audit_log.sql")
    files["functions/log_email_change.sql"] = read("functions/log_email_change.sql")
    files["triggers/account_audit_email.sql"] = read("triggers/account_audit_email.sql")
if stage >= 6:
    files["extensions/vector.sql"] = read("extensions/vector.sql")
    files["tables/document_embedding.sql"] = read("tables/document_embedding.sql")

schema = os.path.join(out, "schema")
shutil.rmtree(schema, ignore_errors=True)
for name, text in files.items():
    p = os.path.join(schema, name)
    os.makedirs(os.path.dirname(p), exist_ok=True)
    open(p, "w", encoding="utf-8", newline="\n").write(text)
