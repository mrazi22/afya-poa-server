-- +goose Up
-- Tenancy S1: the clinic registry, its slugs, the creation saga, the clinic keys and the outbox.
--
-- Where this differs from the design document (ADR 0008):
--   * The registry's key is called clinic_id, not id. A clinic is its own tenant, so naming the key
--     as every other clinic table does puts the registry under the same default-deny check, the
--     same policy and the same generated leak test, instead of an exception to all three.
--   * The API role sees only its own clinic's row. To find a clinic from the address in the link,
--     before there is any clinic context, it calls tenancy.resolve_slug: one narrow SECURITY
--     DEFINER function that answers the six public fields for one exact slug and cannot list.
--   * A slug cannot be changed, and a reserved word cannot be used, whoever writes the row.

CREATE TYPE tenancy.clinic_status AS ENUM
    ('PENDING_SETUP', 'ACTIVE', 'PAST_DUE', 'SUSPENDED', 'ARCHIVED', 'DELETED');

-- The role that owns tenancy.resolve_slug. It can read six columns of the registry and nothing
-- else, and it cannot log in.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tenancy_resolver') THEN
        CREATE ROLE tenancy_resolver;
    END IF;
    ALTER ROLE tenancy_resolver NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
END
$$;
-- +goose StatementEnd
GRANT USAGE ON SCHEMA tenancy TO tenancy_resolver;

-- ---------------------------------------------------------------------------------------------
-- The registry
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.clinic (
    clinic_id       uuid PRIMARY KEY,
    -- The public address, afyapoa.co.ke/c/{slug}. Never reused: a deleted clinic stays as a row.
    slug            text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9][a-z0-9-]{2,40}$'),
    kind            text NOT NULL CHECK (kind IN ('REAL', 'DEMO')),
    status          tenancy.clinic_status NOT NULL DEFAULT 'PENDING_SETUP',
    -- Why a clinic is suspended, and only then. It decides the mode, never what a patient reads.
    status_reason   text CHECK (status_reason IN ('NONPAYMENT', 'CLOSURE', 'CAUSE', 'INCIDENT')),
    -- A deleted clinic's names are blanked (Tenancy S7), so the checks stop at DELETED.
    legal_name      text NOT NULL CHECK (status = 'DELETED' OR (btrim(legal_name) <> '' AND length(legal_name) <= 200)),
    display_name    text NOT NULL CHECK (status = 'DELETED' OR (btrim(display_name) <> '' AND length(display_name) <= 100)),
    address         text CHECK (length(address) <= 500),
    -- The clinic's public phone, shown on closed pages and in messages that say "call the clinic".
    public_phone    text CHECK (public_phone ~ '^\+[1-9][0-9]{7,14}$'),
    contact_email   text CHECK (length(contact_email) <= 254),
    -- Who the owner's invitation goes to, kept only until Identity has sent it (the saga's identity
    -- step clears it), so a retry days later still knows whom to invite.
    owner_email     text CHECK (length(owner_email) <= 254),
    country         char(2) NOT NULL DEFAULT 'KE' CHECK (country ~ '^[A-Z]{2}$'),
    timezone        text NOT NULL DEFAULT 'Africa/Nairobi' CHECK (btrim(timezone) <> ''),
    facility_reg_no text CHECK (length(facility_reg_no) <= 100),
    tax_pin         text CHECK (length(tax_pin) <= 50),
    created_at      timestamptz NOT NULL DEFAULT now(),
    activated_at    timestamptz,
    suspended_at    timestamptz,
    archived_at     timestamptz,
    deleted_at      timestamptz,
    CONSTRAINT reason_only_when_suspended CHECK ((status = 'SUSPENDED') = (status_reason IS NOT NULL))
);

-- Words a clinic may not take as its address because the platform uses them.
CREATE TABLE tenancy.slug_reserved (
    slug   text PRIMARY KEY,
    reason text NOT NULL
);
INSERT INTO tenancy.slug_reserved (slug, reason) VALUES
    ('admin', 'the clinic admin area'), ('administrator', 'looks like an official page'),
    ('api', 'the API'), ('app', 'the web app'), ('assets', 'static files'),
    ('auth', 'sign-in'), ('billing', 'the platform''s own pages'), ('console', 'the platform console'),
    ('help', 'the platform''s own pages'), ('health', 'health checks'), ('healthz', 'health checks'),
    ('login', 'sign-in'), ('logout', 'sign-in'), ('mail', 'looks like an official page'),
    ('platform', 'the platform''s own pages'), ('privacy', 'the privacy page'),
    ('readyz', 'health checks'), ('register', 'sign-in'), ('root', 'looks like an official page'),
    ('signin', 'sign-in'), ('signup', 'sign-in'), ('static', 'static files'),
    ('status', 'the status page'), ('support', 'the platform''s own pages'),
    ('system', 'looks like an official page'), ('terms', 'the terms page'),
    ('www', 'the web address of the platform'), ('afya', 'the platform''s name'),
    ('afyapoa', 'the platform''s name'), ('afya-poa', 'the platform''s name');

-- The two rules about an address that a CHECK cannot say: not a reserved word, and never changed.
-- (Renaming a clinic's address, with a redirect from the old one, is a later step.)
-- +goose StatementBegin
CREATE FUNCTION tenancy.guard_slug() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.slug IS DISTINCT FROM OLD.slug THEN
        RAISE EXCEPTION 'the address of a clinic cannot be changed'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'clinic_slug_fixed';
    END IF;
    IF TG_OP = 'INSERT' AND EXISTS (SELECT 1 FROM tenancy.slug_reserved r WHERE r.slug = NEW.slug) THEN
        RAISE EXCEPTION 'the address "%" is reserved', NEW.slug
            USING ERRCODE = 'check_violation', CONSTRAINT = 'clinic_slug_reserved';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER clinic_slug_guard BEFORE INSERT OR UPDATE OF slug ON tenancy.clinic
    FOR EACH ROW EXECUTE FUNCTION tenancy.guard_slug();

-- ---------------------------------------------------------------------------------------------
-- What happened to each clinic's status. Append-only: nobody rewrites it, the console included.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.status_history (
    id          bigserial PRIMARY KEY,
    clinic_id   uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    from_status tenancy.clinic_status,
    to_status   tenancy.clinic_status NOT NULL,
    reason      text,
    actor       text NOT NULL CHECK (btrim(actor) <> ''),
    at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX status_history_clinic ON tenancy.status_history (clinic_id, id);

-- +goose StatementBegin
CREATE FUNCTION tenancy.refuse_rewrite() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION '% on % is not allowed: the table is append-only', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'insufficient_privilege';
END
$$;
-- +goose StatementEnd
CREATE TRIGGER status_history_append_only BEFORE UPDATE OR DELETE ON tenancy.status_history
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER status_history_no_truncate BEFORE TRUNCATE ON tenancy.status_history
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
REVOKE UPDATE, DELETE ON tenancy.status_history FROM console_role;

-- ---------------------------------------------------------------------------------------------
-- The creation saga: one row per step, so a failed step shows what failed and can be repeated.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.provision_step (
    clinic_id  uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    step       text NOT NULL CHECK (step ~ '^[a-z][a-z_]{1,30}$'),
    status     text NOT NULL CHECK (status IN ('PENDING', 'DONE', 'FAILED')),
    attempts   int NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error text CHECK (length(last_error) <= 500),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (clinic_id, step),
    -- A step that is done carries no error, so a console that lists failures never lists a success.
    CONSTRAINT done_has_no_error CHECK (status <> 'DONE' OR last_error IS NULL)
);

-- ---------------------------------------------------------------------------------------------
-- The clinic's keys. The key itself is only in the secrets store (Infisical); this table says which
-- versions exist and which one new data is sealed with.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.clinic_key (
    clinic_id    uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    version      int NOT NULL CHECK (version >= 1),
    status       text NOT NULL CHECK (status IN ('ACTIVE', 'ROTATED', 'DESTROYED')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    destroyed_at timestamptz,
    PRIMARY KEY (clinic_id, version),
    CONSTRAINT destroyed_when_destroyed CHECK ((status = 'DESTROYED') = (destroyed_at IS NOT NULL))
);
-- One version at a time is the one new data is sealed with.
CREATE UNIQUE INDEX clinic_key_one_active ON tenancy.clinic_key (clinic_id) WHERE status = 'ACTIVE';

-- ---------------------------------------------------------------------------------------------
-- The outbox: clinic.created and the events of the later steps. This is the text
-- platform/outbox.DDL produces for the schema "tenancy". Ids, types and times only (ADR 0003).
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.outbox (
    id              uuid PRIMARY KEY,     -- the event id; consumers deduplicate on it
    clinic_id       uuid NOT NULL,
    type            text NOT NULL,        -- for example clinic.created; also the routing key
    payload         jsonb NOT NULL,
    occurred_at     timestamptz NOT NULL,
    published_at    timestamptz,          -- set once the broker has confirmed it
    attempts        int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL, -- after a failed publish, not before this time
    last_error      text,
    dead_at         timestamptz           -- parked after too many failures; needs a person
);
CREATE INDEX outbox_pending ON tenancy.outbox (next_attempt_at, occurred_at)
    WHERE published_at IS NULL AND dead_at IS NULL;

-- ---------------------------------------------------------------------------------------------
-- Row-level security. Each table that holds a clinic's rows gets the standard policy for the API role
-- (its own clinic only) and one for the console, which manages every clinic's rows in this schema.
-- ---------------------------------------------------------------------------------------------
SELECT tenancy.enable_clinic_rls('tenancy.clinic');
SELECT tenancy.enable_clinic_rls('tenancy.status_history');
SELECT tenancy.enable_clinic_rls('tenancy.provision_step');
SELECT tenancy.enable_clinic_rls('tenancy.clinic_key');

CREATE POLICY console_all ON tenancy.clinic TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.status_history TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.provision_step TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.clinic_key TO console_role USING (true) WITH CHECK (true);

-- The one extra door: the owner of tenancy.resolve_slug reads the public columns of any row.
CREATE POLICY resolver_read ON tenancy.clinic FOR SELECT TO tenancy_resolver USING (true);
GRANT SELECT (clinic_id, slug, kind, status, display_name, public_phone) ON tenancy.clinic TO tenancy_resolver;

-- ---------------------------------------------------------------------------------------------
-- Privileges. The API role reads its own clinic's rows (the policy limits it to its own) and
-- changes nothing: clinics are created and changed by the console. It may read the history and the
-- steps of its own clinic because the clinic's admin will be shown them, and the generated leak test
-- needs to read every clinic table. The console has the schema's default privileges (set in 0001),
-- less what an append-only table takes away above.
-- ---------------------------------------------------------------------------------------------
-- Not the owner's address: it is for the saga and is cleared once the invitation is sent.
GRANT SELECT (clinic_id, slug, kind, status, status_reason, legal_name, display_name, address, public_phone,
              contact_email, country, timezone, facility_reg_no, tax_pin, created_at, activated_at,
              suspended_at, archived_at, deleted_at)
    ON tenancy.clinic TO app_role;
GRANT SELECT ON tenancy.clinic_key, tenancy.status_history, tenancy.provision_step TO app_role;

-- ---------------------------------------------------------------------------------------------
-- Finding a clinic from the address in its link. There is no clinic context yet at that point, so
-- the API role cannot read the registry itself. This function answers for one exact slug with the
-- fields the public entry page shows anyway; it cannot list clinics. The lint
-- (internal/platform/rls) fails the build for any SECURITY DEFINER function that is not on the
-- reviewed list, has no fixed search_path, or can be run by PUBLIC.
-- ---------------------------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION tenancy.resolve_slug(p_slug text)
    RETURNS TABLE (clinic_id uuid, kind text, status tenancy.clinic_status, display_name text, public_phone text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
    AS $$
        SELECT c.clinic_id, c.kind, c.status, c.display_name, c.public_phone
          FROM tenancy.clinic c
         WHERE c.slug = p_slug
    $$;
-- +goose StatementEnd
ALTER FUNCTION tenancy.resolve_slug(text) OWNER TO tenancy_resolver;
REVOKE ALL ON FUNCTION tenancy.resolve_slug(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tenancy.resolve_slug(text) TO app_role, console_role;

COMMENT ON FUNCTION tenancy.resolve_slug(text) IS
    'The public fields of the clinic with exactly this slug (no row if none). The only way the API role sees a clinic it has no context for.';
