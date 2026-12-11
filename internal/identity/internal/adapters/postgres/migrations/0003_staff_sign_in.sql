-- +goose Up
-- Identity S2: staff sign-in (design sections 5 and 6, ADR 0009).
--
-- What is added: the server-side staff session (the cookie's hash, the sign-in's time and whether it
-- used a second factor, the clinic the person chose), the sign-in in flight (state, nonce and PKCE
-- verifier of one browser's visit to Keycloak), the one door that lists a person's clinics before
-- any clinic is chosen, and the grants the sign-in, invitations and role changes need.
--
-- Roles and memberships stay in the tables S0 made. Keycloak says who the person is; these tables
-- say what they may do at each clinic (ID7).

-- ---------------------------------------------------------------------------------------------
-- The staff session. It belongs to the person and is found by the cookie's hash before any clinic
-- is known, so like staff_user it is a global table (internal/wiring/rls.go). It holds no clinic's
-- data: the clinic chosen is an id, and every request re-reads the person's membership there.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE identity.staff_session (
    id               uuid        PRIMARY KEY,
    token_hash       bytea       NOT NULL UNIQUE,   -- the cookie value is never stored
    user_id          uuid        NOT NULL REFERENCES identity.staff_user (id),
    active_clinic_id uuid,                          -- chosen by the person; NULL until they choose (ID8)
    created_at       timestamptz NOT NULL,
    last_seen_at     timestamptz NOT NULL,          -- only the person doing something moves it
    expires_at       timestamptz NOT NULL,          -- the absolute limit
    authenticated_at timestamptz NOT NULL,          -- Keycloak's auth_time: when they last proved who they are
    mfa              boolean     NOT NULL,          -- whether that sign-in used a second factor
    revoked_at       timestamptz,
    revoked_reason   text,

    CONSTRAINT staff_session_token   CHECK (octet_length(token_hash) = 32),
    CONSTRAINT staff_session_expiry  CHECK (expires_at > created_at),
    CONSTRAINT staff_session_seen    CHECK (last_seen_at >= created_at),
    CONSTRAINT staff_session_reason  CHECK ((revoked_at IS NULL) = (revoked_reason IS NULL)),
    CONSTRAINT staff_session_reasons CHECK (revoked_reason IS NULL OR revoked_reason IN
        ('SIGNED_OUT', 'ROLE_CHANGED', 'REMOVED', 'DEACTIVATED', 'REVOKED_BY_ADMIN', 'SIGNED_IN_ELSEWHERE_LIMIT'))
);
CREATE INDEX staff_session_user ON identity.staff_session (user_id) WHERE revoked_at IS NULL;

-- ---------------------------------------------------------------------------------------------
-- A sign-in in flight: one browser's visit to Keycloak, from the redirect to the callback. The
-- state is only stored as a hash and is also kept in a cookie, so a callback that did not start
-- here is refused. The verifier is what proves, at Keycloak, that the code came back to the browser
-- that asked; it lives ten minutes and is deleted when used.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE identity.staff_login (
    id            uuid        PRIMARY KEY,
    state_hash    bytea       NOT NULL UNIQUE,
    nonce         text        NOT NULL,
    code_verifier text        NOT NULL,
    return_to     text,
    invite_clinic uuid,                             -- set when the sign-in is to accept an invitation
    invitation_id uuid,
    created_at    timestamptz NOT NULL,
    expires_at    timestamptz NOT NULL,

    CONSTRAINT staff_login_state   CHECK (octet_length(state_hash) = 32),
    CONSTRAINT staff_login_expiry  CHECK (expires_at > created_at),
    CONSTRAINT staff_login_invite  CHECK ((invite_clinic IS NULL) = (invitation_id IS NULL))
);
CREATE INDEX staff_login_expiry_idx ON identity.staff_login (expires_at);

-- ---------------------------------------------------------------------------------------------
-- Membership lacks nothing, but the sign-in has to read it before a clinic is chosen, and the
-- standard policy hides every clinic's rows until one is. The way through is the same as the
-- registry's address lookup: one SECURITY DEFINER function, owned by a role that can read four
-- columns, that answers for one person and cannot list anyone else. The lint reviews it.
-- ---------------------------------------------------------------------------------------------
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'identity_directory') THEN
        CREATE ROLE identity_directory;
    END IF;
    ALTER ROLE identity_directory NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION;
END
$$;
-- +goose StatementEnd
GRANT USAGE ON SCHEMA identity TO identity_directory;
CREATE POLICY directory_read ON identity.membership FOR SELECT TO identity_directory USING (true);
GRANT SELECT (user_id, clinic_id, role, revoked_at) ON identity.membership TO identity_directory;

-- +goose StatementBegin
CREATE FUNCTION identity.clinics_of(p_user uuid)
    RETURNS TABLE (clinic_id uuid, role text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path = pg_catalog, pg_temp
    AS $$
        SELECT m.clinic_id, m.role
          FROM identity.membership m
         WHERE m.user_id = p_user AND m.revoked_at IS NULL
         ORDER BY m.clinic_id, m.role
    $$;
-- +goose StatementEnd
ALTER FUNCTION identity.clinics_of(uuid) OWNER TO identity_directory;
REVOKE ALL ON FUNCTION identity.clinics_of(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION identity.clinics_of(uuid) TO app_role;
COMMENT ON FUNCTION identity.clinics_of(uuid) IS
    'The clinics where this person holds a role, and the roles. The only way the API role sees a person''s memberships before a clinic is chosen.';

-- ---------------------------------------------------------------------------------------------
-- Privileges. The API role signs people in, accepts invitations and changes roles: exactly these
-- writes. Nothing is deleted from a clinic table (a membership is revoked, not removed).
-- The console role gets nothing here: the lint refuses any console privilege outside tenancy (ID15).
-- Tenancy's ProvisionClinic therefore runs on the pool the process gives Identity; until the
-- process roles of S6 exist that is the API role's.
-- ---------------------------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE ON identity.staff_user TO app_role;
GRANT INSERT, UPDATE ON identity.membership, identity.invitation TO app_role;
GRANT SELECT, INSERT, UPDATE ON identity.staff_session TO app_role;
GRANT SELECT, INSERT, DELETE ON identity.staff_login TO app_role;
