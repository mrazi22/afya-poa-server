package payments_test

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/payments"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

func TestCreatingAPaymentIsIdempotentPerConsultAndRefusesAnotherFee(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	ctx := as(clinic, principal.System)
	consult := ids.New()
	create := func(fee int64) (ids.ID, error) {
		var id ids.ID
		err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
			var err error
			id, err = e.mod.Payments().CreateForConsult(ctx, tx, payments.CreatePaymentInput{ConsultID: consult, Amount: shillings(t, fee)})
			return err
		})
		return id, err
	}
	first, err := create(1500)
	if err != nil {
		t.Fatal(err)
	}
	again, err := create(1500)
	if err != nil || again != first {
		t.Fatalf("a repeat: %v, %v (want %v)", again, err, first)
	}
	if _, err := create(2000); !errors.Is(err, payments.ErrAmountChanged) {
		t.Errorf("another fee: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM payments.payment WHERE clinic_id = $1`, clinic); n != 1 {
		t.Errorf("%d payments for one consult", n)
	}
	if e.outbox(t, clinic, "payment.created") != 1 {
		t.Error("a repeat announced the payment again")
	}
	st, err := e.mod.Payments().StatusForConsult(ctx, consult)
	if err != nil || st.PaymentID != first || st.Status != payments.StatusOpen || st.Due.Minor() != 150000 || !st.Paid.IsZero() {
		t.Errorf("status %+v, %v", st, err)
	}
	if len(st.Reference) != 8 || st.Reference[:2] != "AP" {
		t.Errorf("reference %q", st.Reference)
	}
	if _, err := e.mod.Payments().StatusForConsult(ctx, ids.New()); !errors.Is(err, payments.ErrNotFound) {
		t.Errorf("a consult with no payment: %v", err)
	}
}

func TestACreatedPaymentRollsBackWithTheConsultTransaction(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	ctx := as(clinic, principal.System)
	consult := ids.New()
	boom := errors.New("the consult could not be saved")
	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		if _, err := e.mod.Payments().CreateForConsult(ctx, tx, payments.CreatePaymentInput{ConsultID: consult, Amount: shillings(t, 700)}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM payments.payment WHERE clinic_id = $1`, clinic); n != 0 || e.outbox(t, clinic, "payment.created") != 0 {
		t.Errorf("a payment or event survived the rollback: %d", n)
	}
}

func TestOnlyWholeShillingsAndKenyanMoneyMakeAPayment(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	ctx := as(clinic, principal.System)
	// 10.50 shillings is 1050 minor units, which is not a whole number of shillings.
	frac, err := money.New(1050, money.KES)
	if err != nil {
		t.Fatal(err)
	}
	err = tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		_, err := e.mod.Payments().CreateForConsult(ctx, tx, payments.CreatePaymentInput{ConsultID: ids.New(), Amount: frac})
		return err
	})
	if !errors.Is(err, payments.ErrNotWholeShillings) {
		t.Errorf("a fee with cents: %v", err)
	}
	if err := tenant.InTx(context.Background(), e.app, func(pgx.Tx) error { return nil }); err == nil {
		t.Error("a transaction without a clinic was accepted")
	}
	noClinic := principal.With(context.Background(), principal.Principal{Kind: principal.System})
	err = tenant.InTx(as(clinic, principal.System), e.app, func(tx pgx.Tx) error {
		_, err := e.mod.Payments().CreateForConsult(noClinic, tx, payments.CreatePaymentInput{ConsultID: ids.New(), Amount: shillings(t, 10)})
		return err
	})
	if !errors.Is(err, payments.ErrNoClinic) {
		t.Errorf("a context without a clinic: %v", err)
	}
}

func TestAFreeFollowUpIsWaivedThroughTheSameConfirmationWithoutAReceipt(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	free, consult := e.newPayment(t, clinic, 0)
	paid, _ := e.newPayment(t, clinic, 500)
	var told []payments.ConfirmedPayment
	e.mod.OnPaymentConfirmed(func(_ context.Context, _ db.DBTX, p payments.ConfirmedPayment) error {
		told = append(told, p)
		return nil
	})
	ctx := as(clinic, principal.System)
	waive := func(id ids.ID) error {
		return tenant.InTx(ctx, e.app, func(tx pgx.Tx) error { return e.mod.Payments().Waive(ctx, tx, id) })
	}
	// A fee that is due cannot be waived, and a caller that ignores the refusal and commits anyway leaves no
	// attempt behind: the refusal comes before anything is written.
	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		if err := e.mod.Payments().Waive(ctx, tx, paid); !errors.Is(err, payments.ErrNotZeroFee) {
			t.Errorf("waiving a fee: %v", err)
		}
		return nil // commit regardless
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `SELECT count(*) FROM payments.attempt WHERE payment_id = $1`, paid); n != 0 {
		t.Errorf("a refused waiver left %d attempts", n)
	}
	if err := waive(free); err != nil {
		t.Fatal(err)
	}
	if p := e.payment(t, free); p.Status != "CONFIRMED" || p.PaidMinor != 0 || !p.Confirmed {
		t.Errorf("payment %+v", p)
	}
	if len(told) != 1 || !told[0].Waived || told[0].Receipt != "" || told[0].ConsultID != consult {
		t.Errorf("the consult module was told %+v", told)
	}
	if len(e.receipts(t, clinic)) != 0 {
		t.Error("a waiver was given a receipt")
	}
	if e.facts(t, clinic, "waived") != 1 || e.facts(t, clinic, "confirmed") != 0 {
		t.Error("the waiver was not recorded as a waiver")
	}
	if e.outbox(t, clinic, "payment.confirmed") != 1 || e.outbox(t, clinic, "receipt.issued") != 0 {
		t.Error("the waiver's events are wrong")
	}
	// Waiving again changes nothing.
	if err := waive(free); err != nil || e.count(t, `SELECT count(*) FROM payments.attempt WHERE payment_id = $1`, free) != 1 {
		t.Errorf("a second waiver: %v", err)
	}
	// A patient cannot waive anything.
	pctx := as(clinic, principal.Patient)
	err = tenant.InTx(pctx, e.app, func(tx pgx.Tx) error { return e.mod.Payments().Waive(pctx, tx, free) })
	if !errors.Is(err, payments.ErrNoActor) {
		t.Errorf("a patient waived: %v", err)
	}
}

func TestCancellingTakesOnlyShortReasonCodesAndLeavesPaidConsultsAlone(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, consult := e.newPayment(t, clinic, 500)
	ctx := as(clinic, principal.System)
	cancel := func(c ids.ID, why string) error {
		return tenant.InTx(ctx, e.app, func(tx pgx.Tx) error { return e.mod.Payments().CancelOpenForConsult(ctx, tx, c, why) })
	}
	for _, why := range []string{"", "Expired", "has space", "a;drop", "this_reason_is_much_too_long_to_be_a_short_code_at_all"} {
		if err := cancel(consult, why); !errors.Is(err, payments.ErrBadReason) {
			t.Errorf("reason %q: %v", why, err)
		}
	}
	if err := cancel(ids.New(), "expired"); err != nil {
		t.Errorf("a consult with no payment: %v", err)
	}
	// Pay it, then cancel: nothing changes.
	cctx, _ := admin(clinic)
	if _, err := e.confirm(cctx, payment, e.review(t, clinic, payment, 500, "QGH7K2L9XP"), 500, ""); err != nil {
		t.Fatal(err)
	}
	before := e.payment(t, payment)
	if err := cancel(consult, "expired"); err != nil {
		t.Fatal(err)
	}
	if after := e.payment(t, payment); after != before {
		t.Errorf("cancelling a paid payment changed it: %+v -> %+v", before, after)
	}
	// An open payment is cancelled, with a history line carrying the reason, and cancelling twice is fine.
	open, openConsult := e.newPayment(t, clinic, 500)
	if err := cancel(openConsult, "expired"); err != nil {
		t.Fatal(err)
	}
	if err := cancel(openConsult, "expired"); err != nil {
		t.Errorf("cancelling twice: %v", err)
	}
	if p := e.payment(t, open); p.Status != "CANCELLED" {
		t.Errorf("payment %s", p.Status)
	}
	if n := e.count(t, `SELECT count(*) FROM payments.payment_event WHERE payment_id = $1 AND type = 'cancelled' AND data ->> 'reason' = 'expired'`, open); n != 1 {
		t.Errorf("%d cancellation history lines", n)
	}
}

func TestAnOverpaymentRefundThatWouldPassTheAmountPaidRollsBackTheConfirmation(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	cctx, _ := admin(clinic)
	seedRefund := func(payment ids.ID, minor int64, status string) {
		t.Helper()
		if _, err := e.owner.Exec(context.Background(), `INSERT INTO payments.refund (id, payment_id, clinic_id, amount_minor, reason, status, requested_by)
VALUES ($1, $2, $3, $4, 'TECH_FAILURE', $5, 'system')`, ids.New(), payment, clinic, minor, status); err != nil {
			t.Fatal(err)
		}
	}
	// The fee is 1000 and 1500 arrives, so 500 is owed back: the limit is the 1500 paid.
	// Refunds already live for 1100 would make 1600: refused, and nothing of the confirmation survives.
	over, _ := e.newPayment(t, clinic, 1000)
	seedRefund(over, 110000, "REQUESTED")
	attempt := e.review(t, clinic, over, 1500, "QGH7K2L9XP")
	if _, err := e.confirm(cctx, over, attempt, 1500, ""); !errors.Is(err, payments.ErrRefundTooLarge) {
		t.Fatalf("a refund past the amount paid: %v", err)
	}
	if p := e.payment(t, over); p.Status != "OPEN" || p.PaidMinor != 0 || e.attemptStatus(t, attempt) != "IN_REVIEW" || len(e.receipts(t, clinic)) != 0 {
		t.Errorf("the refused confirmation left %+v", p)
	}
	// Exactly up to the limit is allowed: 1000 live plus 500 owed is the 1500 paid.
	ok, _ := e.newPayment(t, clinic, 1000)
	seedRefund(ok, 100000, "APPROVED")
	if _, err := e.confirm(cctx, ok, e.review(t, clinic, ok, 1500, "QGH7K2L9XQ"), 1500, ""); err != nil {
		t.Errorf("a refund exactly up to the amount paid: %v", err)
	}
	// A rejected refund no longer counts against the limit.
	rej, _ := e.newPayment(t, clinic, 1000)
	seedRefund(rej, 110000, "REJECTED")
	if _, err := e.confirm(cctx, rej, e.review(t, clinic, rej, 1500, "QGH7K2L9XR"), 1500, ""); err != nil {
		t.Errorf("a rejected refund counted against the limit: %v", err)
	}
}

// scripted gives out the same bytes again and again, so the references it makes are the same again and again.
type cycle struct{ b []byte }

func (c cycle) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = c.b[i%len(c.b)]
	}
	return len(p), nil
}

func TestAReferenceThatIsTakenIsReplacedByAnotherAndGivenUpAfterFiveTries(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	ctx := as(clinic, principal.System)
	fixed := []byte("0123456789abcdef") // the same sixteen bytes make the same reference
	create := func() (ids.ID, error) {
		var id ids.ID
		err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
			var err error
			id, err = e.mod.Payments().CreateForConsult(ctx, tx, payments.CreatePaymentInput{ConsultID: ids.New(), Amount: shillings(t, 700)})
			return err
		})
		return id, err
	}
	e.svc.Rand = cycle{fixed}
	if _, err := create(); err != nil {
		t.Fatal(err)
	}
	// The same bytes again: the reference is taken, and the module asks for another.
	e.svc.Rand = io.MultiReader(bytes.NewReader(fixed), crand.Reader)
	second, err := create()
	if err != nil {
		t.Fatalf("a taken reference was not replaced: %v", err)
	}
	if n := e.count(t, `SELECT count(DISTINCT reference) FROM payments.payment WHERE clinic_id = $1`, clinic); n != 2 {
		t.Errorf("%d distinct references for two payments", n)
	}
	_ = second
	// A source that only ever gives the same reference is given up on, with an error and nothing written.
	e.svc.Rand = cycle{fixed}
	if _, err := create(); err == nil {
		t.Error("a payment was made though every reference was taken")
	}
	if n := e.count(t, `SELECT count(*) FROM payments.payment WHERE clinic_id = $1`, clinic); n != 2 {
		t.Errorf("%d payments", n)
	}
}
