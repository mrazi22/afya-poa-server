package wiring_test

import (
	"context"
	"crypto/rand"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

// leakSeeds gives the generated cross-clinic test one valid row for each clinic table, keyed
// "schema.table". A module adds an entry in the same change that adds its table, for example
//
//	"payments.payment": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
//		_, err := tx.Exec(ctx, `INSERT INTO payments.payment (id, clinic_id, ...) VALUES ($1, $2, ...)`, ids.New(), clinic, ...)
//		return err
//	},
//
// The function runs as the database owner, so it may insert parent rows first. A clinic table
// without an entry fails TestEveryClinicTableHasALeakTest.
var leakSeeds = map[string]testkit.LeakSeed{
	"tenancy.clinic": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		return seedClinic(ctx, tx, clinic)
	},
	"tenancy.status_history": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tenancy.status_history (clinic_id, to_status, actor) VALUES ($1, 'PENDING_SETUP', 'seed')`, clinic)
		return err
	},
	"tenancy.provision_step": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tenancy.provision_step (clinic_id, step, status) VALUES ($1, 'key', 'PENDING')`, clinic)
		return err
	},
	"tenancy.clinic_key": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, 1, 'ACTIVE')`, clinic)
		return err
	},

	// Payments. Each seed makes its parents first: a payment, then what hangs on it.
	"payments.payment": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := seedPayment(ctx, tx, clinic)
		return err
	},
	"payments.attempt": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := seedAttempt(ctx, tx, clinic)
		return err
	},
	"payments.provider_callback": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		a, err := seedAttempt(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO payments.provider_callback (id, clinic_id, provider, kind, body_enc, body_sha256, attempt_id)
VALUES ($1, $2, 'daraja', 'stk', '\x00', $3, $4)`, ids.New(), clinic, seedHash(), a)
		return err
	},
	"payments.refund": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		p, err := seedPayment(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, requested_by)
VALUES ($1, $2, $3, 100, 'TECH_FAILURE', 'system')`, ids.New(), p, clinic)
		return err
	},
	"payments.clinic_settings": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `INSERT INTO payments.clinic_settings (clinic_id, receipt_code, callback_token_hash) VALUES ($1, 'SEED', $2)`, clinic, seedHash())
		return err
	},
	"payments.receipt_counter": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `INSERT INTO payments.receipt_counter (clinic_id, next_number) VALUES ($1, 2)`, clinic)
		return err
	},
	"payments.receipt": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		p, err := seedPayment(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'AP-SEED-2026-000001')`, ids.New(), p, clinic)
		return err
	},
	"payments.payment_event": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		p, err := seedPayment(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) VALUES ($1, $2, 'created', 'system')`, clinic, p)
		return err
	},

	"tenancy.export_bundle": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := seedBundle(ctx, tx, clinic)
		return err
	},
	"tenancy.export_part": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		b, err := seedBundle(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tenancy.export_part (bundle_id, clinic_id, module, status, updated_at) VALUES ($1, $2, 'intake', 'DONE', now())`, b, clinic)
		return err
	},
	"tenancy.erasure": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ($1, 'AWAITING_CONFIRMATION', now())`, clinic)
		return err
	},

	"tenancy.manual_check": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		op, err := seedOperator(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO tenancy.manual_check (clinic_id, key, done, note, evidence, recorded_by, recorded_at)
			VALUES ($1, 'public_phone', true, 'checked', 'seed', $2, now())`, clinic, op)
		return err
	},
	"tenancy.manual_check_history": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		op, err := seedOperator(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO tenancy.manual_check_history (clinic_id, key, done, note, evidence, recorded_by, recorded_at)
			VALUES ($1, 'public_phone', true, 'checked', 'seed', $2, now())`, clinic, op)
		return err
	},

	"tenancy.billing_account": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		op, err := seedOperator(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tenancy.billing_account (clinic_id, billing_day, set_by, set_at) VALUES ($1, 5, $2, now())`, clinic, op)
		return err
	},
	"tenancy.subscription_item": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		if err := seedClinic(ctx, tx, clinic); err != nil {
			return err
		}
		plan, err := seedPlan(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tenancy.subscription_item (item_id, clinic_id, plan_id, starts_on, created_at) VALUES ($1, $2, $3, current_date, now())`,
			ids.New(), clinic, plan)
		return err
	},
	"tenancy.invoice": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := seedInvoice(ctx, tx, clinic)
		return err
	},
	"tenancy.invoice_line": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		inv, err := seedDraft(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO tenancy.invoice_line (line_id, invoice_id, clinic_id, position, kind, description, quantity, unit_minor, amount_minor)
			VALUES ($1, $2, $3, 0, 'PLATFORM', 'Platform fee', 1, 100, 100)`, ids.New(), inv, clinic)
		return err
	},
	"tenancy.invoice_payment": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		inv, err := seedInvoice(ctx, tx, clinic)
		if err != nil {
			return err
		}
		op, err := seedOperator(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO tenancy.invoice_payment (payment_id, invoice_id, clinic_id, amount_minor, method, reference, received_on, recorded_by, recorded_at)
			VALUES ($1, $2, $3, 100, 'MPESA', $4, current_date, $5, now())`, ids.New(), inv, clinic, "SEED"+ids.New().String()[24:], op)
		return err
	},
	"tenancy.credit_note": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		inv, err := seedInvoice(ctx, tx, clinic)
		if err != nil {
			return err
		}
		op, err := seedOperator(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO tenancy.credit_note (credit_id, invoice_id, clinic_id, number, amount_minor, reason, issued_on, issued_by, issued_at)
			VALUES ($1, $2, $3, $4, 100, 'seed', current_date, $5, now())`, ids.New(), inv, clinic, "SEED-CN-"+ids.New().String(), op)
		return err
	},
	"tenancy.invoice_milestone": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		inv, err := seedInvoice(ctx, tx, clinic)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tenancy.invoice_milestone (invoice_id, clinic_id, days_late, raised_at) VALUES ($1, $2, 1, now())`, inv, clinic)
		return err
	},

	// The suite rolls the seed back with everything else it does, so the trail keeps nothing.
	"audit.entry": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			VALUES ($1, 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', $2, 'CLINICAL')`,
			clinic, ids.New())
		return err
	},

	"identity.membership": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		user, err := seedStaffUser(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO identity.membership (user_id, clinic_id, role) VALUES ($1, $2, 'DOCTOR')`, user, clinic)
		return err
	},
	"identity.invitation": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.invitation (id, clinic_id, email_hash, email_enc, role, token_hash, invited_by, expires_at)
			VALUES ($1, $2, $3, '\x00', 'NURSE', $4, $5, now() + interval '7 days')`,
			ids.New(), clinic, seedHash(), seedHash(), ids.New())
		return err
	},
	"identity.otp_challenge": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.otp_challenge (id, clinic_id, phone_hash, phone_enc, code_hash, expires_at)
			VALUES ($1, $2, $3, '\x00', $4, now() + interval '10 minutes')`,
			ids.New(), clinic, seedHash(), seedHash())
		return err
	},
	"identity.patient_session": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.patient_session (id, clinic_id, token_hash, state, phone_hash, phone_enc, expires_at)
			VALUES ($1, $2, $3, 'PHONE_VERIFIED', $4, '\x00', now() + interval '2 hours')`,
			ids.New(), clinic, seedHash(), seedHash())
		return err
	},
	"identity.support_grant": func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO identity.support_grant (id, clinic_id, support_user, scope, reason, approved_by, starts_at, expires_at)
			VALUES ($1, $2, 'support-1', 'METADATA', 'checking a failed booking', $3, now(), now() + interval '2 hours')`,
			ids.New(), clinic, ids.New())
		return err
	},
}

// seedClinic inserts a clinic's registry row, which the other tenancy tables refer to. The suite's
// rollback removes it. Called twice for one clinic by a seed that needs it, it is a no-op the second time.
func seedClinic(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO tenancy.clinic (clinic_id, slug, kind, legal_name, display_name)
		VALUES ($1, $2, 'DEMO', 'Seed Clinic Ltd', 'Seed Clinic')
		ON CONFLICT (clinic_id) DO NOTHING`,
		clinic, "seed-"+clinic.String()[24:])
	return err
}

// seedBundle inserts an export bundle that is still being built, for a record to refer to.
func seedBundle(ctx context.Context, tx pgx.Tx, clinic ids.ID) (ids.ID, error) {
	if err := seedClinic(ctx, tx, clinic); err != nil {
		return ids.ID{}, err
	}
	id := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at)
		VALUES ($1, $2, 'BUILDING', $3, 'seed', now())`, id, clinic, "clinics/"+clinic.String()+"/exports/"+id.String()+"/")
	return id, err
}

// seedOperator inserts a console operator for a record to refer to; the suite's rollback removes it.
func seedOperator(ctx context.Context, tx pgx.Tx) (ids.ID, error) {
	id := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO tenancy.operator (operator_id, subject, display_name, status, created_at)
		VALUES ($1, $2, 'Seed Operator', 'ACTIVE', now())`, id, "seed-"+id.String())
	return id, err
}

// seedPlan inserts a plan for a subscription item to refer to; the suite's rollback removes it.
func seedPlan(ctx context.Context, tx pgx.Tx) (ids.ID, error) {
	op, err := seedOperator(ctx, tx)
	if err != nil {
		return ids.ID{}, err
	}
	id := ids.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO tenancy.plan (plan_id, name, kind, period, price_minor, active, changed_by, changed_at)
		VALUES ($1, 'Seed plan', 'PLATFORM', 'MONTHLY', 100, true, $2, now())`, id, op)
	return id, err
}

// seedInvoice inserts an issued invoice of the clinic and returns its id.
func seedInvoice(ctx context.Context, tx pgx.Tx, clinic ids.ID) (ids.ID, error) {
	if err := seedClinic(ctx, tx, clinic); err != nil {
		return ids.ID{}, err
	}
	op, err := seedOperator(ctx, tx)
	if err != nil {
		return ids.ID{}, err
	}
	id := ids.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, number, status, total_minor, issue_date, due_date, issued_by, created_at)
		VALUES ($1, $2, '2026-12-01', '2027-01-01', $3, 'ISSUED', 100, '2026-12-01', '2026-12-08', $4, now())`,
		id, clinic, "SEED-INV-"+id.String(), op)
	return id, err
}

// seedDraft inserts a draft invoice of the clinic, the only kind that takes lines.
func seedDraft(ctx context.Context, tx pgx.Tx, clinic ids.ID) (ids.ID, error) {
	if err := seedClinic(ctx, tx, clinic); err != nil {
		return ids.ID{}, err
	}
	id := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, created_at)
		VALUES ($1, $2, '2026-12-01', '2027-01-01', 'DRAFT', 100, now())`, id, clinic)
	return id, err
}

// seedStaffUser inserts a staff member for a membership to refer to. The row has no clinic, so the
// suite's rollback is what removes it.
func seedStaffUser(ctx context.Context, tx pgx.Tx) (ids.ID, error) {
	id := ids.New()
	_, err := tx.Exec(ctx, `
		INSERT INTO identity.staff_user (id, keycloak_sub, email_hash, email_enc, display_name, status)
		VALUES ($1, $2, $3, '\x00', 'Seed User', 'ACTIVE')`,
		id, "seed-"+id.String(), seedHash())
	return id, err
}

// seedHash is 32 bytes of random: the stand-in for a keyed hash, which the database only checks
// for length.
func seedHash() []byte {
	h := make([]byte, 32)
	_, _ = rand.Read(h)
	return h
}

// seedPayment inserts an open payment of the clinic with a fee of 1000 shillings.
func seedPayment(ctx context.Context, tx pgx.Tx, clinic ids.ID) (ids.ID, error) {
	id := ids.New()
	_, err := tx.Exec(ctx, `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor)
VALUES ($1, $2, $3, 'AP234567', 100000)`, id, clinic, ids.New())
	return id, err
}

// seedAttempt inserts a typed code in review on a new payment.
func seedAttempt(ctx context.Context, tx pgx.Tx, clinic ids.ID) (ids.ID, error) {
	p, err := seedPayment(ctx, tx, clinic)
	if err != nil {
		return ids.ID{}, err
	}
	id := ids.New()
	_, err = tx.Exec(ctx, `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor)
VALUES ($1, $2, $3, 'MPESA_PAYBILL_MANUAL', 'IN_REVIEW', 100000)`, id, p, clinic)
	return id, err
}
