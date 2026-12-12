-- +goose Up
-- Tenancy S3: going live. What the operator confirms by hand about a clinic (manual items), the platform
-- settings and the real-data gate they sit behind (ADR 0013).
--
-- The readiness checks of the modules are not stored here: they are computed when asked and never kept
-- as a pass (design section 4.1).

-- ---------------------------------------------------------------------------------------------
-- Manual items: one current record per clinic and item, and every record ever made.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.manual_check (
    clinic_id   uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    key         text NOT NULL CHECK (key ~ '^[a-z][a-z_]{1,40}$'),
    done        boolean NOT NULL,
    note        text NOT NULL CHECK (btrim(note) <> '' AND length(note) <= 500),
    -- Where the proof is (a document reference, a registration number), not the file itself.
    evidence    text NOT NULL CHECK (length(evidence) <= 300),
    recorded_by uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    recorded_at timestamptz NOT NULL,
    PRIMARY KEY (clinic_id, key),
    -- An item marked done has its evidence; one taken back needs only the note that says why.
    CONSTRAINT done_has_evidence CHECK (NOT done OR btrim(evidence) <> '')
);

-- Append-only: what was recorded, by whom and when, however often it changed.
CREATE TABLE tenancy.manual_check_history (
    id          bigserial PRIMARY KEY,
    clinic_id   uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    key         text NOT NULL CHECK (key ~ '^[a-z][a-z_]{1,40}$'),
    done        boolean NOT NULL,
    note        text NOT NULL,
    evidence    text NOT NULL,
    recorded_by uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    recorded_at timestamptz NOT NULL
);
CREATE INDEX manual_check_history_clinic ON tenancy.manual_check_history (clinic_id, id);

CREATE TRIGGER manual_check_history_append_only BEFORE UPDATE OR DELETE ON tenancy.manual_check_history
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER manual_check_history_no_truncate BEFORE TRUNCATE ON tenancy.manual_check_history
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
REVOKE UPDATE, DELETE ON tenancy.manual_check_history FROM console_role;

SELECT tenancy.enable_clinic_rls('tenancy.manual_check');
SELECT tenancy.enable_clinic_rls('tenancy.manual_check_history');
CREATE POLICY console_all ON tenancy.manual_check TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.manual_check_history TO console_role USING (true) WITH CHECK (true);

-- The clinic's admin will see whether each item is done and when (the Setup page shows them read-only,
-- "waiting for Afya Poa"), never the note or the evidence. The generated leak test reads each table.
GRANT SELECT (clinic_id, key, done, recorded_at) ON tenancy.manual_check TO app_role;
GRANT SELECT (clinic_id, key, done, recorded_at) ON tenancy.manual_check_history TO app_role;

-- ---------------------------------------------------------------------------------------------
-- Platform settings: a global switch or value, versioned, with every change kept. The only key is
-- real_data_allowed; the code refuses the others until S6 adds them. A setting nobody has touched has
-- no row, and the code reads that as its safe default (the gate is closed).
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.platform_setting (
    key        text PRIMARY KEY CHECK (key ~ '^[a-z][a-z_]{1,60}$'),
    value      text NOT NULL CHECK (length(value) <= 500),
    version    int  NOT NULL CHECK (version >= 1),
    changed_by uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    changed_at timestamptz NOT NULL
);

CREATE TABLE tenancy.platform_setting_history (
    id         bigserial PRIMARY KEY,
    key        text NOT NULL CHECK (key ~ '^[a-z][a-z_]{1,60}$'),
    version    int  NOT NULL CHECK (version >= 1),
    value      text NOT NULL CHECK (length(value) <= 500),
    changed_by uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    changed_at timestamptz NOT NULL,
    -- What the change was made on: for opening the real-data gate, the lawyer's two sign-offs.
    evidence   jsonb NOT NULL DEFAULT '{}'::jsonb,
    UNIQUE (key, version)
);

CREATE TRIGGER platform_setting_history_append_only BEFORE UPDATE OR DELETE ON tenancy.platform_setting_history
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER platform_setting_history_no_truncate BEFORE TRUNCATE ON tenancy.platform_setting_history
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
REVOKE UPDATE, DELETE ON tenancy.platform_setting_history FROM console_role;

-- +goose Down
DROP TABLE tenancy.platform_setting_history;
DROP TABLE tenancy.platform_setting;
DROP TABLE tenancy.manual_check_history;
DROP TABLE tenancy.manual_check;
