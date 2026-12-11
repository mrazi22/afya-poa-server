-- +goose Up
-- Tenancy S2: the platform operator's own entries (the console's actions) are written to the trail.
--
-- The trail is one table with a clinic_id. The operator's actions belong to no clinic, so they use the
-- nil uuid, the id of the platform's own chain (see 0001). Neither role the applications use may write
-- there: app_role works inside a real clinic only, and console_role has no right on the audit schema.
--
-- The console gets one door instead: audit.record_platform(...), a SECURITY DEFINER function owned by
-- the NOLOGIN role audit_platform. That role may insert rows of the platform's chain and no other, and
-- the function fixes everything the caller must not choose: the clinic (nil), the actor's kind
-- (PLATFORM) and the category (PLATFORM or SECURITY). It cannot read the trail, and it cannot be used
-- to write into a clinic's chain, whatever arguments it is given.

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'audit_platform') THEN
        CREATE ROLE audit_platform;
    END IF;
    ALTER ROLE audit_platform NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
END
$$;
-- +goose StatementEnd

GRANT USAGE ON SCHEMA audit TO audit_platform;
GRANT INSERT (clinic_id, category, action, outcome, actor_kind, actor_id, actor_role, grant_id,
              subject_kind, subject_id, request_id, session_id, ip_hash, ua_hash, reason, sections, retention)
    ON audit.entry TO audit_platform;
GRANT USAGE ON SEQUENCE audit.entry_id_seq TO audit_platform;
GRANT EXECUTE ON FUNCTION audit.hash_row TO audit_platform;

-- The one policy that lets audit_platform write: rows of the platform's chain, nothing else.
CREATE POLICY platform_chain ON audit.entry AS PERMISSIVE FOR INSERT TO audit_platform
    WITH CHECK (clinic_id = '00000000-0000-0000-0000-000000000000'::uuid);

-- +goose StatementBegin
CREATE FUNCTION audit.record_platform(
    p_category text, p_action text, p_outcome text, p_actor_id uuid, p_actor_role text,
    p_subject_kind text, p_subject_id uuid, p_request_id uuid, p_session_id uuid,
    p_ip_hash bytea, p_ua_hash bytea, p_reason text, p_retention text
) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
    AS $$
BEGIN
    IF p_category NOT IN ('PLATFORM', 'SECURITY') THEN
        RAISE EXCEPTION 'audit.record_platform writes PLATFORM and SECURITY entries only, not %', p_category
            USING ERRCODE = 'check_violation';
    END IF;
    IF p_actor_id IS NULL THEN
        RAISE EXCEPTION 'audit.record_platform needs the operator''s id'
            USING ERRCODE = 'check_violation';
    END IF;
    INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, actor_role,
                             subject_kind, subject_id, request_id, session_id, ip_hash, ua_hash, reason, retention)
    VALUES ('00000000-0000-0000-0000-000000000000'::uuid, p_category, p_action, p_outcome, 'PLATFORM', p_actor_id,
            p_actor_role, p_subject_kind, p_subject_id, p_request_id, p_session_id, p_ip_hash, p_ua_hash,
            p_reason, p_retention);
END
$$;
-- +goose StatementEnd

ALTER FUNCTION audit.record_platform(text, text, text, uuid, text, text, uuid, uuid, uuid, bytea, bytea, text, text)
    OWNER TO audit_platform;
REVOKE ALL ON FUNCTION audit.record_platform(text, text, text, uuid, text, text, uuid, uuid, uuid, bytea, bytea, text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION audit.record_platform(text, text, text, uuid, text, text, uuid, uuid, uuid, bytea, bytea, text, text)
    TO console_role;
GRANT USAGE ON SCHEMA audit TO console_role;
COMMENT ON FUNCTION audit.record_platform(text, text, text, uuid, text, text, uuid, uuid, uuid, bytea, bytea, text, text) IS
    'The console''s way to write an entry in the platform''s own chain. It cannot read the trail or write a clinic''s entry.';

-- +goose Down
DROP FUNCTION audit.record_platform(text, text, text, uuid, text, text, uuid, uuid, uuid, bytea, bytea, text, text);
DROP POLICY platform_chain ON audit.entry;
