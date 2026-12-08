# 0002: One migration folder and version table per module, run by one command

Date: 2026-12-08. Status: accepted.

## Context

Each module owns a Postgres schema and must be removable without touching the others. Migrations must run in dependency order (tenancy first) from one command, locally and on the VPS.

## Decision

- Migrations are plain `.sql` files in goose format, one folder per module. They go forward only; a column is removed in a later release than the one that stops using it.
- `internal/platform/db.Migrate` creates each module's schema if missing and runs the module's migrations with goose, in the order `internal/wiring.Migrations` lists them.
- Each module's version table is `<module>.goose_version`, inside its own schema, so dropping the schema drops the module's history with it.
- Each migration runs in one transaction, and a Postgres advisory lock keeps two runners from migrating at the same time.
- goose is used as a library from our own `cmd/migrate`, so there is no extra program to install.

## Consequences

- A module with no migrations is simply not listed.
- Module names are limited to lowercase letters, digits and underscores, because they are quoted into SQL.
- The runner creates the schemas, so it needs a role that may create schemas. The application role will not have that.
- If goose is ever replaced, only `internal/platform/db/migrate.go` changes; the `.sql` files stay.
