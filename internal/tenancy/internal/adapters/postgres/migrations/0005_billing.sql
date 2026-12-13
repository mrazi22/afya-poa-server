-- +goose Up
-- Tenancy S4: what the platform charges its clinics. Plans, a clinic's subscription, invoices without
-- eTIMS, payments the operator records by hand, credit notes, and the marks the late-payment clock
-- leaves (ADR 0014).
--
-- An issued invoice is never edited, numbers have no gaps and no duplicates, and a payment reference is
-- recorded once. The database enforces each of those, so a bug in the code cannot break them.

-- ---------------------------------------------------------------------------------------------
-- Plans: global data. What a plan costs is the operator's to decide, so it is a row, not code.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.plan (
    plan_id     uuid PRIMARY KEY,
    name        text NOT NULL CHECK (btrim(name) <> '' AND length(name) <= 80),
    kind        text NOT NULL CHECK (kind IN ('SETUP', 'PLATFORM', 'SMS')),
    period      text NOT NULL CHECK (period IN ('ONCE', 'MONTHLY', 'YEARLY')),
    price_minor bigint NOT NULL CHECK (price_minor >= 0 AND price_minor <= 10000000000),
    sms_credits bigint CHECK (sms_credits IS NULL OR sms_credits > 0),
    active      boolean NOT NULL DEFAULT true,
    changed_by  uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    changed_at  timestamptz NOT NULL,
    CONSTRAINT plan_kind_period CHECK (
        (kind = 'SETUP' AND period = 'ONCE') OR (kind = 'PLATFORM' AND period IN ('MONTHLY', 'YEARLY')) OR (kind = 'SMS' AND period = 'MONTHLY')),
    CONSTRAINT plan_credits_only_sms CHECK ((kind = 'SMS') = (sms_credits IS NOT NULL))
);

-- ---------------------------------------------------------------------------------------------
-- A clinic's billing: the day its cycle starts, and the plans it takes.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.billing_account (
    clinic_id   uuid PRIMARY KEY REFERENCES tenancy.clinic (clinic_id),
    billing_day smallint NOT NULL CHECK (billing_day BETWEEN 1 AND 28),
    set_by      uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    set_at      timestamptz NOT NULL
);

CREATE TABLE tenancy.subscription_item (
    item_id              uuid PRIMARY KEY,
    clinic_id            uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    plan_id              uuid NOT NULL REFERENCES tenancy.plan (plan_id),
    price_override_minor bigint CHECK (price_override_minor IS NULL OR (price_override_minor >= 0 AND price_override_minor <= 10000000000)),
    starts_on            date NOT NULL,
    ends_on              date,
    -- What has been invoiced already runs up to this day, exclusive.
    billed_through       date,
    created_at           timestamptz NOT NULL,
    CHECK (ends_on IS NULL OR ends_on >= starts_on)
);
CREATE INDEX subscription_item_clinic ON tenancy.subscription_item (clinic_id);

-- ---------------------------------------------------------------------------------------------
-- Invoices.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE tenancy.invoice (
    invoice_id   uuid PRIMARY KEY,
    clinic_id    uuid NOT NULL REFERENCES tenancy.clinic (clinic_id),
    period_start date NOT NULL,
    period_end   date NOT NULL,
    number       text UNIQUE,
    status       text NOT NULL CHECK (status IN ('DRAFT', 'ISSUED', 'PAID', 'VOID')),
    currency     char(3) NOT NULL DEFAULT 'KES' CHECK (currency = 'KES'),
    total_minor  bigint NOT NULL DEFAULT 0 CHECK (total_minor >= 0),
    issue_date   date,
    due_date     date,
    issued_by    uuid REFERENCES tenancy.operator (operator_id),
    -- Where the PDF is kept, once the documents worker renders it.
    pdf_object_key text,
    created_at   timestamptz NOT NULL,
    UNIQUE (invoice_id, clinic_id),
    CHECK (period_end > period_start),
    -- An invoice that was issued has its number and dates; a draft has none of them.
    CONSTRAINT issued_is_numbered CHECK (
        (status = 'DRAFT' AND number IS NULL AND issue_date IS NULL AND due_date IS NULL)
        OR (status IN ('ISSUED', 'PAID') AND number IS NOT NULL AND issue_date IS NOT NULL AND due_date IS NOT NULL AND due_date >= issue_date)
        OR (status = 'VOID' AND (number IS NULL) = (issue_date IS NULL) AND (number IS NULL) = (due_date IS NULL)))
);
-- One invoice per clinic and period; a voided one gives its period back.
CREATE UNIQUE INDEX invoice_period ON tenancy.invoice (clinic_id, period_start, period_end) WHERE status <> 'VOID';
CREATE INDEX invoice_clinic ON tenancy.invoice (clinic_id, created_at DESC);
CREATE INDEX invoice_overdue ON tenancy.invoice (due_date) WHERE status = 'ISSUED';

CREATE TABLE tenancy.invoice_line (
    line_id          uuid PRIMARY KEY,
    invoice_id       uuid NOT NULL,
    clinic_id        uuid NOT NULL,
    position         smallint NOT NULL CHECK (position >= 0),
    kind             text NOT NULL CHECK (kind IN ('SETUP', 'PLATFORM', 'SMS_PLAN', 'SMS_TOPUP', 'OVERAGE', 'ADJUSTMENT')),
    description      text NOT NULL CHECK (btrim(description) <> '' AND length(description) <= 200),
    quantity         int NOT NULL CHECK (quantity >= 1),
    unit_minor       bigint NOT NULL CHECK (unit_minor >= 0),
    amount_minor     bigint NOT NULL CHECK (amount_minor = unit_minor * quantity),
    sms_credits      bigint CHECK (sms_credits IS NULL OR sms_credits > 0),
    -- The item this line bills and how far it was billed before and after, so voiding a draft puts it back.
    item_id          uuid REFERENCES tenancy.subscription_item (item_id),
    prev_billed_through date,
    new_billed_through  date,
    FOREIGN KEY (invoice_id, clinic_id) REFERENCES tenancy.invoice (invoice_id, clinic_id),
    UNIQUE (invoice_id, position)
);

-- Money the operator recorded: never edited, never deleted. A payment made by mistake is reversed by a
-- credit note.
CREATE TABLE tenancy.invoice_payment (
    payment_id   uuid PRIMARY KEY,
    invoice_id   uuid NOT NULL,
    clinic_id    uuid NOT NULL,
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    method       text NOT NULL CHECK (method IN ('MPESA', 'BANK', 'OTHER')),
    reference    text NOT NULL CHECK (btrim(reference) <> '' AND length(reference) <= 60),
    received_on  date NOT NULL,
    recorded_by  uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    recorded_at  timestamptz NOT NULL,
    FOREIGN KEY (invoice_id, clinic_id) REFERENCES tenancy.invoice (invoice_id, clinic_id),
    -- A reference is recorded once (design risk 5).
    UNIQUE (method, reference)
);
CREATE INDEX invoice_payment_invoice ON tenancy.invoice_payment (invoice_id);

CREATE TABLE tenancy.credit_note (
    credit_id    uuid PRIMARY KEY,
    invoice_id   uuid NOT NULL,
    clinic_id    uuid NOT NULL,
    number       text NOT NULL UNIQUE,
    amount_minor bigint NOT NULL CHECK (amount_minor > 0),
    reason       text NOT NULL CHECK (btrim(reason) <> '' AND length(reason) <= 300),
    issued_on    date NOT NULL,
    issued_by    uuid NOT NULL REFERENCES tenancy.operator (operator_id),
    issued_at    timestamptz NOT NULL,
    FOREIGN KEY (invoice_id, clinic_id) REFERENCES tenancy.invoice (invoice_id, clinic_id)
);
CREATE INDEX credit_note_invoice ON tenancy.credit_note (invoice_id);

-- The numbers: one counter per series and year. Issuing takes the row's lock inside the issuing
-- transaction, so two issuers take turns and a rollback gives the number back: no gaps, no duplicates.
CREATE TABLE tenancy.invoice_counter (
    series text NOT NULL CHECK (series IN ('INV', 'CN')),
    year   int  NOT NULL CHECK (year BETWEEN 2020 AND 2200),
    last   int  NOT NULL CHECK (last >= 0),
    PRIMARY KEY (series, year)
);

-- The reminders already raised for a late invoice, so each is raised once however often the clock runs.
CREATE TABLE tenancy.invoice_milestone (
    invoice_id uuid NOT NULL,
    clinic_id  uuid NOT NULL,
    days_late  int  NOT NULL CHECK (days_late >= 1),
    raised_at  timestamptz NOT NULL,
    PRIMARY KEY (invoice_id, days_late),
    FOREIGN KEY (invoice_id, clinic_id) REFERENCES tenancy.invoice (invoice_id, clinic_id)
);

-- ---------------------------------------------------------------------------------------------
-- What the database refuses.
-- ---------------------------------------------------------------------------------------------

-- An invoice is edited only while it is a draft. After that only its status may change, and only the
-- ways an invoice goes: issued to paid or void, and nothing from void. Invoices are never deleted.
-- +goose StatementBegin
CREATE FUNCTION tenancy.invoice_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'an invoice is never deleted: void it' USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF OLD.status = 'DRAFT' THEN
        RETURN NEW;
    END IF;
    IF NEW.invoice_id IS DISTINCT FROM OLD.invoice_id OR NEW.clinic_id IS DISTINCT FROM OLD.clinic_id
       OR NEW.period_start IS DISTINCT FROM OLD.period_start OR NEW.period_end IS DISTINCT FROM OLD.period_end
       OR NEW.number IS DISTINCT FROM OLD.number OR NEW.currency IS DISTINCT FROM OLD.currency
       OR NEW.total_minor IS DISTINCT FROM OLD.total_minor OR NEW.issue_date IS DISTINCT FROM OLD.issue_date
       OR NEW.due_date IS DISTINCT FROM OLD.due_date OR NEW.issued_by IS DISTINCT FROM OLD.issued_by
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'an issued invoice is never edited' USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (OLD.status = 'ISSUED' AND NEW.status IN ('PAID', 'VOID')) THEN
        RAISE EXCEPTION 'an invoice cannot go from % to %', OLD.status, NEW.status USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER invoice_guard BEFORE UPDATE OR DELETE ON tenancy.invoice
    FOR EACH ROW EXECUTE FUNCTION tenancy.invoice_guard();
CREATE TRIGGER invoice_no_truncate BEFORE TRUNCATE ON tenancy.invoice
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();

-- Lines belong to their invoice and change only while it is a draft.
-- +goose StatementBegin
CREATE FUNCTION tenancy.invoice_line_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    inv uuid := CASE WHEN TG_OP = 'DELETE' THEN OLD.invoice_id ELSE NEW.invoice_id END;
    st  text;
BEGIN
    SELECT status INTO st FROM tenancy.invoice WHERE invoice_id = inv;
    IF st IS DISTINCT FROM 'DRAFT' THEN
        RAISE EXCEPTION 'the lines of an invoice that is not a draft are never edited' USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END;
END
$$;
-- +goose StatementEnd
CREATE TRIGGER invoice_line_guard BEFORE INSERT OR UPDATE OR DELETE ON tenancy.invoice_line
    FOR EACH ROW EXECUTE FUNCTION tenancy.invoice_line_guard();
CREATE TRIGGER invoice_line_no_truncate BEFORE TRUNCATE ON tenancy.invoice_line
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();

-- Payments, credit notes and milestones are records: written once.
CREATE TRIGGER invoice_payment_append_only BEFORE UPDATE OR DELETE ON tenancy.invoice_payment
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER invoice_payment_no_truncate BEFORE TRUNCATE ON tenancy.invoice_payment
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER credit_note_append_only BEFORE UPDATE OR DELETE ON tenancy.credit_note
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER credit_note_no_truncate BEFORE TRUNCATE ON tenancy.credit_note
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER invoice_milestone_append_only BEFORE UPDATE OR DELETE ON tenancy.invoice_milestone
    FOR EACH ROW EXECUTE FUNCTION tenancy.refuse_rewrite();
CREATE TRIGGER invoice_milestone_no_truncate BEFORE TRUNCATE ON tenancy.invoice_milestone
    FOR EACH STATEMENT EXECUTE FUNCTION tenancy.refuse_rewrite();
REVOKE UPDATE, DELETE ON tenancy.invoice_payment, tenancy.credit_note, tenancy.invoice_milestone FROM console_role;
REVOKE DELETE ON tenancy.invoice FROM console_role;

-- ---------------------------------------------------------------------------------------------
-- Row-level security: every table with a clinic is the clinic's alone; the console sees all of them.
-- ---------------------------------------------------------------------------------------------
SELECT tenancy.enable_clinic_rls('tenancy.billing_account');
SELECT tenancy.enable_clinic_rls('tenancy.subscription_item');
SELECT tenancy.enable_clinic_rls('tenancy.invoice');
SELECT tenancy.enable_clinic_rls('tenancy.invoice_line');
SELECT tenancy.enable_clinic_rls('tenancy.invoice_payment');
SELECT tenancy.enable_clinic_rls('tenancy.credit_note');
SELECT tenancy.enable_clinic_rls('tenancy.invoice_milestone');
CREATE POLICY console_all ON tenancy.billing_account TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.subscription_item TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.invoice TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.invoice_line TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.invoice_payment TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.credit_note TO console_role USING (true) WITH CHECK (true);
CREATE POLICY console_all ON tenancy.invoice_milestone TO console_role USING (true) WITH CHECK (true);

-- The clinic's admin will see its own plan, balance and invoices (the Billing page, A7). Not who
-- recorded a payment, not a draft's lines before it is issued (the page filters drafts out), and not the
-- operator's id anywhere. The generated leak test reads each table.
GRANT SELECT (clinic_id, billing_day) ON tenancy.billing_account TO app_role;
GRANT SELECT (item_id, clinic_id, plan_id, price_override_minor, starts_on, ends_on) ON tenancy.subscription_item TO app_role;
GRANT SELECT (invoice_id, clinic_id, period_start, period_end, number, status, currency, total_minor, issue_date, due_date) ON tenancy.invoice TO app_role;
GRANT SELECT (line_id, invoice_id, clinic_id, position, kind, description, quantity, unit_minor, amount_minor, sms_credits) ON tenancy.invoice_line TO app_role;
GRANT SELECT (payment_id, invoice_id, clinic_id, amount_minor, method, reference, received_on) ON tenancy.invoice_payment TO app_role;
GRANT SELECT (credit_id, invoice_id, clinic_id, number, amount_minor, reason, issued_on) ON tenancy.credit_note TO app_role;
GRANT SELECT (invoice_id, clinic_id, days_late) ON tenancy.invoice_milestone TO app_role;

-- +goose Down
DROP TABLE tenancy.invoice_milestone;
DROP TABLE tenancy.invoice_counter;
DROP TABLE tenancy.credit_note;
DROP TABLE tenancy.invoice_payment;
DROP TABLE tenancy.invoice_line;
DROP TABLE tenancy.invoice;
DROP FUNCTION tenancy.invoice_line_guard();
DROP FUNCTION tenancy.invoice_guard();
DROP TABLE tenancy.subscription_item;
DROP TABLE tenancy.billing_account;
DROP TABLE tenancy.plan;
