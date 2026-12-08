# 0004: Clinics are kept apart by forced row-level security, checked at build time

Date: 2026-12-08. Status: accepted.

## Context

One database holds every clinic's data. A bug in a query must not be able to show one clinic another's rows, and a stolen console session must not be able to read patient data. The Tenancy design (TC11, TC12, section 6) asks for forced row-level security (RLS), a plain application role, a transaction-local clinic setting, a build-time check and generated leak tests.

## Decision

- **Two group roles**, created by the tenancy module's first migration: `app_role` (the API) and `console_role` (the console). Neither can log in, be a superuser, have `BYPASSRLS` or create anything. The server's real logins are members of them (`deploy/dev/logins.sql` locally; strong passwords from Infisical in production). A table's owner and a superuser skip RLS unless it is forced, so the application must never connect as them: `tenant.VerifyAppRole` is the start-up guard.
- **`tenancy.current_clinic()`** returns the clinic of the current transaction from the setting `app.clinic_id`, or NULL. Policies compare `clinic_id` to it, so no clinic means no rows and no writes.
- **`tenancy.enable_clinic_rls(table)`** enables and forces RLS and adds the one policy, `clinic_rows`, for `app_role`. Every table with a `clinic_id` calls it in the migration that creates the table. It grants nothing: the module grants `app_role` what the table needs, never `TRUNCATE`.
- **`tenant.InTx`** (`internal/platform/tenant`) is the only code that sets the clinic: `set_config('app.clinic_id', id, true)`, for that transaction only. If the function changes the setting, the transaction is rolled back. An architecture test fails the build if any other production code mentions `app.clinic_id` or `set_config(`.
- **`tools/rlslint`** (the checks are in `internal/platform/rls`) runs in CI on a freshly migrated database and in `go test`. It is default deny: every table in a module schema must be a clinic table with forced RLS and exactly the standard policy, or be on a reviewed list in `internal/wiring/rls.go` (`rlsExempt` for queue-like tables that carry ids and times only; `rlsGlobal` for tables that hold no clinic's rows). The console role may hold nothing on a clinic table outside the `tenancy` schema, `app_role` may not `TRUNCATE` any table, and a list entry for a table that no longer exists fails.
- **`testkit.LeakSuite`** generates one test per clinic table: as the API role in clinic A it must read exactly its own rows, change or delete none of clinic B's, be refused when it inserts a row for B, see nothing with no clinic or a forged one, and the console role must be refused. Each clinic table needs a seed in `internal/wiring/leak_seeds_test.go`, which is how a new table is made to come with its test.

## Where this differs from the design document

- The policies use `tenancy.current_clinic()`, not `current_setting('app.clinic_id', true)::uuid`. After a transaction that used `set_config(..., true)`, Postgres leaves the setting on that pooled connection as an empty string, and `''::uuid` raises an error. The bare cast therefore fails the next request on a reused connection instead of returning no rows (checked on Postgres 18; a test fails if the cast comes back). The function wraps it in `NULLIF`.
- The build-time check is stricter than the one in section 6.3. That one only looks at tables with a `clinic_id` column; a clinical table that forgot the column would pass. This one requires every table to be classified, checks the policy text and not just the flags, and blocks `TRUNCATE`, which ignores RLS.
- The exempt list is a reviewed list in code, not a `rls_exempt` table in the database, so a change to it shows in a pull request.

## Consequences

- A new clinic table costs three things in its pull request: the `enable_clinic_rls` call, the grants, and a leak-test seed. Forgetting any of them fails CI.
- Policies must be exactly the standard one. A table that needs a different rule (a row visible to two clinics, say) needs the check widened first, in a reviewed change.
- The check does not look at views or `SECURITY DEFINER` functions, which run with their owner's rights and so skip RLS. The console's counts-only views (Tenancy S2) must be designed with that in mind, and the check extended when they exist.
- Per-process roles for workers (the relay, the timer runner) come with Identity S6; until then workers are not given access to clinic tables.
- Locally the test database user is a superuser, so the tests act as `app_role` with `SET ROLE`; `deploy/dev/logins.sql` also makes real login roles to try the same thing over a connection.
