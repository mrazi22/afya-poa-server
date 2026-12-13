-- +goose Up
-- Tenancy S7: a clinic leaves. An export bundle (what each module wrote, sealed with the clinic's key, listed
-- in a manifest with checksums), the erasure that follows the owner's confirmation and a cooling-off, and
-- the progress of each. Every table holds a clinic's id, so each has forced row-level security; the console
-- role manages them and the API role may read them (the clinic's owner will be shown the progress).
--
-- No row here holds a patient's data: the bundle's parts are objects in the store, not rows.

CREATE TABLE tenancy.export_bundle (
    bundle_id    uuid PRIMARY KEY,
    clinic_id    uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    status       text NOT NULL CHECK (status IN ('BUILDING', 'READY', 'FAILED', 'EXPIRED')),
    -- Where this bundle's parts are in the object store: clinics/{clinic}/exports/{bundle}/
    prefix       text NOT NULL CHECK (prefix <> '' AND length(prefix) <= 200),
    -- What the bundle holds, as the modules wrote it; set once, when the bundle is READY.
    manifest     jsonb,
    -- SHA-256 of the manifest's text as it was made: a changed manifest no longer matches it.
    checksum     bytea CHECK (checksum IS NULL OR length(checksum) = 32),
    requested_by text NOT NULL CHECK (requested_by <> '' AND length(requested_by) <= 100),
    requested_at timestamptz NOT NULL,
    ready_at     timestamptz,
    expires_at   timestamptz,
    confirmed_by text CHECK (confirmed_by IS NULL OR (confirmed_by <> '' AND length(confirmed_by) <= 100)),
    confirmed_at timestamptz,
    last_error   text CHECK (length(last_error) <= 500),
    CONSTRAINT manifest_when_ready CHECK ((status IN ('READY', 'EXPIRED')) = (manifest IS NOT NULL AND checksum IS NOT NULL AND ready_at IS NOT NULL AND expires_at IS NOT NULL)),
    CONSTRAINT confirmed_together CHECK ((confirmed_by IS NULL) = (confirmed_at IS NULL)),
    CONSTRAINT confirmed_only_when_made CHECK (confirmed_at IS NULL OR status IN ('READY', 'EXPIRED'))
);
-- One bundle is being built for a clinic at a time: pressing the button twice carries on the first.
CREATE UNIQUE INDEX export_bundle_one_building ON tenancy.export_bundle (clinic_id) WHERE status = 'BUILDING';
CREATE INDEX export_bundle_clinic ON tenancy.export_bundle (clinic_id, requested_at DESC);

-- How far each module got in building a bundle, so a part that failed is retried and one that is done is not.
CREATE TABLE tenancy.export_part (
    bundle_id  uuid NOT NULL REFERENCES tenancy.export_bundle (bundle_id),
    clinic_id  uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    module     text NOT NULL CHECK (module ~ '^[a-z][a-z0-9_]{1,30}$'),
    status     text NOT NULL CHECK (status IN ('DONE', 'FAILED')),
    -- The files the module wrote: name, size, SHA-256 of the plain text, and where the sealed object is.
    files      jsonb NOT NULL DEFAULT '[]',
    attempts   int NOT NULL DEFAULT 1 CHECK (attempts >= 1),
    last_error text CHECK (length(last_error) <= 500),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (bundle_id, module)
);

-- The erasure of a clinic: created when it is archived, moved on by the owner's confirmation of the export,
-- the cooling-off and the operator's typed confirmation, and finished when the key is gone.
CREATE TABLE tenancy.erasure (
    clinic_id     uuid PRIMARY KEY REFERENCES tenancy.clinic (clinic_id),
    status        text NOT NULL CHECK (status IN ('AWAITING_CONFIRMATION', 'COOLING_OFF', 'ERASING', 'DONE')),
    created_at    timestamptz NOT NULL,
    -- The export the owner confirmed as complete, who confirmed it and when the cooling-off ends.
    bundle_id     uuid REFERENCES tenancy.export_bundle (bundle_id),
    confirmed_by  text,
    confirmed_at  timestamptz,
    cooling_until timestamptz,
    -- The operator who typed the clinic's name and when the saga began; the steps it has finished.
    started_by    text,
    started_at    timestamptz,
    steps_done    text[] NOT NULL DEFAULT '{}',
    finished_at   timestamptz,
    CONSTRAINT confirmed_before_cooling CHECK ((status <> 'AWAITING_CONFIRMATION') = (bundle_id IS NOT NULL AND confirmed_by IS NOT NULL AND confirmed_at IS NOT NULL AND cooling_until IS NOT NULL)),
    CONSTRAINT started_when_erasing CHECK ((status IN ('ERASING', 'DONE')) = (started_by IS NOT NULL AND started_at IS NOT NULL)),
    CONSTRAINT finished_when_done CHECK ((status = 'DONE') = (finished_at IS NOT NULL))
);

SELECT tenancy.enable_clinic_rls('tenancy.export_bundle');
SELECT tenancy.enable_clinic_rls('tenancy.export_part');
SELECT tenancy.enable_clinic_rls('tenancy.erasure');
CREATE POLICY console_all ON tenancy.export_bundle TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.export_part TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.erasure TO console_role USING (true) WITH CHECK (true);

-- A bundle and its parts are never removed (a bundle that is gone is EXPIRED); an erasure is removed only when
-- the clinic is reopened before the saga began, and the status history and the audit trail say it happened.
REVOKE DELETE ON tenancy.export_bundle, tenancy.export_part FROM console_role;

-- The API role may read them: the owner's pages will show the bundle's progress and the erasure's state. Not
-- the error text, which may name a module's internals.
GRANT SELECT (bundle_id, clinic_id, status, manifest, checksum, requested_at, ready_at, expires_at, confirmed_at) ON tenancy.export_bundle TO app_role;
GRANT SELECT (bundle_id, clinic_id, module, status) ON tenancy.export_part TO app_role;
GRANT SELECT (clinic_id, status, created_at, bundle_id, confirmed_at, cooling_until, finished_at) ON tenancy.erasure TO app_role;

-- +goose Down
DROP TABLE tenancy.erasure;
DROP TABLE tenancy.export_part;
DROP TABLE tenancy.export_bundle;
