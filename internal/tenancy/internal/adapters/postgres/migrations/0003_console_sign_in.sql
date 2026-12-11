-- +goose Up
-- Tenancy S2: who may use the console, and the console's sessions.
--
-- The platform operator signs in to the console through Keycloak (a separate realm from the clinics',
-- with a second factor). The people allowed in are listed here: Keycloak says who someone is, this
-- table says whether they may operate the platform (the same rule as Identity's memberships, ID7).
-- Sessions are server-side, like staff sessions, but live here and not in Identity because the console
-- role may not touch Identity's tables (ID15).
--
-- None of these tables holds a clinic's row, so they are on the reviewed global list
-- (internal/wiring/rls.go). The API role gets nothing: it has no business with the console. The
-- console role has the schema's default rights (select, insert, update, delete), no truncate.

CREATE TABLE tenancy.operator (
    operator_id   uuid PRIMARY KEY,
    -- The "sub" claim of the operator's Keycloak account: the one thing that identifies them there.
    subject       text NOT NULL UNIQUE CHECK (btrim(subject) <> '' AND length(subject) <= 255),
    display_name  text NOT NULL CHECK (btrim(display_name) <> '' AND length(display_name) <= 120),
    status        text NOT NULL CHECK (status IN ('ACTIVE', 'DISABLED')),
    created_at    timestamptz NOT NULL,
    last_login_at timestamptz
);

-- A console session: an opaque cookie whose keyed hash is the only thing stored. auth_time is when the
-- operator last gave a second factor at Keycloak; it is what the 15-minute window for sensitive
-- actions counts from. A session is revoked, never deleted.
CREATE TABLE tenancy.console_session (
    session_id   uuid PRIMARY KEY,
    operator_id  uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    token_hash   bytea NOT NULL UNIQUE CHECK (length(token_hash) = 32),
    auth_time    timestamptz NOT NULL,
    created_at   timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz,
    CHECK (expires_at > created_at)
);
CREATE INDEX console_session_operator ON tenancy.console_session (operator_id) WHERE revoked_at IS NULL;

-- A sign-in in flight: the state's hash, the nonce and the PKCE verifier, for ten minutes. Taken (and
-- deleted) when the browser comes back.
CREATE TABLE tenancy.console_login (
    state_hash bytea PRIMARY KEY CHECK (length(state_hash) = 32),
    nonce      text NOT NULL,
    verifier   text NOT NULL,
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL
);

-- +goose Down
DROP TABLE tenancy.console_login;
DROP TABLE tenancy.console_session;
DROP TABLE tenancy.operator;
