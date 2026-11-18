# Project config. Hand-written, committed. Rarely changes.

project "acme-db" {
  postgres     = "16"
  schema_dir   = "schema"
  changes_dir  = "changes"
  profiles_dir = "profiles"
  versions_dir = "versions"
}

# Diff / introspection backend (chosen by the spike)
planner {
  backend = "pgschema"            # pgschema | pg-schema-diff
}

# Only used for rewrite-class changes (expand/contract)
executor "rewrite" {
  backend = "pgroll"
}

# Throwaway Postgres used by `engine check` and `engine verify`.
# Ships with plpgsql_check. Never needed on dev/stg/prod/on-prem.
scratch {
  image = "ghcr.io/acme/engine-scratch:16"
}

# Objects that exist on purpose outside the schema, so they are not drift
drift {
  ignore = [
    "table:public.events_p*",     # monthly partitions created by pg_partman
    "*:public._pgroll_*",         # in-flight expand/contract objects
  ]
}

target "local" { url = env("LOCAL_DATABASE_URL") }
target "dev"   { url = env("DEV_DATABASE_URL"),  allow_force = true }
target "stg"   { url = env("STG_DATABASE_URL") }
target "prod"  { url = env("PROD_DATABASE_URL"), require_approval = true }
