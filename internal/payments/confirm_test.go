package payments_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/payments"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

var receiptShape = regexp.MustCompile(`^AP-C[0-9A-F]{4}-20[0-9]{2}-[0-9]{6}$`)

func TestAFullPaymentIsConfirmedWithItsReceiptHistoryAuditEntryAndEventsInOneTransaction(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, consult := e.newPayment(t, clinic, 1500)
	attempt := e.review(t, clinic, payment, 1500, "QGH7K2L9XP")

	var told []payments.ConfirmedPayment
	e.mod.OnPaymentConfirmed(func(ctx context.Context, q db.DBTX, p payments.ConfirmedPayment) error {
		// The handler runs inside the confirming transaction: it sees the payment as already confirmed.
		var status string
		if err := q.QueryRow(ctx, `SELECT status FROM payments.payment WHERE id = $1`, p.PaymentID).Scan(&status); err != nil || status != "CONFIRMED" {
			t.Errorf("inside the handler the payment is %q, %v", status, err)
		}
		told = append(told, p)
		return nil
	})

	ctx, staff := admin(clinic)
	res, err := e.confirm(ctx, payment, attempt, 1500, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != domain.OutcomeConfirmed || res.Receipt == nil || !receiptShape.MatchString(res.Receipt.Number) || res.Receipt.Number[len(res.Receipt.Number)-6:] != "000001" {
		t.Fatalf("result %+v", res)
	}
	if p := e.payment(t, payment); p.Status != "CONFIRMED" || p.PaidMinor != 150000 || !p.Confirmed {
		t.Errorf("payment %+v", p)
	}
	var by *string
	var status, code string
	if err := e.owner.QueryRow(context.Background(), `SELECT status, provider_ref, decided_by::text FROM payments.attempt WHERE id = $1`, attempt).Scan(&status, &code, &by); err != nil {
		t.Fatal(err)
	}
	if status != "SUCCEEDED" || code != "QGH7K2L9XP" || by == nil || *by != staff.String() {
		t.Errorf("attempt %s %s decided by %v, want staff %s", status, code, by, staff)
	}
	if len(told) != 1 || told[0].ConsultID != consult || told[0].Receipt != res.Receipt.Number || told[0].Waived || told[0].Paid.Minor() != 150000 {
		t.Errorf("the consult module was told %+v", told)
	}
	if got := e.receipts(t, clinic); len(got) != 1 || got[0] != res.Receipt.Number {
		t.Errorf("receipts %v", got)
	}
	for typ, want := range map[string]int{"payment.created": 1, "payment.confirmed": 1, "receipt.issued": 1, "payment.partial": 0, "refund.requested": 0} {
		if got := e.outbox(t, clinic, typ); got != want {
			t.Errorf("outbox %s: %d, want %d", typ, got, want)
		}
	}
	if got := e.facts(t, clinic, "confirmed"); got != 1 {
		t.Errorf("facts recorded for the confirmation: %d", got)
	}
	var actor string
	if err := e.owner.QueryRow(context.Background(), `SELECT actor FROM payments.payment_event WHERE payment_id = $1 AND type = 'succeeded'`, payment).Scan(&actor); err != nil || actor != "admin:"+staff.String() {
		t.Errorf("history actor %q, %v", actor, err)
	}
}

func TestConfirmingTheSameAttemptAgainChangesNothingAndAnnouncesNothing(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	attempt := e.review(t, clinic, payment, 1000, "QGH7K2L9XP")
	ctx, _ := admin(clinic)
	first, err := e.confirm(ctx, payment, attempt, 1000, "QGH7K2L9XP")
	if err != nil {
		t.Fatal(err)
	}
	before := e.payment(t, payment)
	for i := 0; i < 3; i++ {
		again, err := e.confirm(ctx, payment, attempt, 1000, "QGH7K2L9XP")
		if err != nil || again.Outcome != domain.OutcomeRepeat || again.Receipt != nil {
			t.Fatalf("repeat %d: %+v, %v", i, again, err)
		}
	}
	if after := e.payment(t, payment); after != before {
		t.Errorf("a repeat changed the payment: %+v -> %+v", before, after)
	}
	if got := e.receipts(t, clinic); len(got) != 1 || got[0] != first.Receipt.Number {
		t.Errorf("receipts %v", got)
	}
	if e.outbox(t, clinic, "payment.confirmed") != 1 || e.facts(t, clinic, "confirmed") != 1 {
		t.Error("a repeat announced or recorded again")
	}
}

func TestAShortPaymentStaysOpenAndTheBalanceCompletesItWithOneReceipt(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	ctx, _ := admin(clinic)

	first := e.review(t, clinic, payment, 400, "AAAAAAAAA1")
	res, err := e.confirm(ctx, payment, first, 400, "")
	if err != nil || res.Outcome != domain.OutcomePartial || res.Receipt != nil {
		t.Fatalf("first: %+v, %v", res, err)
	}
	if p := e.payment(t, payment); p.Status != "OPEN" || p.PaidMinor != 40000 || p.Confirmed {
		t.Errorf("after the short payment: %+v", p)
	}
	if len(e.receipts(t, clinic)) != 0 || e.outbox(t, clinic, "payment.partial") != 1 || e.outbox(t, clinic, "payment.confirmed") != 0 {
		t.Error("a short payment issued a receipt or announced a confirmation")
	}

	second := e.review(t, clinic, payment, 600, "AAAAAAAAA2")
	res, err = e.confirm(ctx, payment, second, 600, "")
	if err != nil || res.Outcome != domain.OutcomeConfirmed || res.Receipt == nil {
		t.Fatalf("second: %+v, %v", res, err)
	}
	if p := e.payment(t, payment); p.Status != "CONFIRMED" || p.PaidMinor != 100000 {
		t.Errorf("after the balance: %+v", p)
	}
	if len(e.receipts(t, clinic)) != 1 {
		t.Errorf("receipts %v", e.receipts(t, clinic))
	}
}

func TestMoreThanTheFeeConfirmsAndTheSurplusIsRequestedBack(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	attempt := e.review(t, clinic, payment, 1200, "QGH7K2L9XP")
	ctx, _ := admin(clinic)
	if res, err := e.confirm(ctx, payment, attempt, 1200, ""); err != nil || res.Outcome != domain.OutcomeConfirmed {
		t.Fatalf("%+v, %v", res, err)
	}
	var minor int64
	var reason, status, by string
	if err := e.owner.QueryRow(context.Background(), `SELECT amount_minor, reason, status, requested_by FROM payments.refund WHERE payment_id = $1`, payment).Scan(&minor, &reason, &status, &by); err != nil {
		t.Fatalf("no refund: %v", err)
	}
	if minor != 20000 || reason != "OVERPAYMENT" || status != "REQUESTED" || by != "system" {
		t.Errorf("refund %d %s %s %s", minor, reason, status, by)
	}
	if e.outbox(t, clinic, "refund.requested") != 1 || e.facts(t, clinic, "refund") != 1 {
		t.Error("the refund request was not announced and recorded")
	}
}

func TestASecondSuccessOnAPaidConsultIsADuplicateWithARefundAndNoSecondReceipt(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	ctx, _ := admin(clinic)
	manual := e.review(t, clinic, payment, 1000, "QGH7K2L9XP")
	prompt := e.attempt(t, clinic, payment, "MPESA_STK", "SENT", 100000, "")
	if _, err := e.confirm(ctx, payment, manual, 1000, ""); err != nil {
		t.Fatal(err)
	}
	before := e.payment(t, payment)

	res, err := e.confirm(ctx, payment, prompt, 1000, "ZZ12ZZ12ZZ")
	if err != nil || res.Outcome != domain.OutcomeDuplicate || res.Receipt != nil {
		t.Fatalf("%+v, %v", res, err)
	}
	if after := e.payment(t, payment); after.PaidMinor != before.PaidMinor || after.Status != "CONFIRMED" || after.Version != before.Version {
		t.Errorf("the duplicate changed the payment: %+v -> %+v", before, after)
	}
	if got := e.attemptStatus(t, prompt); got != "DUPLICATE" {
		t.Errorf("attempt is %s", got)
	}
	var minor int64
	var reason string
	var attempt *string
	if err := e.owner.QueryRow(context.Background(), `SELECT amount_minor, reason, attempt_id::text FROM payments.refund WHERE payment_id = $1`, payment).Scan(&minor, &reason, &attempt); err != nil {
		t.Fatalf("no refund: %v", err)
	}
	if minor != 100000 || reason != "DUPLICATE" || attempt == nil || *attempt != prompt.String() {
		t.Errorf("refund %d %s %v", minor, reason, attempt)
	}
	if len(e.receipts(t, clinic)) != 1 || e.outbox(t, clinic, "payment.duplicate_detected") != 1 || e.outbox(t, clinic, "payment.confirmed") != 1 {
		t.Error("receipts or events are wrong after a duplicate")
	}
	// The same duplicate again is a repeat: no second refund.
	if res, err := e.confirm(ctx, payment, prompt, 1000, "ZZ12ZZ12ZZ"); err == nil && res.Outcome == domain.OutcomeDuplicate {
		t.Error("a duplicate was applied twice")
	}
	if n := e.count(t, `SELECT count(*) FROM payments.refund WHERE payment_id = $1`, payment); n != 1 {
		t.Errorf("%d refunds", n)
	}
}

// T2: fifty callers confirm one payment at once, through one attempt: one success, the rest repeats.
func TestFiftySimultaneousConfirmsOfOneAttemptMakeExactlyOneSuccess(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	attempt := e.review(t, clinic, payment, 1000, "QGH7K2L9XP")
	var handled atomic.Int32
	e.mod.OnPaymentConfirmed(func(context.Context, db.DBTX, payments.ConfirmedPayment) error { handled.Add(1); return nil })

	var wg sync.WaitGroup
	var confirmed, repeats, other atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, _ := admin(clinic)
			res, err := e.confirm(ctx, payment, attempt, 1000, "")
			switch {
			case err != nil:
				t.Errorf("a confirm failed: %v", err)
				other.Add(1)
			case res.Outcome == domain.OutcomeConfirmed:
				confirmed.Add(1)
			case res.Outcome == domain.OutcomeRepeat:
				repeats.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	if confirmed.Load() != 1 || repeats.Load() != 49 || other.Load() != 0 || handled.Load() != 1 {
		t.Errorf("confirmed %d, repeats %d, other %d, handler %d", confirmed.Load(), repeats.Load(), other.Load(), handled.Load())
	}
	if p := e.payment(t, payment); p.PaidMinor != 100000 || p.Status != "CONFIRMED" || len(e.receipts(t, clinic)) != 1 {
		t.Errorf("payment %+v, receipts %v", p, e.receipts(t, clinic))
	}
	if e.outbox(t, clinic, "payment.confirmed") != 1 || e.facts(t, clinic, "confirmed") != 1 {
		t.Error("announced or recorded more than once")
	}
}

// T2 again, with two different attempts that both claim the one payment: a typed code and a prompt, twenty-five
// callers each. Whichever gets the lock first confirms; the other is a duplicate with a refund; nothing counts twice.
func TestTwoAttemptsRacingForOnePaymentMakeOneSuccessAndOneDuplicate(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	manual := e.review(t, clinic, payment, 1000, "QGH7K2L9XP")
	prompt := e.attempt(t, clinic, payment, "MPESA_STK", "SENT", 100000, "")

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, _ := admin(clinic)
			a, code := manual, "QGH7K2L9XP"
			if i%2 == 1 {
				a, code = prompt, "ZZ12ZZ12ZZ"
			}
			if _, err := e.confirm(ctx, payment, a, 1000, code); err != nil {
				t.Errorf("a confirm failed: %v", err)
			}
		}(i)
	}
	wg.Wait()
	got := []string{e.attemptStatus(t, manual), e.attemptStatus(t, prompt)}
	if !(got[0] == "SUCCEEDED" && got[1] == "DUPLICATE") && !(got[0] == "DUPLICATE" && got[1] == "SUCCEEDED") {
		t.Errorf("attempts ended %v", got)
	}
	if p := e.payment(t, payment); p.PaidMinor != 100000 || p.Status != "CONFIRMED" {
		t.Errorf("payment %+v", p)
	}
	if n := e.count(t, `SELECT count(*) FROM payments.refund WHERE payment_id = $1 AND reason = 'DUPLICATE'`, payment); n != 1 {
		t.Errorf("%d duplicate refunds", n)
	}
	if len(e.receipts(t, clinic)) != 1 || e.outbox(t, clinic, "payment.confirmed") != 1 {
		t.Error("more than one confirmation went out")
	}
}

// A handler that fails takes the whole confirmation with it: the money, the receipt number, the history, the audit
// entry and the events all roll back, and the number is given back.
func TestWhenTheConsultCannotBeMarkedPaidNothingOfTheConfirmationSurvives(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	attempt := e.review(t, clinic, payment, 1000, "QGH7K2L9XP")
	fail := true
	e.mod.OnPaymentConfirmed(func(context.Context, db.DBTX, payments.ConfirmedPayment) error {
		if fail {
			return errHandler
		}
		return nil
	})
	ctx, _ := admin(clinic)
	if _, err := e.confirm(ctx, payment, attempt, 1000, "QGH7K2L9XP"); !errors.Is(err, errHandler) {
		t.Fatalf("err = %v", err)
	}
	if p := e.payment(t, payment); p.Status != "OPEN" || p.PaidMinor != 0 || p.Confirmed || p.Version != 1 {
		t.Errorf("payment after the failure: %+v", p)
	}
	if got := e.attemptStatus(t, attempt); got != "IN_REVIEW" {
		t.Errorf("attempt is %s", got)
	}
	if len(e.receipts(t, clinic)) != 0 || e.outbox(t, clinic, "payment.confirmed") != 0 || e.facts(t, clinic, "confirmed") != 0 {
		t.Error("something of the failed confirmation survived")
	}
	if n := e.count(t, `SELECT count(*) FROM payments.payment_event WHERE payment_id = $1 AND type = 'succeeded'`, payment); n != 0 {
		t.Errorf("%d history lines survived", n)
	}
	// It can be done again, and takes receipt number one: the failed attempt gave its number back.
	fail = false
	res, err := e.confirm(ctx, payment, attempt, 1000, "QGH7K2L9XP")
	if err != nil || res.Receipt == nil || res.Receipt.Number[len(res.Receipt.Number)-6:] != "000001" {
		t.Fatalf("second try: %+v, %v", res, err)
	}
}

// T8: many payments of one clinic confirmed at once, some of which fail after taking a number: the receipts that
// exist are exactly 1..N with no gap, and another clinic counts from one on its own.
func TestReceiptNumbersAreGaplessPerClinicUnderConcurrencyAndRollback(t *testing.T) {
	e := newEnv(t)
	clinicA, clinicB := e.clinic(t), e.clinic(t)
	const total = 40
	type job struct{ payment, attempt ids.ID }
	var jobs []job
	for i := 0; i < total; i++ {
		p, _ := e.newPayment(t, clinicA, 500)
		jobs = append(jobs, job{p, e.review(t, clinicA, p, 500, codeFor(i))})
	}
	// Every fourth confirmation fails in the handler after its number was taken.
	var n atomic.Int32
	e.mod.OnPaymentConfirmed(func(context.Context, db.DBTX, payments.ConfirmedPayment) error {
		if n.Add(1)%4 == 0 {
			return errHandler
		}
		return nil
	})
	var wg sync.WaitGroup
	var failed, succeeded atomic.Int32
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			ctx, _ := admin(clinicA)
			if _, err := e.confirm(ctx, j.payment, j.attempt, 500, ""); err != nil {
				failed.Add(1)
			} else {
				succeeded.Add(1)
			}
		}(j)
	}
	wg.Wait()
	if failed.Load() == 0 || succeeded.Load() == 0 || failed.Load()+succeeded.Load() != total {
		t.Fatalf("failed %d, succeeded %d", failed.Load(), succeeded.Load())
	}
	got := e.receipts(t, clinicA)
	if len(got) != int(succeeded.Load()) {
		t.Fatalf("%d receipts for %d successes", len(got), succeeded.Load())
	}
	for i, number := range got {
		want := number[:len(number)-6] + sixDigits(i+1)
		if number != want {
			t.Fatalf("receipt %d is %s, want %s: the numbers have a gap or repeat", i+1, number, want)
		}
	}
	// The other clinic starts from one.
	e.mod.OnPaymentConfirmed(nil)
	p, _ := e.newPayment(t, clinicB, 500)
	ctx, _ := admin(clinicB)
	res, err := e.confirm(ctx, p, e.review(t, clinicB, p, 500, "BBBBBBBBB1"), 500, "")
	if err != nil || res.Receipt.Number[len(res.Receipt.Number)-6:] != "000001" {
		t.Fatalf("clinic B: %+v, %v", res, err)
	}
}

func codeFor(i int) string { return "C" + pad(i, 9) }

func pad(i, width int) string {
	s := ""
	for ; i > 0 || len(s) == 0; i /= 10 {
		s = string(rune('0'+i%10)) + s
	}
	for len(s) < width {
		s = "0" + s
	}
	return s
}

func sixDigits(i int) string { return pad(i, 6) }

func TestACodeCanSucceedOnlyOnceAtAClinicButIsFreeAgainWhenRejectedOrAtAnotherClinic(t *testing.T) {
	e := newEnv(t)
	clinic, other := e.clinic(t), e.clinic(t)
	ctx, _ := admin(clinic)
	p1, _ := e.newPayment(t, clinic, 500)
	p2, _ := e.newPayment(t, clinic, 500)
	first := e.review(t, clinic, p1, 500, "QGH7K2L9XP")
	if _, err := e.confirm(ctx, p1, first, 500, ""); err != nil {
		t.Fatal(err)
	}
	// The same code on another payment of the clinic: the unique index refuses it and everything rolls back.
	second := e.review(t, clinic, p2, 500, "")
	if _, err := e.confirm(ctx, p2, second, 500, "QGH7K2L9XP"); !errors.Is(err, payments.ErrCodeInUse) {
		t.Fatalf("a reused code: %v", err)
	}
	if p := e.payment(t, p2); p.Status != "OPEN" || p.PaidMinor != 0 || e.attemptStatus(t, second) != "IN_REVIEW" {
		t.Errorf("a refused code changed something: %+v", p)
	}
	// Another clinic may have the same code: it is that clinic's own statement the admin checks.
	po, _ := e.newPayment(t, other, 500)
	octx, _ := admin(other)
	if _, err := e.confirm(octx, po, e.review(t, other, po, 500, ""), 500, "QGH7K2L9XP"); err != nil {
		t.Errorf("the same code at another clinic: %v", err)
	}
	// A rejected code is released.
	if _, err := e.owner.Exec(context.Background(), `UPDATE payments.attempt SET status = 'REJECTED', provider_ref = 'ABCDEFGH12' WHERE id = $1`, second); err != nil {
		t.Fatal(err)
	}
	third := e.review(t, clinic, p2, 500, "")
	if _, err := e.confirm(ctx, p2, third, 500, "ABCDEFGH12"); err != nil {
		t.Errorf("a code released by a rejection: %v", err)
	}
}

func TestAConfirmationNeedsAStaffMemberOrTheSystemAndTheRightAttempt(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	p1, _ := e.newPayment(t, clinic, 500)
	p2, _ := e.newPayment(t, clinic, 500)
	a1 := e.review(t, clinic, p1, 500, "QGH7K2L9XP")
	a2 := e.review(t, clinic, p2, 500, "QGH7K2L9XQ")

	if _, err := e.confirm(context.Background(), p1, a1, 500, ""); err == nil {
		t.Error("a confirmation with nobody acting was accepted")
	}
	for _, kind := range []principal.Kind{principal.Patient, principal.Platform} {
		if _, err := e.confirm(as(clinic, kind), p1, a1, 500, ""); !errors.Is(err, payments.ErrNoActor) {
			t.Errorf("%s confirmed: %v", kind, err)
		}
	}
	ctx, _ := admin(clinic)
	if _, err := e.confirm(ctx, p1, a2, 500, ""); !errors.Is(err, payments.ErrNotFound) {
		t.Errorf("another payment's attempt: %v", err)
	}
	if _, err := e.confirm(ctx, ids.New(), a1, 500, ""); !errors.Is(err, payments.ErrNotFound) {
		t.Errorf("a payment that does not exist: %v", err)
	}
	if _, err := e.confirm(ctx, p1, a1, 500, "not a code"); !errors.Is(err, payments.ErrBadCode) {
		t.Errorf("a bad code: %v", err)
	}
	if _, err := e.confirm(ctx, p1, a1, 500, "ZZZZZZZZZZ"); !errors.Is(err, payments.ErrCodeMismatch) {
		t.Errorf("a code that differs from the attempt's: %v", err)
	}
	if _, err := e.confirm(ctx, p1, a1, 0, ""); !errors.Is(err, payments.ErrZeroAmount) {
		t.Errorf("no money: %v", err)
	}
	// The system may confirm (the verifying job), as the system.
	sys := as(clinic, principal.System)
	if _, err := e.confirm(sys, p1, a1, 500, ""); err != nil {
		t.Errorf("the system could not confirm: %v", err)
	}
	var by *string
	if err := e.owner.QueryRow(context.Background(), `SELECT decided_by::text FROM payments.attempt WHERE id = $1`, a1).Scan(&by); err != nil || by != nil {
		t.Errorf("a system confirmation names a person: %v %v", by, err)
	}
}

func TestACancelledPaymentTakesNoMoneyFromALateProof(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, consult := e.newPayment(t, clinic, 1000)
	unresolved := e.attempt(t, clinic, payment, "MPESA_STK", "UNRESOLVED", 100000, "")
	inReview := e.review(t, clinic, payment, 1000, "QGH7K2L9XP")
	ctx := as(clinic, principal.System)
	if err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		return e.mod.Payments().CancelOpenForConsult(ctx, tx, consult, "expired")
	}); err != nil {
		t.Fatal(err)
	}
	if p := e.payment(t, payment); p.Status != "CANCELLED" {
		t.Errorf("payment is %s", p.Status)
	}
	if got := e.attemptStatus(t, inReview); got != "CANCELLED" {
		t.Errorf("the attempt in review is %s", got)
	}
	if got := e.attemptStatus(t, unresolved); got != "UNRESOLVED" {
		t.Errorf("an unresolved prompt must stay as it is (money may be on its way): %s", got)
	}
	// Proof arrives late for the unresolved prompt: the cancelled payment takes none of it.
	cctx, _ := admin(clinic)
	if _, err := e.confirm(cctx, payment, unresolved, 1000, "ZZ12ZZ12ZZ"); !errors.Is(err, payments.ErrPaymentCancelled) {
		t.Errorf("a late proof on a cancelled payment: %v", err)
	}
	if p := e.payment(t, payment); p.PaidMinor != 0 || p.Status != "CANCELLED" {
		t.Errorf("the cancelled payment changed: %+v", p)
	}
}

// A duplicate returns money that was never counted as paid, so the limit "refunds never exceed what was paid" does
// not apply to it: a second payment of more than the fee is owed back in full.
func TestADuplicateLargerThanTheAmountPaidIsStillRefundedInFull(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	payment, _ := e.newPayment(t, clinic, 1000)
	ctx, _ := admin(clinic)
	if _, err := e.confirm(ctx, payment, e.review(t, clinic, payment, 1000, "QGH7K2L9XP"), 1000, ""); err != nil {
		t.Fatal(err)
	}
	prompt := e.attempt(t, clinic, payment, "MPESA_STK", "SENT", 150000, "")
	if res, err := e.confirm(ctx, payment, prompt, 1500, "ZZ12ZZ12ZZ"); err != nil || res.Outcome != domain.OutcomeDuplicate {
		t.Fatalf("%+v, %v", res, err)
	}
	var minor int64
	if err := e.owner.QueryRow(context.Background(), `SELECT amount_minor FROM payments.refund WHERE payment_id = $1 AND reason = 'DUPLICATE'`, payment).Scan(&minor); err != nil || minor != 150000 {
		t.Errorf("duplicate refund %d, %v", minor, err)
	}
}

// The lock order (payment, then attempt, then the counter) is what keeps a confirmation and a cancellation of
// the same payment from deadlocking. A deadlock would be retried and so stay invisible to the caller, but the module
// says so in its log; there must be none.
func TestAConfirmationRacingACancellationNeverDeadlocks(t *testing.T) {
	e := newEnv(t)
	clinic := e.clinic(t)
	const pairs = 40
	type pair struct{ payment, consult, attempt ids.ID }
	var all []pair
	for i := 0; i < pairs; i++ {
		p, c := e.newPayment(t, clinic, 500)
		all = append(all, pair{p, c, e.review(t, clinic, p, 500, codeFor(i))})
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, p := range all {
		wg.Add(2)
		go func(p pair) {
			defer wg.Done()
			<-start
			ctx, _ := admin(clinic)
			_, err := e.confirm(ctx, p.payment, p.attempt, 500, "")
			if err != nil && !errors.Is(err, payments.ErrIllegalTransition) && !errors.Is(err, payments.ErrPaymentCancelled) {
				t.Errorf("a confirmation failed in an unexpected way: %v", err)
			}
		}(p)
		go func(p pair) {
			defer wg.Done()
			<-start
			ctx := as(clinic, principal.System)
			err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
				return e.mod.Payments().CancelOpenForConsult(ctx, tx, p.consult, "expired")
			})
			if err != nil {
				t.Errorf("a cancellation failed: %v", err)
			}
		}(p)
	}
	close(start)
	wg.Wait()
	if strings.Contains(e.logs.String(), "was retried") {
		t.Errorf("a transaction was a deadlock victim or went stale:\n%s", e.logs.String())
	}
	confirmed := 0
	for _, p := range all {
		row := e.payment(t, p.payment)
		switch row.Status {
		case "CONFIRMED":
			confirmed++
		case "CANCELLED":
			if row.PaidMinor != 0 {
				t.Errorf("a cancelled payment holds money: %+v", row)
			}
		default:
			t.Errorf("a payment is %s after both finished", row.Status)
		}
	}
	if got := len(e.receipts(t, clinic)); got != confirmed {
		t.Errorf("%d receipts for %d confirmed payments", got, confirmed)
	}
}
