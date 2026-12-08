-- +goose Up
-- Audit S0: the append-only trail of who did what, when and why (design sections 5 and 6, ADR 0005).
--
-- What is here: the entry table, partitioned by month; the trigger that stamps each row with a hash
-- of its contents; the rule that nobody may change or remove a row; the partition helper; and the
-- grants that let the API role add and read entries and nothing else.
--
-- What is not here yet: the sealer that chains the hashes (S2), the roles it and retention use
-- (S2, S6), the checkpoint, statement and anomaly tables, and any way for the console to write
-- platform-wide entries. Each arrives with the step that needs it.

-- One sequence for the whole trail. Ids rise in the order entries are written; the sealer relies on
-- that to find the rows it has not sealed yet.
CREATE SEQUENCE audit.entry_id_seq AS bigint;

-- The entry. It holds ids, codes and times, never a name, a phone number or clinical text. The
-- network address and the device string are stored only as keyed hashes. The reason is the one field
-- of free text, and the catalogue (Go) allows it only on actions that need one.
--
-- clinic_id is never NULL. Entries that belong to the platform and not to a clinic (the operator's
-- own actions) use the nil uuid 00000000-0000-0000-0000-000000000000 as the id of the platform's
-- chain. The API role works in a real clinic only (tenant.With refuses the nil id), so under the
-- row-level security below it can neither read nor write those rows; the console process will, in
-- a later step, through its own function.
CREATE TABLE audit.entry (
    id           bigint      NOT NULL DEFAULT nextval('audit.entry_id_seq'),
    at           timestamptz NOT NULL DEFAULT clock_timestamp(),
    clinic_id    uuid        NOT NULL,
    category     text        NOT NULL,
    action       text        NOT NULL,      -- a key from the catalogue, e.g. records.patient_page.opened
    outcome      text        NOT NULL,
    actor_kind   text        NOT NULL,
    actor_id     uuid,
    actor_role   text,
    grant_id     uuid,                      -- the support grant, for a platform operator inside a clinic
    subject_kind text,
    subject_id   uuid,                      -- ids only, never names
    request_id   uuid,
    session_id   uuid,
    ip_hash      bytea,
    ua_hash      bytea,
    reason       text,
    sections     text[],
    retention    text        NOT NULL,
    row_hash     bytea       NOT NULL,      -- set by the trigger below, whatever the insert says

    PRIMARY KEY (id, at),

    CONSTRAINT entry_category   CHECK (category IN ('ACCESS', 'CHANGE', 'PRIVACY', 'ADMIN', 'SECURITY', 'PLATFORM')),
    CONSTRAINT entry_action     CHECK (action ~ '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$' AND length(action) <= 64),
    CONSTRAINT entry_outcome    CHECK (outcome IN ('ALLOWED', 'DENIED')),
    CONSTRAINT entry_actor_kind CHECK (actor_kind IN ('STAFF', 'PATIENT', 'PLATFORM', 'SUPPORT', 'SYSTEM')),
    CONSTRAINT entry_actor      CHECK (actor_kind = 'SYSTEM' OR actor_id IS NOT NULL),
    CONSTRAINT entry_grant      CHECK ((actor_kind = 'SUPPORT') = (grant_id IS NOT NULL)),
    CONSTRAINT entry_subject    CHECK ((subject_kind IS NULL) = (subject_id IS NULL)),
    CONSTRAINT entry_hashes     CHECK ((ip_hash IS NULL OR octet_length(ip_hash) = 32)
                                   AND (ua_hash IS NULL OR octet_length(ua_hash) = 32)
                                   AND octet_length(row_hash) = 32),
    CONSTRAINT entry_reason     CHECK (reason IS NULL OR (reason <> '' AND char_length(reason) <= 200)),
    CONSTRAINT entry_sections   CHECK (sections IS NULL OR cardinality(sections) BETWEEN 1 AND 20),
    -- The retention class follows the category, the same table the catalogue enforces in Go.
    CONSTRAINT entry_retention  CHECK (
        (category IN ('ACCESS', 'PRIVACY') AND retention = 'CLINICAL')
     OR (category IN ('CHANGE', 'ADMIN')   AND retention IN ('CLINICAL', 'FINANCIAL'))
     OR (category = 'SECURITY'             AND retention = 'SECURITY')
     OR (category = 'PLATFORM'             AND retention = 'FINANCIAL'))
) PARTITION BY RANGE (at);

CREATE INDEX entry_clinic_time ON audit.entry (clinic_id, at DESC);
CREATE INDEX entry_subject     ON audit.entry (clinic_id, subject_kind, subject_id, at DESC);
CREATE INDEX entry_actor       ON audit.entry (clinic_id, actor_id, at DESC);

COMMENT ON TABLE audit.entry IS
    'The append-only audit trail, one row per recorded action, partitioned by month on at. Written only through the audit module.';
COMMENT ON COLUMN audit.entry.clinic_id IS
    'The clinic the entry belongs to; the nil uuid is the platform''s own chain.';

-- The hash of one entry. It covers every stored column, in a fixed order and a fixed encoding, and
-- starts with a version tag so a later encoding can be told apart from this one. Each value goes
-- through quote_nullable, which gives NULL as the word NULL and anything else as a quoted string
-- with its quotes doubled: every value is self-delimiting, so no choice of values can make two
-- different entries produce the same text to hash. The time is written in UTC to the microsecond.
--
-- Changing this function changes what every stored hash is checked against. Add a new version
-- (hash_row_v2 and a new tag) instead of editing it; the golden test in internal/wiring pins it.
-- +goose StatementBegin
CREATE FUNCTION audit.hash_row(
    p_id bigint, p_at timestamptz, p_clinic_id uuid, p_category text, p_action text, p_outcome text,
    p_actor_kind text, p_actor_id uuid, p_actor_role text, p_grant_id uuid,
    p_subject_kind text, p_subject_id uuid, p_request_id uuid, p_session_id uuid,
    p_ip_hash bytea, p_ua_hash bytea, p_reason text, p_sections text[], p_retention text
) RETURNS bytea
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    SET search_path = pg_catalog
    AS $$
    SELECT sha256(convert_to(concat_ws('|',
        'v1',
        quote_nullable(p_id::text),
        quote_nullable(to_char(p_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US')),
        quote_nullable(p_clinic_id::text),
        quote_nullable(p_category),
        quote_nullable(p_action),
        quote_nullable(p_outcome),
        quote_nullable(p_actor_kind),
        quote_nullable(p_actor_id::text),
        quote_nullable(p_actor_role),
        quote_nullable(p_grant_id::text),
        quote_nullable(p_subject_kind),
        quote_nullable(p_subject_id::text),
        quote_nullable(p_request_id::text),
        quote_nullable(p_session_id::text),
        quote_nullable(encode(p_ip_hash, 'hex')),
        quote_nullable(encode(p_ua_hash, 'hex')),
        quote_nullable(p_reason),
        quote_nullable(p_sections::text),
        quote_nullable(p_retention)
    ), 'UTF8'))
$$;
-- +goose StatementEnd

-- Stamps the hash on the way in. Whatever the insert supplied for row_hash is replaced, so a writer
-- cannot choose it (the API role has no right to name the column at all).
-- +goose StatementBegin
CREATE FUNCTION audit.set_hash() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog
    AS $$
BEGIN
    NEW.row_hash := audit.hash_row(
        NEW.id, NEW.at, NEW.clinic_id, NEW.category, NEW.action, NEW.outcome,
        NEW.actor_kind, NEW.actor_id, NEW.actor_role, NEW.grant_id,
        NEW.subject_kind, NEW.subject_id, NEW.request_id, NEW.session_id,
        NEW.ip_hash, NEW.ua_hash, NEW.reason, NEW.sections, NEW.retention);
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER entry_hash BEFORE INSERT ON audit.entry
    FOR EACH ROW EXECUTE FUNCTION audit.set_hash();

-- Defence in depth for "append-only". The privileges below are the real rule: no application role
-- may update, delete or truncate. This trigger also stops the table's owner, so a slip in a
-- migration or a session opened as the owner fails loudly instead of rewriting history. A superuser
-- can still switch triggers off (SET session_replication_role = replica), which is why the sealer,
-- the off-server checkpoints and the monthly statements exist: they make that visible.
-- Removing an expired month is DROP of its partition, which fires no row trigger.
-- +goose StatementBegin
CREATE FUNCTION audit.refuse_rewrite() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog
    AS $$
BEGIN
    RAISE EXCEPTION 'audit.entry is append-only: % is not allowed', tg_op
        USING ERRCODE = 'restrict_violation';
END
$$;
-- +goose StatementEnd

CREATE TRIGGER entry_append_only BEFORE UPDATE OR DELETE ON audit.entry
    FOR EACH ROW EXECUTE FUNCTION audit.refuse_rewrite();
CREATE TRIGGER entry_no_truncate BEFORE TRUNCATE ON audit.entry
    FOR EACH STATEMENT EXECUTE FUNCTION audit.refuse_rewrite();

-- Makes the monthly partitions: this month and the next months_ahead, named entry_YYYYMM, with
-- bounds at midnight UTC on the first of the month. It is safe to run again and returns how many it
-- made. Inserts for a month with no partition land in entry_default instead of failing; rows left
-- there stop a partition for their month being created, so the retention step (S6) watches it.
--
-- Postgres copies the row triggers of the parent to each partition but not the statement-level
-- TRUNCATE trigger, so each new partition gets its own: TRUNCATE on a partition would otherwise be
-- the one way for the owner to empty a month.
-- +goose StatementBegin
CREATE FUNCTION audit.create_partitions(months_ahead integer) RETURNS integer
    LANGUAGE plpgsql
    SET search_path = pg_catalog
    AS $$
DECLARE
    first_month timestamp := date_trunc('month', now() AT TIME ZONE 'UTC');
    month_start timestamp;
    part        text;
    made        integer := 0;
BEGIN
    IF months_ahead IS NULL OR months_ahead < 0 OR months_ahead > 36 THEN
        RAISE EXCEPTION 'months_ahead must be between 0 and 36, got %', months_ahead;
    END IF;
    FOR i IN 0..months_ahead LOOP
        month_start := first_month + make_interval(months => i);
        part := 'entry_' || to_char(month_start, 'YYYYMM');
        IF to_regclass(format('audit.%I', part)) IS NULL THEN
            EXECUTE format(
                'CREATE TABLE audit.%I PARTITION OF audit.entry FOR VALUES FROM (%L) TO (%L)',
                part,
                month_start AT TIME ZONE 'UTC',
                (month_start + make_interval(months => 1)) AT TIME ZONE 'UTC');
            EXECUTE format(
                'CREATE TRIGGER entry_no_truncate BEFORE TRUNCATE ON audit.%I '
                'FOR EACH STATEMENT EXECUTE FUNCTION audit.refuse_rewrite()', part);
            made := made + 1;
        END IF;
    END LOOP;
    RETURN made;
END
$$;
-- +goose StatementEnd

CREATE TABLE audit.entry_default PARTITION OF audit.entry DEFAULT;
CREATE TRIGGER entry_no_truncate BEFORE TRUNCATE ON audit.entry_default
    FOR EACH STATEMENT EXECUTE FUNCTION audit.refuse_rewrite();
COMMENT ON TABLE audit.entry_default IS
    'Catches entries whose month has no partition. Anything here is a sign the partition job is behind.';

-- A year of runway from the day the migration runs. The job that keeps this up (S6) comes later.
SELECT audit.create_partitions(11);

-- Who may do what.
--
-- Nobody gets UPDATE, DELETE or TRUNCATE on the trail. The API role may read entries (the row-level
-- security below shows it only its own clinic's) and insert them, naming every column except the
-- ones the database fills in: id, at and row_hash. It cannot back-date an entry or choose a hash.
-- It touches the parent table only; the partitions are the database's business, and the lint
-- (internal/platform/rls) fails if any role is granted a right on one.
REVOKE ALL ON audit.entry FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION audit.hash_row, audit.set_hash, audit.refuse_rewrite, audit.create_partitions FROM PUBLIC;

GRANT USAGE ON SCHEMA audit TO app_role;
GRANT SELECT ON audit.entry TO app_role;
GRANT INSERT (clinic_id, category, action, outcome, actor_kind, actor_id, actor_role, grant_id,
              subject_kind, subject_id, request_id, session_id, ip_hash, ua_hash, reason, sections, retention)
    ON audit.entry TO app_role;
GRANT USAGE ON SEQUENCE audit.entry_id_seq TO app_role;
GRANT EXECUTE ON FUNCTION audit.hash_row TO app_role;

-- One clinic's entries are invisible to every other clinic, like any clinic table.
SELECT tenancy.enable_clinic_rls('audit.entry');
