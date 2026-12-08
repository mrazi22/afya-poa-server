-- Local development logins for the two database roles, made by `task db:logins` after `task migrate`
-- (the roles app_role and console_role come from the tenancy migration).
--
-- The API connects as afya_app, a plain member of app_role: not a superuser, not the table owner, no
-- BYPASSRLS, so row-level security applies to it. The console connects as afya_console. The
-- passwords are throwaway development values. Production logins are created on the server with
-- strong passwords from Infisical, never from this file.
--
-- Running it again is harmless.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'afya_app') THEN
        CREATE ROLE afya_app LOGIN PASSWORD 'afya_dev_app' IN ROLE app_role;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'afya_console') THEN
        CREATE ROLE afya_console LOGIN PASSWORD 'afya_dev_console' IN ROLE console_role;
    END IF;
    ALTER ROLE afya_app     NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    ALTER ROLE afya_console NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
END
$$;
