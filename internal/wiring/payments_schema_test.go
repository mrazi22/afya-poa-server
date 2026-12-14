package wiring_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// These tests are about the payments schema itself: what the database refuses whoever writes, and what each login
// role may touch. They run as the database owner and switch to app_role or console_role the way the real logins
// would. The use cases' tests are in internal/payments.

const foreignKeyViolation = "23503"

func TestThePaymentsSchemaRefusesRowsThatBreakItsInvariants(t *testing.T) {
	pool, _ := migratedPool(t)
	a, b := ids.New(), ids.New()
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		payA, err := seedPayment(ctx, tx, a) // reference AP234567, fee 1000 shillings
		if err != nil {
			t.Fatal(err)
		}
		payB, err := seedPayment(ctx, tx, b)
		if err != nil {
			t.Fatal(err)
		}
		review := func(clinic, payment ids.ID, extra string, id ids.ID) (string, []any) {
			return `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor` + extra + `) VALUES ($1, $2, $3, 'MPESA_PAYBILL_MANUAL', 'IN_REVIEW', 100000`, []any{id, payment, clinic}
		}
		// A live review on payA, so that a second one clashes.
		sql, args := review(a, payA, "", ids.New())
		if _, err := tx.Exec(ctx, sql+`)`, args...); err != nil {
			t.Fatal(err)
		}
		// A prompt of clinic A holding a code, with its duplicate refund; a receipt and a callback to clash with.
		const payment = `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor, amount_paid_minor, currency, status, confirmed_at)`
		dup := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, provider_ref) VALUES ($1, $2, $3, 'MPESA_STK', 'SENT', 100000, 'QGH7K2L9XP')`, dup, payA, a); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payments.refund (id, payment_id, clinic_id, attempt_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, $4, 100000, 'DUPLICATE', 'system')`, ids.New(), payA, a, dup); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'AP-SEED-2026-000001')`, ids.New(), payA, a); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO payments.provider_callback (id, clinic_id, provider, kind, body_enc, body_sha256) VALUES ($1, $2, 'daraja', 'stk', '\x00', '\x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20')`, ids.New(), a); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			sql  string
			args []any
			code string
		}{
			{"a fee with cents", `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor) VALUES ($1, $2, $3, 'AP345678', 100050)`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"a reference of the wrong shape", `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor) VALUES ($1, $2, $3, 'AP0O1I23', 100000)`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"a currency that is not shillings", payment + ` VALUES ($1, $2, $3, 'AP345678', 100000, 0, 'USD', 'OPEN', NULL)`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"a status that does not exist", payment + ` VALUES ($1, $2, $3, 'AP345678', 100000, 0, 'KES', 'DONE', NULL)`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"confirmed without a confirmation time", payment + ` VALUES ($1, $2, $3, 'AP345678', 100000, 100000, 'KES', 'CONFIRMED', NULL)`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"a confirmation time on an open payment", payment + ` VALUES ($1, $2, $3, 'AP345678', 100000, 0, 'KES', 'OPEN', now())`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"confirmed while still short", payment + ` VALUES ($1, $2, $3, 'AP345678', 100000, 0, 'KES', 'CONFIRMED', now())`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"a negative amount paid", payment + ` VALUES ($1, $2, $3, 'AP345678', 100000, -1, 'KES', 'OPEN', NULL)`, []any{ids.New(), a, ids.New()}, checkViolation},
			{"two payments for one consult", `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor) VALUES ($1, $2, (SELECT consult_id FROM payments.payment WHERE id = $3), 'AP345678', 100000)`, []any{ids.New(), a, payA}, uniqueViolation},
			{"a reference that is already a clinic's", `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor) VALUES ($1, $2, $3, 'AP234567', 100000)`, []any{ids.New(), a, ids.New()}, uniqueViolation},

			{"a waiver that takes money", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor) VALUES ($1, $2, $3, 'WAIVED', 'CREATED', 100)`, []any{ids.New(), payA, a}, checkViolation},
			{"a typed code that is a prompt state", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor) VALUES ($1, $2, $3, 'MPESA_PAYBILL_MANUAL', 'SENT', 100)`, []any{ids.New(), payA, a}, checkViolation},
			{"a prompt in review", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor) VALUES ($1, $2, $3, 'MPESA_STK', 'IN_REVIEW', 100)`, []any{ids.New(), payA, a}, checkViolation},
			{"a code of the wrong shape", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, provider_ref) VALUES ($1, $2, $3, 'MPESA_STK', 'FAILED', 100, 'abc')`, []any{ids.New(), payA, a}, checkViolation},
			{"a phone that is not Kenyan", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, payer_phone) VALUES ($1, $2, $3, 'MPESA_STK', 'FAILED', 100, '+441234567890')`, []any{ids.New(), payA, a}, checkViolation},
			{"two codes in review for one payment", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor) VALUES ($1, $2, $3, 'BANK_PAYBILL_MANUAL', 'IN_REVIEW', 100)`, []any{ids.New(), payA, a}, uniqueViolation},
			{"two live prompts for one payment", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor) VALUES ($1, $2, $3, 'MPESA_STK', 'CREATED', 100)`, []any{ids.New(), payA, a}, uniqueViolation},
			{"a code another live attempt of the clinic holds", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, provider_ref) VALUES ($1, $2, $3, 'MPESA_PAYBILL_MANUAL', 'SUCCEEDED', 100, 'QGH7K2L9XP')`, []any{ids.New(), payA, a}, uniqueViolation},
			{"an attempt of one clinic on another's payment", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor) VALUES ($1, $2, $3, 'MPESA_PAYBILL_MANUAL', 'IN_REVIEW', 100)`, []any{ids.New(), payA, b}, foreignKeyViolation},

			{"a refund of nothing", `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, 0, 'TECH_FAILURE', 'system')`, []any{ids.New(), payA, a}, checkViolation},
			{"a refund for a reason that does not exist", `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, 100, 'BORED', 'system')`, []any{ids.New(), payA, a}, checkViolation},
			{"a refund requested by nobody in particular", `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, 100, 'TECH_FAILURE', 'bob')`, []any{ids.New(), payA, a}, checkViolation},
			{"a duplicate refund with no attempt", `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, 100, 'DUPLICATE', 'system')`, []any{ids.New(), payA, a}, checkViolation},
			{"a second refund of one duplicate", `INSERT INTO payments.refund (id, payment_id, clinic_id, attempt_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, $4, 100000, 'DUPLICATE', 'system')`, []any{ids.New(), payA, a, dup}, uniqueViolation},
			{"a refund of one clinic on another's payment", `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, requested_by) VALUES ($1, $2, $3, 100, 'TECH_FAILURE', 'system')`, []any{ids.New(), payA, b}, foreignKeyViolation},

			{"a receipt number of the wrong shape", `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'RECEIPT-1')`, []any{ids.New(), payB, b}, checkViolation},
			{"a second receipt for one payment", `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'AP-SEED-2026-000002')`, []any{ids.New(), payA, a}, uniqueViolation},
			{"a receipt number already used in the clinic", `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'AP-SEED-2026-000001')`, []any{ids.New(), payA, a}, uniqueViolation},
			{"a counter that starts below one", `INSERT INTO payments.receipt_counter (clinic_id, next_number) VALUES ($1, 0)`, []any{ids.New()}, checkViolation},

			{"a history line by a stranger", `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) VALUES ($1, $2, 'created', 'root')`, []any{a, payA}, checkViolation},
			{"a history line of a type that is not a code", `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) VALUES ($1, $2, 'Bad Type', 'system')`, []any{a, payA}, checkViolation},

			{"a receipt code that is too short", `INSERT INTO payments.clinic_settings (clinic_id, receipt_code) VALUES ($1, 'ab')`, []any{ids.New()}, checkViolation},
			{"a callback hash of the wrong length", `INSERT INTO payments.clinic_settings (clinic_id, receipt_code, callback_token_hash) VALUES ($1, 'ABC', '\x0102')`, []any{ids.New()}, checkViolation},
			{"a callback body hash of the wrong length", `INSERT INTO payments.provider_callback (id, clinic_id, provider, kind, body_enc, body_sha256) VALUES ($1, $2, 'daraja', 'stk', '\x00', '\x01')`, []any{ids.New(), a}, checkViolation},
			{"the same callback body twice at a clinic", `INSERT INTO payments.provider_callback (id, clinic_id, provider, kind, body_enc, body_sha256) VALUES ($1, $2, 'daraja', 'stk', '\x00', '\x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20')`, []any{ids.New(), a}, uniqueViolation},
			{"a callback marked processed with no outcome", `INSERT INTO payments.provider_callback (id, clinic_id, provider, kind, body_enc, body_sha256, processed_at) VALUES ($1, $2, 'daraja', 'stk', '\x00', '\x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f21', now())`, []any{ids.New(), a}, checkViolation},
		} {
			if got := pgCode(try(ctx, tx, tc.sql, tc.args...)); got != tc.code {
				t.Errorf("%s: code %q, want %q", tc.name, got, tc.code)
			}
		}

		// The same consult, reference and code at another clinic are that clinic's own business: no clash.
		for _, tc := range []struct {
			name string
			sql  string
			args []any
		}{
			{"the same consult and reference at another clinic", `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor) VALUES ($1, $2, (SELECT consult_id FROM payments.payment WHERE id = $3), 'AP234567', 100000)`, []any{ids.New(), ids.New(), payA}},
			{"the same code at another clinic", `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, provider_ref) VALUES ($1, $2, $3, 'MPESA_PAYBILL_MANUAL', 'SUCCEEDED', 100, 'QGH7K2L9XP')`, []any{ids.New(), payB, b}},
			{"the same receipt number at another clinic", `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'AP-SEED-2026-000001')`, []any{ids.New(), payB, b}},
		} {
			if err := try(ctx, tx, tc.sql, tc.args...); err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	})
}

// The API's login can write what taking a payment needs and nothing that rewrites the record: history, receipts and
// the callback inbox keep what they were given, nothing is deleted, and the console has no part in it.
func TestThePaymentsPrivilegesKeepTheRecordOfMoneyAppendOnly(t *testing.T) {
	pool, _ := migratedPool(t)
	a, b := ids.New(), ids.New()
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		for _, clinic := range []ids.ID{a, b} {
			p, err := seedPayment(ctx, tx, clinic)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payments.receipt (id, payment_id, clinic_id, number) VALUES ($1, $2, $3, 'AP-SEED-2026-000001')`, ids.New(), p, clinic); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) VALUES ($1, $2, 'created', 'system')`, clinic, p); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO payments.provider_callback (id, clinic_id, provider, kind, body_enc, body_sha256) VALUES ($1, $2, 'daraja', 'stk', '\x00', $3)`, ids.New(), clinic, seedHash()); err != nil {
				t.Fatal(err)
			}
		}
		actAs(t, ctx, tx, "app_role", a)

		for _, sql := range []string{
			`DELETE FROM payments.payment`,
			`DELETE FROM payments.attempt`,
			`DELETE FROM payments.refund`,
			`DELETE FROM payments.receipt`,
			`DELETE FROM payments.payment_event`,
			`DELETE FROM payments.provider_callback`,
			`DELETE FROM payments.receipt_counter`,
			`DELETE FROM payments.clinic_settings`,
			`TRUNCATE payments.payment CASCADE`,
			`UPDATE payments.payment_event SET type = 'edited'`,
			`UPDATE payments.receipt SET number = 'AP-SEED-2026-000009'`,
			`UPDATE payments.receipt SET payment_id = payment_id`,
			`UPDATE payments.provider_callback SET body_enc = '\x01'`,
			`UPDATE payments.provider_callback SET body_sha256 = NULL`,
		} {
			if got := pgCode(try(ctx, tx, sql)); got != insufficientPrivilege {
				t.Errorf("%s: code %q, want %q (permission denied)", sql, got, insufficientPrivilege)
			}
		}
		// What the use cases do is allowed, in the clinic of the session.
		for _, sql := range []string{
			`UPDATE payments.payment SET amount_paid_minor = 100 WHERE status = 'OPEN'`,
			`UPDATE payments.provider_callback SET processed_at = now(), outcome = 'seen'`,
			`INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) SELECT clinic_id, id, 'noted', 'system' FROM payments.payment`,
		} {
			if err := try(ctx, tx, sql); err != nil {
				t.Errorf("%s: %v", sql, err)
			}
		}
		// A row cannot be moved to another clinic, nor written there.
		if got := pgCode(try(ctx, tx, `UPDATE payments.payment SET clinic_id = $1`, b)); got != insufficientPrivilege {
			t.Errorf("moving a payment to another clinic: code %q", got)
		}
		if got := pgCode(try(ctx, tx, `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) SELECT $1, id, 'noted', 'system' FROM payments.payment`, b)); got != insufficientPrivilege {
			t.Errorf("writing a history line into another clinic: code %q", got)
		}
		// The session sees its own clinic's rows only.
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM payments.payment`).Scan(&n); err != nil || n != 1 {
			t.Errorf("the session sees %d payments, want its own 1: %v", n, err)
		}
	})
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		actAs(t, ctx, tx, "console_role", ids.ID{})
		for _, sql := range []string{`SELECT * FROM payments.payment`, `SELECT * FROM payments.receipt`, `INSERT INTO payments.outbox (clinic_id, type, payload) VALUES (gen_random_uuid(), 'x', '{}')`} {
			if got := pgCode(try(ctx, tx, sql)); got != insufficientPrivilege {
				t.Errorf("console: %s: code %q, want permission denied", sql, got)
			}
		}
	})
}
