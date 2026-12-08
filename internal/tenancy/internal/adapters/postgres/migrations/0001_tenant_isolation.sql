-- +goose Up
-- Tenancy S0: the machinery that keeps one clinic's rows away from another's.
--
-- 1. Two group roles. The API connects as a login role that is a member of app_role; the console
--    connects as a member of console_role. Group roles hold the privileges, login roles are made
--    at deploy time with their own passwords (deploy/dev/logins.sql for local work).
-- 2. tenancy.current_clinic(): the clinic the current transaction belongs to, or NULL.
-- 3. tenancy.enable_clinic_rls(table): turns on forced row-level security for a clinic table.
--
-- Every other module calls enable_clinic_rls on each table that has a clinic_id, in the same
-- migration that creates it. tools/rlslint fails the build when one forgets.

-- The roles are cluster-wide, not per database, so create them only if they are missing and then
-- make sure they have no powers that would let them skip row-level security.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_role') THEN
        CREATE ROLE app_role;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'console_role') THEN
        CREATE ROLE console_role;
    END IF;
    ALTER ROLE app_role     NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
    ALTER ROLE console_role NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
END
$$;
-- +goose StatementEnd

-- Both roles may look inside the tenancy schema (the helper functions live here). Neither gets
-- anything on other modules' schemas from this file: a module grants app_role what it needs, and the
-- console never gets a clinical table (only the counts-only views a module chooses to publish).
GRANT USAGE ON SCHEMA tenancy TO app_role, console_role;

-- Tables the tenancy module creates later (clinics, plans, invoices) are the console's to manage.
-- The API role gets only what each table's migration grants it. Nobody gets TRUNCATE: it ignores
-- row-level security.
ALTER DEFAULT PRIVILEGES IN SCHEMA tenancy GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO console_role;
ALTER DEFAULT PRIVILEGES IN SCHEMA tenancy GRANT USAGE, SELECT ON SEQUENCES TO console_role;

-- The clinic of the current transaction. The request path sets it with
--   SELECT set_config('app.clinic_id', '<uuid>', true)
-- (true = for this transaction only), see internal/platform/tenant.
--
-- The NULLIF matters. After a transaction that used set_config(..., true) ends, Postgres leaves the
-- setting on that connection as an empty string rather than unset, and '' cannot be cast to uuid.
-- A policy that cast current_setting() directly would then raise an error on the next request
-- served by the same pooled connection, instead of returning no rows. With NULLIF a missing
-- context is NULL, NULL equals nothing, and the policy shows no rows and accepts no writes.
-- A value that is set but is not a uuid still raises an error: that fails closed, loudly.
-- +goose StatementBegin
CREATE FUNCTION tenancy.current_clinic() RETURNS uuid
    LANGUAGE sql STABLE PARALLEL SAFE
    AS $$ SELECT nullif(current_setting('app.clinic_id', true), '')::uuid $$;
-- +goose StatementEnd

COMMENT ON FUNCTION tenancy.current_clinic() IS
    'The clinic the current transaction belongs to (app.clinic_id), or NULL when none is set.';

-- Turns on forced row-level security for a table that holds one clinic's rows, with the one policy
-- every clinic table has: app_role sees and writes only rows whose clinic_id is the transaction's
-- clinic. FORCE makes the table's owner obey the policy too, so a connection made as the owner by
-- mistake still cannot read across clinics. Other roles have no policy and so see nothing.
--
-- It does not grant anything: the module's migration grants app_role exactly the privileges the
-- table needs (never TRUNCATE) and revokes UPDATE and DELETE on append-only tables.
--
-- It is safe to run twice. It refuses a table without a clinic_id uuid NOT NULL column.
-- +goose StatementBegin
CREATE FUNCTION tenancy.enable_clinic_rls(tbl regclass) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_attribute
         WHERE attrelid = tbl
           AND attname = 'clinic_id'
           AND atttypid = 'uuid'::regtype
           AND attnotnull
           AND NOT attisdropped
    ) THEN
        RAISE EXCEPTION '% needs a clinic_id column of type uuid NOT NULL before it can have clinic row-level security', tbl;
    END IF;

    EXECUTE format('ALTER TABLE %s ENABLE ROW LEVEL SECURITY', tbl);
    EXECUTE format('ALTER TABLE %s FORCE ROW LEVEL SECURITY', tbl);
    EXECUTE format('DROP POLICY IF EXISTS clinic_rows ON %s', tbl);
    EXECUTE format(
        'CREATE POLICY clinic_rows ON %s AS PERMISSIVE FOR ALL TO app_role '
        'USING (clinic_id = tenancy.current_clinic()) '
        'WITH CHECK (clinic_id = tenancy.current_clinic())', tbl);
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION tenancy.enable_clinic_rls(regclass) FROM PUBLIC;

COMMENT ON FUNCTION tenancy.enable_clinic_rls(regclass) IS
    'Enables and forces row-level security on a table with a clinic_id column and adds the clinic_rows policy for app_role.';
