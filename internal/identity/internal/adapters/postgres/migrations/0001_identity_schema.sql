-- +goose Up
-- Identity S0: the schema of who may sign in and what they may do (design section 5, ADR 0006).
--
-- What is here: every table of the design that holds a person, a session, a code, a role or a
-- grant, with the checks that keep the invariants true even if a use case forgets one; forced
-- row-level security on the tables that hold a clinic's rows; and the one table the rate limiter
-- writes.
--
-- What is not here yet: the privileges to write the other tables (each step that writes a table
-- grants itself exactly what it needs), the inbox table (nothing consumes an event yet), the
-- functions the staff sign-in will need to find a person's memberships before a clinic is chosen
-- (S2), the process roles (S6) and the jobs that expire and prune. Codes and tokens are only ever
-- stored as keyed hashes (platform/crypto); the 32-byte checks below hold the code to that.
--
-- The coded columns are text with CHECKs rather than enums, as in the audit schema: adding a role
-- or a status is then one migration line, not a change of type.

-- ---------------------------------------------------------------------------------------------
-- Staff. A person who works at one or several clinics. The row belongs to the person, not to a
-- clinic, so it is on the reviewed list of global tables (internal/wiring/rls.go); what the person
-- may do at each clinic is in identity.membership.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE identity.staff_user (
    id            uuid        PRIMARY KEY,
    keycloak_sub  text        NOT NULL UNIQUE,
    email_hash    bytea       NOT NULL,                -- keyed hash, for lookup
    email_enc     bytea       NOT NULL,                -- the address itself, encrypted
    display_name  text        NOT NULL,
    status        text        NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    last_login_at timestamptz,

    CONSTRAINT staff_user_status     CHECK (status IN ('INVITED', 'ACTIVE', 'DEACTIVATED')),
    CONSTRAINT staff_user_email_hash CHECK (octet_length(email_hash) = 32),
    CONSTRAINT staff_user_name       CHECK (display_name <> '')
);
CREATE INDEX staff_user_email ON identity.staff_user (email_hash);

-- The authority for roles at each clinic (ID7). Roles are additive: a solo doctor holds OWNER,
-- ADMIN and DOCTOR at their own clinic (ID11). Keycloak says who the person is; this says what
-- they may do.
CREATE TABLE identity.membership (
    user_id              uuid        NOT NULL REFERENCES identity.staff_user (id),
    clinic_id            uuid        NOT NULL,
    role                 text        NOT NULL,
    clinical_access      boolean     NOT NULL DEFAULT false,   -- nurses: the clinic switched clinical content on (ID10)
    clinic_wide_clinical boolean     NOT NULL DEFAULT false,   -- doctors: earlier reports at the clinic (RR9)
    granted_by           uuid,
    granted_at           timestamptz NOT NULL DEFAULT now(),
    revoked_at           timestamptz,

    PRIMARY KEY (user_id, clinic_id, role),
    CONSTRAINT membership_role CHECK (role IN ('OWNER', 'ADMIN', 'DOCTOR', 'NURSE', 'RECEPTION')),
    -- Admins, owners and reception never obtain clinical content, and a switch belongs to one role.
    -- These two lines make that true in the database, whatever the application does.
    CONSTRAINT membership_clinical_access_nurse  CHECK (NOT clinical_access OR role = 'NURSE'),
    CONSTRAINT membership_clinic_wide_doctor     CHECK (NOT clinic_wide_clinical OR role = 'DOCTOR')
);
CREATE INDEX membership_clinic ON identity.membership (clinic_id, role) WHERE revoked_at IS NULL;
SELECT tenancy.enable_clinic_rls('identity.membership');

-- An invitation to join a clinic. The token is single use and only its hash is stored.
CREATE TABLE identity.invitation (
    id          uuid        PRIMARY KEY,
    clinic_id   uuid        NOT NULL,
    email_hash  bytea       NOT NULL,
    email_enc   bytea       NOT NULL,
    role        text        NOT NULL,
    token_hash  bytea       NOT NULL UNIQUE,
    invited_by  uuid        NOT NULL,
    expires_at  timestamptz NOT NULL,
    accepted_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT invitation_role       CHECK (role IN ('OWNER', 'ADMIN', 'DOCTOR', 'NURSE', 'RECEPTION')),
    CONSTRAINT invitation_hashes     CHECK (octet_length(token_hash) = 32 AND octet_length(email_hash) = 32),
    CONSTRAINT invitation_lifetime   CHECK (expires_at > created_at)
);
CREATE INDEX invitation_clinic ON identity.invitation (clinic_id, created_at DESC);
SELECT tenancy.enable_clinic_rls('identity.invitation');

-- A doctor's professional standing. Like the staff row it belongs to the person (a doctor may work
-- at several clinics), so it is a global table.
CREATE TABLE identity.doctor_registration (
    user_id             uuid PRIMARY KEY REFERENCES identity.staff_user (id),
    kmpdc_number        text NOT NULL UNIQUE,
    licence_expiry      date NOT NULL,
    virtual_provider_no text,
    status              text NOT NULL DEFAULT 'PENDING',
    evidence_object_key text,                          -- the uploaded licence copy, encrypted
    verified_by         text,
    verified_at         timestamptz,
    last_checked_at     timestamptz,
    next_check_at       date,
    rejection_reason    text,

    CONSTRAINT doctor_registration_status CHECK (status IN ('PENDING', 'VERIFIED', 'REJECTED', 'SUSPENDED', 'EXPIRED')),
    -- Only a registration somebody checked can be VERIFIED.
    CONSTRAINT doctor_registration_verified CHECK (status <> 'VERIFIED' OR (verified_by IS NOT NULL AND verified_at IS NOT NULL))
);

-- A doctor's Google link. The tokens live in Infisical; only where they live is stored here.
CREATE TABLE identity.connected_account (
    user_id      uuid        NOT NULL REFERENCES identity.staff_user (id),
    provider     text        NOT NULL,
    scopes       text[]      NOT NULL,
    status       text        NOT NULL,
    secret_path  text        NOT NULL,
    connected_at timestamptz NOT NULL DEFAULT now(),
    last_ok_at   timestamptz,

    PRIMARY KEY (user_id, provider),
    CONSTRAINT connected_account_provider CHECK (provider IN ('GOOGLE')),
    CONSTRAINT connected_account_status   CHECK (status IN ('CONNECTED', 'EXPIRED', 'REVOKED'))
);

-- ---------------------------------------------------------------------------------------------
-- Patients. Patients are not Keycloak users (ID1): a phone code opens a session, and the session
-- is bound to one patient only after the date of birth matches.
-- ---------------------------------------------------------------------------------------------

-- A phone code that has been sent: 6 digits, 10 minutes, single use, 5 tries (ID2).
CREATE TABLE identity.otp_challenge (
    id           uuid        PRIMARY KEY,
    clinic_id    uuid        NOT NULL,
    phone_hash   bytea       NOT NULL,
    phone_enc    bytea       NOT NULL,                -- where the code went: +2547... or an email address
    code_hash    bytea       NOT NULL,                -- keyed hash, never the code
    channel      text        NOT NULL DEFAULT 'SMS',
    purpose      text        NOT NULL DEFAULT 'LOGIN',
    attempts     smallint    NOT NULL DEFAULT 0,
    max_attempts smallint    NOT NULL DEFAULT 5,
    expires_at   timestamptz NOT NULL,
    consumed_at  timestamptz,
    ip_hash      bytea,
    risk         text        NOT NULL DEFAULT 'LOW',
    created_at   timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT otp_channel  CHECK (channel IN ('SMS', 'EMAIL')),
    CONSTRAINT otp_purpose  CHECK (purpose IN ('LOGIN', 'REBIND')),
    CONSTRAINT otp_hashes   CHECK (octet_length(phone_hash) = 32 AND octet_length(code_hash) = 32
                                   AND (ip_hash IS NULL OR octet_length(ip_hash) = 32)),
    CONSTRAINT otp_tries    CHECK (attempts >= 0 AND max_attempts BETWEEN 1 AND 5 AND attempts <= max_attempts),
    -- A code lives 10 minutes (ID2); the use case sets that. The database only stops a code meant for
    -- hours or days, and allows 15 minutes so a few seconds between the server's clock and Postgres'
    -- (created_at is the database's now()) can never make a good code fail.
    CONSTRAINT otp_lifetime CHECK (expires_at > created_at AND expires_at <= created_at + interval '15 minutes')
);
CREATE INDEX otp_recent ON identity.otp_challenge (phone_hash, created_at DESC);
SELECT tenancy.enable_clinic_rls('identity.otp_challenge');

-- Proof that a phone and a person are present. The cookie value is never stored, only its hash.
CREATE TABLE identity.patient_session (
    id           uuid        PRIMARY KEY,
    clinic_id    uuid        NOT NULL,
    token_hash   bytea       NOT NULL UNIQUE,
    state        text        NOT NULL,
    phone_hash   bytea       NOT NULL,
    phone_enc    bytea       NOT NULL,
    patient_id   uuid,                                 -- a patient of the Intake module; no foreign key across modules
    via_link_id  uuid,                                 -- the Messaging link used to arrive, if any
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,                 -- the absolute limit (2 hours, ID4)
    ended_at     timestamptz,
    end_reason   text,
    ua_hash      bytea,
    ip_hash      bytea,

    CONSTRAINT session_state  CHECK (state IN ('PHONE_VERIFIED', 'BOUND', 'ENDED')),
    CONSTRAINT session_hashes CHECK (octet_length(token_hash) = 32 AND octet_length(phone_hash) = 32
                                     AND (ua_hash IS NULL OR octet_length(ua_hash) = 32)
                                     AND (ip_hash IS NULL OR octet_length(ip_hash) = 32)),
    -- A phone-verified session has no patient and so can read no record; a bound one always has one.
    CONSTRAINT session_unbound CHECK (state <> 'PHONE_VERIFIED' OR patient_id IS NULL),
    CONSTRAINT session_bound   CHECK (state <> 'BOUND' OR patient_id IS NOT NULL),
    CONSTRAINT session_ended   CHECK ((state = 'ENDED') = (ended_at IS NOT NULL)),
    CONSTRAINT session_lifetime CHECK (expires_at > created_at)
);
CREATE INDEX session_patient ON identity.patient_session (patient_id) WHERE state <> 'ENDED';
SELECT tenancy.enable_clinic_rls('identity.patient_session');

-- ---------------------------------------------------------------------------------------------
-- Support access (ID14): a time-boxed door into one clinic, opened by the clinic and visible to it.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE identity.support_grant (
    id           uuid        PRIMARY KEY,
    clinic_id    uuid        NOT NULL,
    support_user text        NOT NULL,
    scope        text        NOT NULL,
    reason       text        NOT NULL,
    requested_by uuid,
    approved_by  uuid        NOT NULL,
    starts_at    timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz,

    CONSTRAINT grant_scope    CHECK (scope IN ('METADATA', 'CLINICAL')),
    CONSTRAINT grant_reason   CHECK (reason <> '' AND char_length(reason) <= 200),
    -- Never longer than four hours, and never empty or backwards.
    CONSTRAINT grant_lifetime CHECK (expires_at > starts_at AND expires_at <= starts_at + interval '4 hours')
);
CREATE INDEX support_grant_clinic ON identity.support_grant (clinic_id, starts_at DESC);
SELECT tenancy.enable_clinic_rls('identity.support_grant');

-- ---------------------------------------------------------------------------------------------
-- Rate limits. One row per allowed attempt, keyed by a keyed hash of the phone, the address or the
-- clinic; the limiter counts the rows inside a window. A row holds no personal data and belongs to
-- no clinic (an address or a phone number is limited across clinics: that is the point), so the
-- table is on the global list. A daily job prunes it; the pruning is in a later step.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE identity.rate_event (
    scope    text        NOT NULL,
    key_hash bytea       NOT NULL,
    at       timestamptz NOT NULL,

    CONSTRAINT rate_scope CHECK (scope IN ('otp_phone', 'otp_ip', 'otp_clinic', 'dob_phone', 'login_ip')),
    CONSTRAINT rate_key   CHECK (octet_length(key_hash) = 32)
);
CREATE INDEX rate_lookup ON identity.rate_event (scope, key_hash, at DESC);
CREATE INDEX rate_prune  ON identity.rate_event (at);

-- ---------------------------------------------------------------------------------------------
-- Privileges. The API role may read the clinic tables (row-level security keeps it to its own
-- clinic) and use the rate counters. It writes nothing else yet: each step grants itself what it
-- needs when it first writes a table.
-- ---------------------------------------------------------------------------------------------
GRANT USAGE ON SCHEMA identity TO app_role;
GRANT SELECT ON identity.membership, identity.invitation, identity.otp_challenge,
                identity.patient_session, identity.support_grant TO app_role;
GRANT SELECT, INSERT, DELETE ON identity.rate_event TO app_role;
