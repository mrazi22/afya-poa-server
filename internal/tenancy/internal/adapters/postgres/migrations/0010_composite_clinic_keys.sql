-- +goose Up
-- Tenancy S8 (the isolation penetration test): a row of one clinic must not be able to point at a row of another.
--
-- Row-level security hides other clinics' rows from a query, but a foreign key's own check does not go through it:
-- a clinic's session that wrote a bundle id of another clinic into its own erasure would have been told "no such
-- bundle" or accepted, and the answer is a window into the other clinic, and the accepted row a way to use its
-- export. Three keys between clinic tables named only the parent's own id. Each now names the clinic as well, so
-- the database itself refuses a pointer across clinics. (invoice_line already did it for invoices; these are the
-- three that did not. The penetration test lists every key between clinic tables and fails on one that does not.)

ALTER TABLE tenancy.export_bundle ADD CONSTRAINT export_bundle_bundle_clinic_key UNIQUE (bundle_id, clinic_id);
ALTER TABLE tenancy.subscription_item ADD CONSTRAINT subscription_item_item_clinic_key UNIQUE (item_id, clinic_id);

ALTER TABLE tenancy.export_part DROP CONSTRAINT export_part_bundle_id_fkey;
ALTER TABLE tenancy.export_part ADD CONSTRAINT export_part_bundle_id_clinic_id_fkey
    FOREIGN KEY (bundle_id, clinic_id) REFERENCES tenancy.export_bundle (bundle_id, clinic_id);

-- A confirmed export is the clinic's own: bundle_id may be empty (awaiting), and then the key says nothing.
ALTER TABLE tenancy.erasure DROP CONSTRAINT erasure_bundle_id_fkey;
ALTER TABLE tenancy.erasure ADD CONSTRAINT erasure_bundle_id_clinic_id_fkey
    FOREIGN KEY (bundle_id, clinic_id) REFERENCES tenancy.export_bundle (bundle_id, clinic_id);

ALTER TABLE tenancy.invoice_line DROP CONSTRAINT invoice_line_item_id_fkey;
ALTER TABLE tenancy.invoice_line ADD CONSTRAINT invoice_line_item_id_clinic_id_fkey
    FOREIGN KEY (item_id, clinic_id) REFERENCES tenancy.subscription_item (item_id, clinic_id);

-- +goose Down
ALTER TABLE tenancy.invoice_line DROP CONSTRAINT invoice_line_item_id_clinic_id_fkey;
ALTER TABLE tenancy.invoice_line ADD CONSTRAINT invoice_line_item_id_fkey FOREIGN KEY (item_id) REFERENCES tenancy.subscription_item (item_id);
ALTER TABLE tenancy.erasure DROP CONSTRAINT erasure_bundle_id_clinic_id_fkey;
ALTER TABLE tenancy.erasure ADD CONSTRAINT erasure_bundle_id_fkey FOREIGN KEY (bundle_id) REFERENCES tenancy.export_bundle (bundle_id);
ALTER TABLE tenancy.export_part DROP CONSTRAINT export_part_bundle_id_clinic_id_fkey;
ALTER TABLE tenancy.export_part ADD CONSTRAINT export_part_bundle_id_fkey FOREIGN KEY (bundle_id) REFERENCES tenancy.export_bundle (bundle_id);
ALTER TABLE tenancy.subscription_item DROP CONSTRAINT subscription_item_item_clinic_key;
ALTER TABLE tenancy.export_bundle DROP CONSTRAINT export_bundle_bundle_clinic_key;
