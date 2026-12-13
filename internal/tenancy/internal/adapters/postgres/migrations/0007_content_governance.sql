-- +goose Up
-- Tenancy S6: the sign-off register, the releases of platform content, the country policy and the
-- platform settings beyond the real-data gate (design 5, 6, TC13, TC15). None of these tables holds
-- a clinic's rows. The register and the releases are append-only: nobody edits or removes a sign-off,
-- because a release rests on it.

-- A recorded approval of one exact version of some content. The hash is SHA-256 of the content as it
-- would be released; a change after signing is a different hash and has no sign-off. The evidence is a
-- reference to the signed document (a file name or a message), kept as text until a file store exists.
CREATE TABLE tenancy.signoff (
    id           uuid PRIMARY KEY,
    kind         text NOT NULL CHECK (kind IN ('BASE_FORM','SWAHILI_TEXT','CONSENT_TEXT','EMERGENCY_NUMBERS','REPORT_TEMPLATE',
                                               'CONTROLLED_LIST','MESSAGE_TEMPLATES','REVIEW_REPLY_GUIDANCE','COUNTRY','REVIEWS_CLEARANCE')),
    content_ref  text NOT NULL CHECK (btrim(content_ref) <> '' AND char_length(content_ref) <= 120),
    content_hash bytea NOT NULL CHECK (octet_length(content_hash) = 32),
    signer_name  text NOT NULL CHECK (btrim(signer_name) <> '' AND char_length(signer_name) <= 120),
    signer_role  text NOT NULL CHECK (signer_role IN ('PHYSICIAN_ADVISER','LAWYER','BILINGUAL_CLINICIAN')),
    signed_on    date NOT NULL,
    evidence     text NOT NULL CHECK (btrim(evidence) <> '' AND char_length(evidence) <= 300),
    recorded_by  uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    recorded_at  timestamptz NOT NULL
);
-- One person's approval of one exact content is recorded once.
CREATE UNIQUE INDEX signoff_once ON tenancy.signoff (kind, content_hash, lower(signer_name));
CREATE INDEX signoff_lookup ON tenancy.signoff (kind, content_hash);

-- A release of content that had a sign-off: which version, on which sign-off, who released it and when.
CREATE TABLE tenancy.content_release (
    id           uuid PRIMARY KEY,
    kind         text NOT NULL CHECK (kind IN ('BASE_FORM','SWAHILI_TEXT','CONSENT_TEXT','EMERGENCY_NUMBERS','REPORT_TEMPLATE',
                                               'CONTROLLED_LIST','MESSAGE_TEMPLATES','REVIEW_REPLY_GUIDANCE')),
    content_ref  text NOT NULL CHECK (btrim(content_ref) <> '' AND char_length(content_ref) <= 120),
    content_hash bytea NOT NULL CHECK (octet_length(content_hash) = 32),
    signoff_id   uuid NOT NULL REFERENCES tenancy.signoff (id),
    released_by  uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    released_at  timestamptz NOT NULL,
    UNIQUE (kind, content_hash)
);
CREATE INDEX content_release_latest ON tenancy.content_release (kind, released_at DESC);

-- Which countries patients may use. A country is allowed only on a sign-off, and the database says so too.
CREATE TABLE tenancy.country_policy (
    country          text PRIMARY KEY CHECK (country ~ '^[A-Z]{2}$'),
    patients_allowed boolean NOT NULL,
    signoff_id       uuid REFERENCES tenancy.signoff (id),
    version          int NOT NULL CHECK (version >= 1),
    changed_by       uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    changed_at       timestamptz NOT NULL,
    CHECK (NOT patients_allowed OR signoff_id IS NOT NULL)
);
CREATE TABLE tenancy.country_policy_history (
    id               bigserial PRIMARY KEY,
    country          text NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    version          int NOT NULL CHECK (version >= 1),
    patients_allowed boolean NOT NULL,
    signoff_id       uuid REFERENCES tenancy.signoff (id),
    changed_by       uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    changed_at       timestamptz NOT NULL,
    UNIQUE (country, version),
    CHECK (NOT patients_allowed OR signoff_id IS NOT NULL)
);

CREATE TRIGGER signoff_append_only BEFORE UPDATE OR DELETE ON tenancy.signoff
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER signoff_no_truncate BEFORE TRUNCATE ON tenancy.signoff
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER content_release_append_only BEFORE UPDATE OR DELETE ON tenancy.content_release
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER content_release_no_truncate BEFORE TRUNCATE ON tenancy.content_release
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER country_policy_history_append_only BEFORE UPDATE OR DELETE ON tenancy.country_policy_history
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER country_policy_history_no_truncate BEFORE TRUNCATE ON tenancy.country_policy_history
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();

-- The console role has the schema's default rights; these take back what it must not have.
REVOKE UPDATE, DELETE ON tenancy.signoff, tenancy.content_release, tenancy.country_policy_history FROM console_role;
REVOKE DELETE ON tenancy.country_policy FROM console_role;

-- What the other modules may ask (Tenancy.Setting, OpenCountries, RequireSignoff): the clinic side reads
-- the few columns that answer, and nothing that says who did it or why.
GRANT SELECT (key, value) ON tenancy.platform_setting TO app_role;
GRANT SELECT (country, patients_allowed) ON tenancy.country_policy TO app_role;
GRANT SELECT (kind, content_hash) ON tenancy.signoff TO app_role;
GRANT SELECT (kind, content_hash) ON tenancy.content_release TO app_role;

-- +goose Down
DROP TABLE tenancy.country_policy_history;
DROP TABLE tenancy.country_policy;
DROP TABLE tenancy.content_release;
DROP TABLE tenancy.signoff;
REVOKE SELECT (key, value) ON tenancy.platform_setting FROM app_role;
