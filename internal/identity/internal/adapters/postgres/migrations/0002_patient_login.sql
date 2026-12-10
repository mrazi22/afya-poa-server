-- +goose Up
-- Identity S1: patient sign-in (design section 5, ADR 0007).
--
-- What changes: the rate limiter gets one more scope, the code table learns where to send the
-- patient afterwards and stops holding a phone number it never needed, the session table gets the
-- checks that keep an ended session's reason honest, the API role is granted exactly the writes
-- sign-in makes, and the module gets the outbox it announces its alerts through.
--
-- What does not change: nothing is deleted or rewritten here, so the migration is safe on a database
-- that already holds S0's tables.

-- The limiter also notes, once an hour for each limit that ran out, that it did (so a flood of
-- refused requests is one audit entry, not thousands). That note is a rate event of its own scope.
ALTER TABLE identity.rate_event DROP CONSTRAINT rate_scope;
ALTER TABLE identity.rate_event ADD CONSTRAINT rate_scope
    CHECK (scope IN ('otp_phone', 'otp_ip', 'otp_clinic', 'dob_phone', 'login_ip', 'trip_note'));

-- A code is checked against a hash of the phone number it was sent to, and the session made when it
-- is right seals the number with the clinic's key. The challenge itself has no use for the number
-- in any form that can be read back, so it no longer has to hold one (S0 left the column for a
-- design that kept it; it stays, empty, rather than being dropped from a table other steps read).
ALTER TABLE identity.otp_challenge ALTER COLUMN phone_enc DROP NOT NULL;

-- The page to come back to after signing in again (UX-X-3). The use case checks it with
-- domain.ParseReturnTo; the database holds the same line, so a value that could send a patient to
-- another site cannot be stored by a mistake in any other code path: one slash and then not a
-- slash or a backslash, printable ASCII only, no backslash, no scheme, at most 200 characters.
ALTER TABLE identity.otp_challenge ADD COLUMN return_to text;
ALTER TABLE identity.otp_challenge ADD CONSTRAINT otp_return_to CHECK (
    return_to IS NULL OR (
        char_length(return_to) BETWEEN 1 AND 200
        AND left(return_to, 1) = '/'
        AND substr(return_to, 2, 1) NOT IN ('/', chr(92))
        AND return_to ~ '^[!-~]+$'
        AND position(chr(92) IN return_to) = 0
        AND position('://' IN return_to) = 0
    )
);

-- A session that has ended says why, from the closed list of reasons, and one that has not does not.
ALTER TABLE identity.patient_session ADD CONSTRAINT session_end_reason CHECK (
    (state = 'ENDED') = (end_reason IS NOT NULL)
    AND (end_reason IS NULL OR end_reason IN
         ('SIGN_OUT', 'IDLE', 'EXPIRED', 'PHONE_CHANGED', 'MERGED', 'ADMIN_REVOKED', 'SUPPORT_REVOKED'))
);

-- ---------------------------------------------------------------------------------------------
-- The outbox: events other modules react to (the clinic admin's alert at 80 and 100 percent of the
-- day's codes, the platform's authentication alerts). This is the text platform/outbox.DDL
-- produces for the schema "identity". Ids, types and times only (ADR 0003).
-- ---------------------------------------------------------------------------------------------
CREATE TABLE identity.outbox (
    id              uuid PRIMARY KEY,     -- the event id; consumers deduplicate on it
    clinic_id       uuid NOT NULL,
    type            text NOT NULL,        -- for example payment.confirmed; also the routing key
    payload         jsonb NOT NULL,
    occurred_at     timestamptz NOT NULL,
    published_at    timestamptz,          -- set once the broker has confirmed it
    attempts        int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL, -- after a failed publish, not before this time
    last_error      text,
    dead_at         timestamptz           -- parked after too many failures; needs a person
);
CREATE INDEX outbox_pending ON identity.outbox (next_attempt_at, occurred_at)
    WHERE published_at IS NULL AND dead_at IS NULL;

-- ---------------------------------------------------------------------------------------------
-- Privileges. Sign-in adds codes and sessions and changes only the columns that change as it goes:
-- the tries and the time of use of a code; the state, patient, last activity and ending of a
-- session. Nothing is deleted by the API (the jobs that expire and clean come with the process
-- roles, S6). The relay that reads the outbox across clinics runs as its own role, which is also
-- later.
-- ---------------------------------------------------------------------------------------------
GRANT INSERT ON identity.otp_challenge, identity.patient_session TO app_role;
GRANT UPDATE (attempts, consumed_at) ON identity.otp_challenge TO app_role;
GRANT UPDATE (state, patient_id, last_seen_at, ended_at, end_reason) ON identity.patient_session TO app_role;
GRANT INSERT ON identity.outbox TO app_role;
