-- +goose Up
-- Payments M0: the schema of the money (design section 5, ADR 0020).
--
-- What is here: the payment, its attempts, the raw callbacks Safaricom will send (M3 fills this table), refunds,
-- the gapless receipt counter and the receipts, the append-only history of everything that happened to a payment,
-- the clinic's payment settings, and the module's outbox. Constraints do the important work, so that a coding
-- mistake cannot create a double payment, a reused code or a confirmed payment that is not covered.
--
-- Where this differs from the design's sketch, on purpose (each is argued in ADR 0020):
--   * coded columns are text with CHECKs, as in every other module, not enum types;
--   * every key between two payment tables names the clinic as well (a composite key), and every unique index
--     that guards a code or a request id is per clinic, so a clinic can never learn that a value exists in another;
--   * clinic_settings gains receipt_code (the "NBO01" in AP-NBO01-2026-000123), refund gains attempt_id (the
--     duplicate it returns), and the amount due is a whole number of shillings in the database too (PM3).
--
-- The API role writes these tables; no row of another clinic is visible to it (forced row-level security), and the
-- history of a payment can be added to and never rewritten.

-- ---------------------------------------------------------------------------------------------
-- The payment: the amount owed for one consult.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.payment (
    id                uuid        PRIMARY KEY,
    clinic_id         uuid        NOT NULL,
    consult_id        uuid        NOT NULL,                        -- one payment per consult (PM1)
    reference         text        NOT NULL,                        -- the short code shown to the patient
    amount_due_minor  bigint      NOT NULL,
    amount_paid_minor bigint      NOT NULL DEFAULT 0,
    currency          char(3)     NOT NULL DEFAULT 'KES',
    status            text        NOT NULL DEFAULT 'OPEN',
    confirmed_at      timestamptz,
    version           int         NOT NULL DEFAULT 1,              -- optimistic concurrency
    created_at        timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT payment_clinic_consult UNIQUE (clinic_id, consult_id),
    CONSTRAINT payment_clinic_reference UNIQUE (clinic_id, reference),
    -- What the tables below name in their keys: the payment and its clinic.
    CONSTRAINT payment_id_clinic UNIQUE (id, clinic_id),
    CONSTRAINT payment_reference_shape CHECK (reference ~ '^AP[2-9A-HJKMNP-Z]{6}$'),
    CONSTRAINT payment_currency CHECK (currency = 'KES'),
    CONSTRAINT payment_status CHECK (status IN ('OPEN', 'PENDING_REVIEW', 'CONFIRMED', 'CANCELLED')),
    CONSTRAINT payment_amounts CHECK (amount_due_minor >= 0 AND amount_paid_minor >= 0),
    -- M-Pesa takes whole shillings, so a fee is a whole number of them (PM3).
    CONSTRAINT payment_fee_whole_shillings CHECK (amount_due_minor % 100 = 0),
    CONSTRAINT payment_version CHECK (version >= 1),
    -- A payment is confirmed exactly when it is covered, and then it says when.
    CONSTRAINT payment_confirmed_when_covered CHECK ((status = 'CONFIRMED') = (confirmed_at IS NOT NULL)),
    CONSTRAINT payment_confirmed_is_covered CHECK (status <> 'CONFIRMED' OR amount_paid_minor >= amount_due_minor)
);
SELECT tenancy.enable_clinic_rls('payments.payment');

-- ---------------------------------------------------------------------------------------------
-- The attempt: one try to pay. A prompt, a typed code, or a waiver.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.attempt (
    id                           uuid        PRIMARY KEY,
    payment_id                   uuid        NOT NULL,
    clinic_id                    uuid        NOT NULL,
    method                       text        NOT NULL,
    status                       text        NOT NULL DEFAULT 'CREATED',
    amount_minor                 bigint      NOT NULL,
    payer_phone                  text,                              -- +254..., masked in screens and logs
    provider_request_id          text,                              -- Daraja's CheckoutRequestID
    provider_merchant_request_id text,
    provider_ref                 text,                              -- the M-Pesa code; null while "code pending"
    result_code                  int,
    result_desc                  text,
    idempotency_key              text,
    decided_by                   uuid,                              -- the admin who confirmed or rejected
    decided_at                   timestamptz,
    reject_reason                text,
    created_at                   timestamptz NOT NULL DEFAULT now(),
    updated_at                   timestamptz NOT NULL DEFAULT now(),
    version                      int         NOT NULL DEFAULT 1,

    FOREIGN KEY (payment_id, clinic_id) REFERENCES payments.payment (id, clinic_id),
    CONSTRAINT attempt_id_clinic UNIQUE (id, clinic_id),
    -- Per clinic, not global: a code or a request id already used at another clinic must not show up here as a
    -- clash. A clinic's admin compares a code with the clinic's own statement, where another clinic's money is not.
    CONSTRAINT attempt_clinic_idempotency UNIQUE (clinic_id, idempotency_key),
    CONSTRAINT attempt_clinic_request UNIQUE (clinic_id, provider_request_id),
    CONSTRAINT attempt_method CHECK (method IN ('MPESA_STK', 'MPESA_PAYBILL_MANUAL', 'BANK_PAYBILL_MANUAL', 'WAIVED')),
    CONSTRAINT attempt_status CHECK (status IN ('CREATED', 'SENT', 'UNRESOLVED', 'IN_REVIEW', 'SUCCEEDED', 'FAILED', 'REJECTED', 'DUPLICATE', 'CANCELLED')),
    -- Only a prompt is sent or unresolved; only a typed code is in review or rejected; a waiver brings nothing.
    CONSTRAINT attempt_status_for_method CHECK (
        CASE method
            WHEN 'MPESA_STK' THEN status NOT IN ('IN_REVIEW', 'REJECTED')
            WHEN 'WAIVED'    THEN status IN ('CREATED', 'SUCCEEDED', 'CANCELLED')
            ELSE                  status NOT IN ('SENT', 'UNRESOLVED')
        END),
    CONSTRAINT attempt_amount CHECK (CASE WHEN method = 'WAIVED' THEN amount_minor = 0 ELSE amount_minor > 0 END),
    CONSTRAINT attempt_phone_shape CHECK (payer_phone IS NULL OR payer_phone ~ '^\+254[17][0-9]{8}$'),
    CONSTRAINT attempt_code_shape CHECK (provider_ref IS NULL OR provider_ref ~ '^[A-Z0-9]{10}$'),
    CONSTRAINT attempt_reject_reason CHECK (reject_reason IS NULL OR (reject_reason <> '' AND length(reject_reason) <= 200)),
    CONSTRAINT attempt_decided_together CHECK ((decided_by IS NULL) OR (decided_at IS NOT NULL)),
    CONSTRAINT attempt_version CHECK (version >= 1)
);
SELECT tenancy.enable_clinic_rls('payments.attempt');

-- A code can succeed or wait for review once at a clinic. Rejected, failed and cancelled codes are released,
-- so a patient who typed it wrongly can type it again correctly.
CREATE UNIQUE INDEX attempt_provider_ref_uq ON payments.attempt (clinic_id, provider_ref)
    WHERE provider_ref IS NOT NULL AND status NOT IN ('REJECTED', 'FAILED', 'CANCELLED');
-- One live prompt per payment (the clinic leads, so another clinic's insert can never clash with this one).
CREATE UNIQUE INDEX attempt_one_live_stk ON payments.attempt (clinic_id, payment_id)
    WHERE method = 'MPESA_STK' AND status IN ('CREATED', 'SENT', 'UNRESOLVED');
-- One typed code in review per payment.
CREATE UNIQUE INDEX attempt_one_in_review ON payments.attempt (clinic_id, payment_id)
    WHERE method IN ('MPESA_PAYBILL_MANUAL', 'BANK_PAYBILL_MANUAL') AND status = 'IN_REVIEW';
CREATE INDEX attempt_payment ON payments.attempt (payment_id);

-- ---------------------------------------------------------------------------------------------
-- The callback inbox: what Safaricom sends, stored first and thought about later (M3 writes it).
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.provider_callback (
    id          uuid        PRIMARY KEY,
    clinic_id   uuid        NOT NULL,
    provider    text        NOT NULL,
    kind        text        NOT NULL,                              -- 'stk'; later 'c2b_confirmation'
    body_enc    bytea       NOT NULL,                              -- raw JSON, encrypted with the clinic's key
    body_sha256 bytea       NOT NULL,
    source_ip   inet,
    received_at timestamptz NOT NULL DEFAULT now(),
    attempt_id  uuid,
    processed_at timestamptz,
    outcome     text,

    FOREIGN KEY (attempt_id, clinic_id) REFERENCES payments.attempt (id, clinic_id),
    CONSTRAINT callback_clinic_body UNIQUE (clinic_id, body_sha256),
    CONSTRAINT callback_hash CHECK (octet_length(body_sha256) = 32),
    CONSTRAINT callback_kind CHECK (kind IN ('stk', 'c2b_confirmation')),
    CONSTRAINT callback_processed_with_outcome CHECK ((processed_at IS NULL) = (outcome IS NULL))
);
SELECT tenancy.enable_clinic_rls('payments.provider_callback');

-- ---------------------------------------------------------------------------------------------
-- Refunds: records that money is owed back. Tied to a payment; never edit it.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.refund (
    id               uuid        PRIMARY KEY,
    payment_id       uuid        NOT NULL,
    clinic_id        uuid        NOT NULL,
    attempt_id       uuid,                                          -- the duplicate attempt this returns, if it does
    amount_minor     bigint      NOT NULL,
    reason           text        NOT NULL,
    status           text        NOT NULL DEFAULT 'REQUESTED',
    requested_by     text        NOT NULL,                          -- 'system' or 'admin:<id>'
    decided_by       uuid,
    decided_at       timestamptz,
    payout_reference text,                                          -- the M-Pesa or bank reference the admin enters
    note             text,
    created_at       timestamptz NOT NULL DEFAULT now(),

    FOREIGN KEY (payment_id, clinic_id) REFERENCES payments.payment (id, clinic_id),
    FOREIGN KEY (attempt_id, clinic_id) REFERENCES payments.attempt (id, clinic_id),
    CONSTRAINT refund_id_clinic UNIQUE (id, clinic_id),
    CONSTRAINT refund_amount CHECK (amount_minor > 0),
    CONSTRAINT refund_reason CHECK (reason IN ('DOCTOR_CANCEL', 'TECH_FAILURE', 'DUPLICATE', 'OVERPAYMENT', 'DOCTOR_NO_REVIEW', 'FEE_CREDIT')),
    CONSTRAINT refund_status CHECK (status IN ('REQUESTED', 'APPROVED', 'PAID_OUT', 'REJECTED')),
    CONSTRAINT refund_requested_by CHECK (requested_by = 'system' OR requested_by ~ '^admin:[0-9a-f-]{36}$'),
    -- A duplicate returns one attempt's money; the other reasons return part of what was paid.
    CONSTRAINT refund_duplicate_has_attempt CHECK ((reason = 'DUPLICATE') = (attempt_id IS NOT NULL)),
    CONSTRAINT refund_paid_out_has_reference CHECK (status <> 'PAID_OUT' OR (payout_reference IS NOT NULL AND payout_reference <> '')),
    CONSTRAINT refund_note CHECK (note IS NULL OR length(note) <= 500)
);
SELECT tenancy.enable_clinic_rls('payments.refund');
-- A duplicate attempt is refunded once (with the clinic, for the same reason).
CREATE UNIQUE INDEX refund_one_per_duplicate ON payments.refund (clinic_id, attempt_id) WHERE reason = 'DUPLICATE';
CREATE INDEX refund_payment ON payments.refund (payment_id);

-- ---------------------------------------------------------------------------------------------
-- The clinic's payment settings. Credentials are never here, only where they are kept.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.clinic_settings (
    clinic_id           uuid        PRIMARY KEY,
    stk_enabled         boolean     NOT NULL DEFAULT false,
    shortcode           text,
    shortcode_type      text,
    display_name        text,
    manual_instructions jsonb       NOT NULL DEFAULT '{}',          -- paybill/till, bank paybill, account number
    receipt_code        text        NOT NULL,                       -- the clinic's part of its receipt numbers
    callback_token_hash bytea       UNIQUE,                         -- the token in the URL is stored only as a hash
    secrets_path        text,                                       -- the Infisical path; secrets are never stored here
    go_live_at          timestamptz,
    updated_at          timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT settings_shortcode_type CHECK (shortcode_type IS NULL OR shortcode_type IN ('PAYBILL', 'TILL')),
    CONSTRAINT settings_receipt_code CHECK (receipt_code ~ '^[A-Z0-9]{3,8}$'),
    CONSTRAINT settings_callback_hash CHECK (callback_token_hash IS NULL OR octet_length(callback_token_hash) = 32)
);
SELECT tenancy.enable_clinic_rls('payments.clinic_settings');

-- ---------------------------------------------------------------------------------------------
-- Receipts: numbered proof of a confirmed payment, gapless per clinic (PM6). The number comes from a counter row
-- the confirming transaction locks, so a rollback gives the number back and two confirmations never share one.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.receipt_counter (
    clinic_id   uuid   PRIMARY KEY,
    next_number bigint NOT NULL DEFAULT 1,

    CONSTRAINT receipt_counter_positive CHECK (next_number >= 1)
);
SELECT tenancy.enable_clinic_rls('payments.receipt_counter');

CREATE TABLE payments.receipt (
    id             uuid        PRIMARY KEY,
    payment_id     uuid        NOT NULL,
    clinic_id      uuid        NOT NULL,
    number         text        NOT NULL,                            -- e.g. AP-NBO01-2026-000123
    issued_at      timestamptz NOT NULL DEFAULT now(),
    pdf_object_key text,

    FOREIGN KEY (payment_id, clinic_id) REFERENCES payments.payment (id, clinic_id),
    CONSTRAINT receipt_clinic_payment UNIQUE (clinic_id, payment_id),
    CONSTRAINT receipt_clinic_number UNIQUE (clinic_id, number),
    CONSTRAINT receipt_number_shape CHECK (number ~ '^AP-[A-Z0-9]{3,8}-[0-9]{4}-[0-9]{6,}$')
);
SELECT tenancy.enable_clinic_rls('payments.receipt');

-- ---------------------------------------------------------------------------------------------
-- The history: who did what to a payment, when, with what evidence. Rows are added and never changed or removed.
-- A mistaken confirmation is corrected by a refund and a note, never by editing this.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.payment_event (
    id         bigserial   PRIMARY KEY,
    clinic_id  uuid        NOT NULL,
    payment_id uuid        NOT NULL,
    attempt_id uuid,
    type       text        NOT NULL,
    actor      text        NOT NULL,                                -- 'patient', 'admin:<id>', 'system', 'safaricom'
    data       jsonb       NOT NULL DEFAULT '{}',                   -- ids, amounts and codes of the facts; no names or numbers
    at         timestamptz NOT NULL DEFAULT now(),

    FOREIGN KEY (payment_id, clinic_id) REFERENCES payments.payment (id, clinic_id),
    FOREIGN KEY (attempt_id, clinic_id) REFERENCES payments.attempt (id, clinic_id),
    CONSTRAINT payment_event_type CHECK (type ~ '^[a-z][a-z0-9_]*$' AND length(type) <= 40),
    CONSTRAINT payment_event_actor CHECK (actor IN ('patient', 'system', 'safaricom') OR actor ~ '^admin:[0-9a-f-]{36}$')
);
SELECT tenancy.enable_clinic_rls('payments.payment_event');
CREATE INDEX payment_event_payment ON payments.payment_event (payment_id, id);

-- ---------------------------------------------------------------------------------------------
-- The outbox: what the other modules react to (platform/outbox.DDL, pasted). Ids, types, amounts and times only.
-- ---------------------------------------------------------------------------------------------
CREATE TABLE payments.outbox (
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
CREATE INDEX outbox_pending ON payments.outbox (next_attempt_at, occurred_at)
    WHERE published_at IS NULL AND dead_at IS NULL;

-- ---------------------------------------------------------------------------------------------
-- Privileges. The API role works the payment tables inside its own clinic; row-level security keeps it there. It may
-- add to the history and read it, and may not rewrite or remove it. The console gets nothing here yet: the counts it
-- will show come with the step that shows them, through a view of its own.
-- ---------------------------------------------------------------------------------------------
GRANT USAGE ON SCHEMA payments TO app_role;
GRANT SELECT, INSERT, UPDATE ON payments.payment, payments.attempt, payments.refund,
                                payments.clinic_settings, payments.receipt_counter TO app_role;
GRANT SELECT, INSERT, UPDATE (processed_at, outcome, attempt_id) ON payments.provider_callback TO app_role;
GRANT SELECT, INSERT, UPDATE (pdf_object_key) ON payments.receipt TO app_role;
GRANT SELECT, INSERT ON payments.payment_event TO app_role;
GRANT USAGE ON SEQUENCE payments.payment_event_id_seq TO app_role;
GRANT INSERT ON payments.outbox TO app_role;

-- +goose Down
DROP TABLE payments.outbox;
DROP TABLE payments.payment_event;
DROP TABLE payments.receipt;
DROP TABLE payments.receipt_counter;
DROP TABLE payments.clinic_settings;
DROP TABLE payments.refund;
DROP TABLE payments.provider_callback;
DROP TABLE payments.attempt;
DROP TABLE payments.payment;
