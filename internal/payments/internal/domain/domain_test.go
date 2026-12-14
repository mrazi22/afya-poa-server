package domain_test

import (
	"bytes"
	"errors"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

var t0 = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

func kes(t testing.TB, shillings int64) money.Money {
	t.Helper()
	m, err := money.Shillings(shillings)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func payment(t testing.TB, due int64) domain.Payment {
	t.Helper()
	p, err := domain.NewPayment(ids.New(), ids.New(), ids.New(), "AP7K3QX2", kes(t, due), t0)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func attempt(p domain.Payment, m domain.Method, s domain.AttemptStatus) domain.Attempt {
	amt, _ := money.New(0, money.KES)
	return domain.Attempt{ID: ids.New(), PaymentID: p.ID, ClinicID: p.ClinicID, Method: m, Status: s, Amount: amt}
}

// The table of moves is written out here a second time, state by state, and compared with the code's.
func TestAnAttemptMovesOnlyWhereTheDesignAllowsForItsMethod(t *testing.T) {
	type from struct {
		m domain.Method
		s domain.AttemptStatus
	}
	S := domain.AttemptStatus("")
	want := map[from][]domain.AttemptStatus{
		{domain.MpesaSTK, domain.AttemptCreated}:      {domain.AttemptSent, domain.AttemptFailed, domain.AttemptCancelled},
		{domain.MpesaSTK, domain.AttemptSent}:         {domain.AttemptSucceeded, domain.AttemptFailed, domain.AttemptUnresolved, domain.AttemptDuplicate, domain.AttemptCancelled},
		{domain.MpesaSTK, domain.AttemptUnresolved}:   {domain.AttemptSucceeded, domain.AttemptFailed, domain.AttemptDuplicate},
		{domain.MpesaPaybill, domain.AttemptCreated}:  {domain.AttemptInReview, domain.AttemptCancelled},
		{domain.BankPaybill, domain.AttemptCreated}:   {domain.AttemptInReview, domain.AttemptCancelled},
		{domain.MpesaPaybill, domain.AttemptInReview}: {domain.AttemptSucceeded, domain.AttemptRejected, domain.AttemptDuplicate, domain.AttemptCancelled},
		{domain.BankPaybill, domain.AttemptInReview}:  {domain.AttemptSucceeded, domain.AttemptRejected, domain.AttemptDuplicate, domain.AttemptCancelled},
		{domain.Waived, domain.AttemptCreated}:        {domain.AttemptSucceeded, domain.AttemptCancelled},
	}
	_ = S
	all := []domain.AttemptStatus{domain.AttemptCreated, domain.AttemptSent, domain.AttemptUnresolved, domain.AttemptInReview,
		domain.AttemptSucceeded, domain.AttemptFailed, domain.AttemptRejected, domain.AttemptDuplicate, domain.AttemptCancelled}
	p := payment(t, 1000)
	for _, m := range []domain.Method{domain.MpesaSTK, domain.MpesaPaybill, domain.BankPaybill, domain.Waived} {
		for _, s := range all {
			allowed := map[domain.AttemptStatus]bool{}
			for _, n := range want[from{m, s}] {
				allowed[n] = true
			}
			for _, n := range all {
				if got := attempt(p, m, s).CanMoveTo(n); got != allowed[n] {
					t.Errorf("%s attempt %s -> %s: CanMoveTo = %v, want %v", m, s, n, got, allowed[n])
				}
			}
		}
	}
	if attempt(p, domain.MpesaSTK, domain.AttemptSent).CanMoveTo("NONSENSE") {
		t.Error("a state that does not exist is reachable")
	}
}

func TestAPaymentMovesOnlyWhereTheDiagramAllows(t *testing.T) {
	all := []domain.PaymentStatus{domain.PaymentOpen, domain.PaymentPendingReview, domain.PaymentConfirmed, domain.PaymentCancelled}
	want := map[domain.PaymentStatus][]domain.PaymentStatus{
		domain.PaymentOpen:          {domain.PaymentPendingReview, domain.PaymentConfirmed, domain.PaymentCancelled},
		domain.PaymentPendingReview: {domain.PaymentOpen, domain.PaymentConfirmed, domain.PaymentCancelled},
	}
	for _, s := range all {
		allowed := map[domain.PaymentStatus]bool{}
		for _, n := range want[s] {
			allowed[n] = true
		}
		for _, n := range all {
			if got := s.CanMoveTo(n); got != allowed[n] {
				t.Errorf("payment %s -> %s: %v, want %v", s, n, got, allowed[n])
			}
		}
	}
	if !domain.PaymentConfirmed.Final() || !domain.PaymentCancelled.Final() || domain.PaymentOpen.Final() || domain.PaymentPendingReview.Final() {
		t.Error("Final is wrong")
	}
}

func TestAPaymentIsForWholeShillingsInKenyanMoneyAndStartsOpen(t *testing.T) {
	cents, _ := money.New(150050, money.KES)
	if _, err := domain.NewPayment(ids.New(), ids.New(), ids.New(), "AP7K3QX2", cents, t0); !errors.Is(err, domain.ErrNotWholeShillings) {
		t.Errorf("a fee with cents: %v", err)
	}
	if _, err := domain.NewPayment(ids.New(), ids.New(), ids.New(), "AP7K3QX2", money.Money{}, t0); !errors.Is(err, domain.ErrCurrency) {
		t.Errorf("a fee with no currency: %v", err)
	}
	p, err := domain.NewPayment(ids.New(), ids.New(), ids.New(), "AP7K3QX2", kes(t, 1500), t0)
	if err != nil || p.Status != domain.PaymentOpen || p.Version != 1 || !p.Paid.IsZero() || p.ConfirmedAt != nil {
		t.Errorf("a new payment: %+v, %v", p, err)
	}
	if free, err := domain.NewPayment(ids.New(), ids.New(), ids.New(), "AP7K3QX2", kes(t, 0), t0); err != nil || !free.Due.IsZero() {
		t.Errorf("a zero fee is allowed (a follow-up to be waived): %v", err)
	}
}

func TestTheBalanceIsWhatIsStillOwedAndNeverNegative(t *testing.T) {
	p := payment(t, 1000)
	p.Paid = kes(t, 400)
	if p.Balance() != kes(t, 600) {
		t.Errorf("balance %v", p.Balance())
	}
	p.Paid = kes(t, 1500)
	if !p.Balance().IsZero() {
		t.Errorf("an overpaid balance is %v", p.Balance())
	}
}

// Decide's rules, one at a time, in the order the design gives them.
func TestDecideAppliesTheRulesInOrder(t *testing.T) {
	type tc struct {
		name    string
		p       domain.Payment
		a       domain.Attempt
		amount  money.Money
		want    domain.Outcome
		wantErr error
		paid    int64
		surplus int64
		attempt domain.AttemptStatus
		payment domain.PaymentStatus
	}
	open := payment(t, 1000)
	confirmed := payment(t, 1000)
	confirmed.Status, confirmed.Paid = domain.PaymentConfirmed, kes(t, 1000)
	cancelled := payment(t, 1000)
	cancelled.Status = domain.PaymentCancelled
	review := payment(t, 1000)
	review.Status = domain.PaymentPendingReview
	free := payment(t, 0)
	freeDone := payment(t, 0)
	freeDone.Status = domain.PaymentConfirmed

	cases := []tc{
		{name: "the whole fee confirms", p: open, a: attempt(open, domain.MpesaPaybill, domain.AttemptInReview), amount: kes(t, 1000),
			want: domain.OutcomeConfirmed, paid: 1000, attempt: domain.AttemptSucceeded, payment: domain.PaymentConfirmed},
		{name: "more than the fee confirms and the surplus is owed back", p: open, a: attempt(open, domain.MpesaSTK, domain.AttemptSent), amount: kes(t, 1200),
			want: domain.OutcomeConfirmed, paid: 1200, surplus: 200, attempt: domain.AttemptSucceeded, payment: domain.PaymentConfirmed},
		{name: "less than the fee leaves it open for the balance", p: open, a: attempt(open, domain.MpesaPaybill, domain.AttemptInReview), amount: kes(t, 400),
			want: domain.OutcomePartial, paid: 400, attempt: domain.AttemptSucceeded, payment: domain.PaymentOpen},
		{name: "a short payment under review goes back to open", p: review, a: attempt(review, domain.MpesaPaybill, domain.AttemptInReview), amount: kes(t, 400),
			want: domain.OutcomePartial, paid: 400, attempt: domain.AttemptSucceeded, payment: domain.PaymentOpen},
		{name: "a late proof settles an unresolved prompt", p: open, a: attempt(open, domain.MpesaSTK, domain.AttemptUnresolved), amount: kes(t, 1000),
			want: domain.OutcomeConfirmed, paid: 1000, attempt: domain.AttemptSucceeded, payment: domain.PaymentConfirmed},
		{name: "a second success on a confirmed payment is a duplicate", p: confirmed, a: attempt(confirmed, domain.MpesaSTK, domain.AttemptSent), amount: kes(t, 1000),
			want: domain.OutcomeDuplicate, paid: 1000, attempt: domain.AttemptDuplicate, payment: domain.PaymentConfirmed},
		{name: "an attempt that already succeeded is a repeat", p: confirmed, a: attempt(confirmed, domain.MpesaSTK, domain.AttemptSucceeded), amount: kes(t, 1000),
			want: domain.OutcomeRepeat, paid: 1000, attempt: domain.AttemptSucceeded, payment: domain.PaymentConfirmed},
		{name: "an attempt already recorded as a duplicate is a repeat, not an error", p: confirmed, a: attempt(confirmed, domain.MpesaSTK, domain.AttemptDuplicate), amount: kes(t, 1000),
			want: domain.OutcomeRepeat, paid: 1000, attempt: domain.AttemptDuplicate, payment: domain.PaymentConfirmed},
		{name: "a waiver on nothing due confirms with nothing paid", p: free, a: attempt(free, domain.Waived, domain.AttemptCreated), amount: kes(t, 0),
			want: domain.OutcomeConfirmed, paid: 0, attempt: domain.AttemptSucceeded, payment: domain.PaymentConfirmed},
		{name: "a prompt that was never sent cannot succeed", p: open, a: attempt(open, domain.MpesaSTK, domain.AttemptCreated), amount: kes(t, 1000), wantErr: domain.ErrIllegalTransition},
		{name: "a typed code that is not in review cannot succeed", p: open, a: attempt(open, domain.MpesaPaybill, domain.AttemptCreated), amount: kes(t, 1000), wantErr: domain.ErrIllegalTransition},
		{name: "a rejected attempt cannot succeed", p: open, a: attempt(open, domain.MpesaPaybill, domain.AttemptRejected), amount: kes(t, 1000), wantErr: domain.ErrIllegalTransition},
		{name: "a failed prompt cannot succeed", p: open, a: attempt(open, domain.MpesaSTK, domain.AttemptFailed), amount: kes(t, 1000), wantErr: domain.ErrIllegalTransition},
		{name: "a cancelled payment takes no money", p: cancelled, a: attempt(cancelled, domain.MpesaSTK, domain.AttemptUnresolved), amount: kes(t, 1000), wantErr: domain.ErrPaymentCancelled},
		{name: "a second waiver on a confirmed payment is refused, it is not a duplicate", p: freeDone, a: attempt(freeDone, domain.Waived, domain.AttemptCreated), amount: kes(t, 0), wantErr: domain.ErrIllegalTransition},
		{name: "a waiver of a fee that is due is refused", p: open, a: attempt(open, domain.Waived, domain.AttemptCreated), amount: kes(t, 0), wantErr: domain.ErrNotZeroFee},
		{name: "a waiver that brings money is refused", p: free, a: attempt(free, domain.Waived, domain.AttemptCreated), amount: kes(t, 5), wantErr: domain.ErrIllegalTransition},
		{name: "an attempt that is not a waiver must bring money", p: open, a: attempt(open, domain.MpesaPaybill, domain.AttemptInReview), amount: kes(t, 0), wantErr: domain.ErrZeroAmount},
		{name: "money in another currency is refused", p: open, a: attempt(open, domain.MpesaPaybill, domain.AttemptInReview), amount: money.Money{}, wantErr: money.ErrCurrencyMismatch},
	}
	for _, c := range cases {
		got, err := domain.Decide(c.p, c.a, c.amount)
		if c.wantErr != nil {
			if !errors.Is(err, c.wantErr) {
				t.Errorf("%s: err = %v, want %v", c.name, err, c.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.Outcome != c.want || got.Paid != kes(t, c.paid) || got.Surplus != kes(t, c.surplus) || got.Attempt != c.attempt || got.Payment != c.payment {
			t.Errorf("%s: %+v, want outcome %s paid %d surplus %d attempt %s payment %s", c.name, got, c.want, c.paid, c.surplus, c.attempt, c.payment)
		}
	}
}

func TestApplyWritesTheDecisionAndStampsTheConfirmation(t *testing.T) {
	p := payment(t, 1000)
	a := attempt(p, domain.MpesaPaybill, domain.AttemptInReview)
	d, err := domain.Decide(p, a, kes(t, 1000))
	if err != nil {
		t.Fatal(err)
	}
	np, na, err := d.Apply(p, a, "QGH7K2L9XP", t0)
	if err != nil {
		t.Fatal(err)
	}
	if np.Status != domain.PaymentConfirmed || np.ConfirmedAt == nil || !np.ConfirmedAt.Equal(t0) || np.Paid != kes(t, 1000) {
		t.Errorf("payment %+v", np)
	}
	if na.Status != domain.AttemptSucceeded || na.Code != "QGH7K2L9XP" || !na.UpdatedAt.Equal(t0) {
		t.Errorf("attempt %+v", na)
	}
	if p.Status != domain.PaymentOpen || a.Status != domain.AttemptInReview {
		t.Error("Apply changed its inputs")
	}
	// A repeat changes nothing, even with a different code.
	again, err := domain.Decide(np, na, kes(t, 1000))
	if err != nil || again.Outcome != domain.OutcomeRepeat {
		t.Fatalf("repeat: %+v, %v", again, err)
	}
	rp, ra, err := again.Apply(np, na, "ZZZZZZZZZZ", t0.Add(time.Hour))
	if err != nil || rp != np || ra != na {
		t.Errorf("a repeat changed something: %+v %+v %v", rp, ra, err)
	}
	// A short payment is not stamped as confirmed.
	short, _ := domain.Decide(p, a, kes(t, 300))
	sp, _, _ := short.Apply(p, a, "", t0)
	if sp.ConfirmedAt != nil || sp.Status != domain.PaymentOpen {
		t.Errorf("a short payment: %+v", sp)
	}
}

// T1: random events on a payment and its attempts. Whatever order they come in, no illegal state is
// ever reached, the money counted is exactly the money of the attempts that succeeded, a payment is
// confirmed exactly when that covers the fee, and a success applied twice never counts twice.
func TestRandomEventSequencesNeverReachAnIllegalStateOrCountMoneyTwice(t *testing.T) {
	methods := []domain.Method{domain.MpesaSTK, domain.MpesaPaybill, domain.BankPaybill}
	statuses := []domain.AttemptStatus{domain.AttemptCreated, domain.AttemptSent, domain.AttemptUnresolved, domain.AttemptInReview,
		domain.AttemptSucceeded, domain.AttemptFailed, domain.AttemptRejected, domain.AttemptDuplicate, domain.AttemptCancelled}
	rng := rand.New(rand.NewSource(20261214))
	for seq := 0; seq < 3000; seq++ {
		due := int64(rng.Intn(4)) * 500 // zero fees too
		p := payment(t, due)
		var attempts []domain.Attempt
		counted := map[ids.ID]int64{} // attempt -> shillings counted
		steps := 5 + rng.Intn(30)
		for step := 0; step < steps; step++ {
			switch {
			case len(attempts) == 0 || rng.Intn(5) == 0:
				m := methods[rng.Intn(len(methods))]
				if due == 0 && rng.Intn(2) == 0 {
					m = domain.Waived
				}
				attempts = append(attempts, attempt(p, m, domain.AttemptCreated))
			case rng.Intn(3) == 0:
				// A move that is not a success.
				i := rng.Intn(len(attempts))
				next := statuses[rng.Intn(len(statuses))]
				if next == domain.AttemptSucceeded || next == domain.AttemptDuplicate || !attempts[i].CanMoveTo(next) {
					continue
				}
				attempts[i].Status = next
			default:
				i := rng.Intn(len(attempts))
				amount := kes(t, int64(rng.Intn(5))*400)
				if attempts[i].Method == domain.Waived {
					amount = kes(t, 0)
				}
				before := attempts[i]
				d, err := domain.Decide(p, attempts[i], amount)
				if err != nil {
					if before.Status == domain.AttemptSucceeded {
						t.Fatalf("seq %d: a succeeded attempt was refused: %v", seq, err)
					}
					continue
				}
				np, na, err := d.Apply(p, attempts[i], "", t0)
				if err != nil {
					t.Fatalf("seq %d: Apply: %v", seq, err)
				}
				if d.Outcome == domain.OutcomePartial || d.Outcome == domain.OutcomeConfirmed {
					if before.Status != domain.AttemptSucceeded {
						counted[before.ID] = amount.Minor() / 100
					}
				}
				p, attempts[i] = np, na
				// The same success again is a repeat and counts nothing.
				d2, err := domain.Decide(p, attempts[i], amount)
				if na.Status == domain.AttemptSucceeded && (err != nil || d2.Outcome != domain.OutcomeRepeat || d2.Paid != p.Paid) {
					t.Fatalf("seq %d: the same success again was %+v, %v", seq, d2, err)
				}
			}
			// The invariants, after every step.
			var sum int64
			for _, v := range counted {
				sum += v
			}
			if p.Paid != kes(t, sum) {
				t.Fatalf("seq %d: paid %v but the succeeded attempts add up to %d", seq, p.Paid, sum)
			}
			covered := p.Paid.Minor() >= p.Due.Minor()
			if (p.Status == domain.PaymentConfirmed) != (covered && p.ConfirmedAt != nil) {
				// A payment is confirmed only once covered; an open one may be covered only before any success (due 0).
				if p.Status == domain.PaymentConfirmed && !covered {
					t.Fatalf("seq %d: confirmed but only %v of %v", seq, p.Paid, p.Due)
				}
				if p.Status != domain.PaymentConfirmed && covered && !p.Paid.IsZero() {
					t.Fatalf("seq %d: covered (%v of %v) yet %s", seq, p.Paid, p.Due, p.Status)
				}
			}
			if !p.Status.Valid() {
				t.Fatalf("seq %d: payment in %q", seq, p.Status)
			}
			succeeded := 0
			for _, a := range attempts {
				if !a.Status.Valid() {
					t.Fatalf("seq %d: attempt in %q", seq, a.Status)
				}
				if a.Status == domain.AttemptSucceeded {
					succeeded++
				}
			}
			if p.Status == domain.PaymentConfirmed && p.Paid.IsZero() && due != 0 {
				t.Fatalf("seq %d: confirmed with nothing paid on a fee of %d", seq, due)
			}
			_ = succeeded
		}
	}
}

func TestNormalizeCodeUpperCasesAndRefusesWhatIsNotAnMpesaCode(t *testing.T) {
	for in, want := range map[string]string{"qgh7k2l9xp": "QGH7K2L9XP", "  QGH7K2L9XP\n": "QGH7K2L9XP", "Rk12ab34Cd": "RK12AB34CD"} {
		if got, err := domain.NormalizeCode(in); err != nil || got != want {
			t.Errorf("%q = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "ABC", "QGH7K2L9X", "QGH7K2L9XPP", "QGH7-2L9XP", "QGH7K2L9XÞ", "QGH7 K2L9XP", "'; DROP TABLE"} {
		if _, err := domain.NormalizeCode(in); !errors.Is(err, domain.ErrBadCode) {
			t.Errorf("%q was accepted: %v", in, err)
		}
	}
}

func TestAReferenceIsShortReadableAndMadeOfTheSafeAlphabet(t *testing.T) {
	seen := map[string]bool{}
	var buf bytes.Buffer
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 2000; i++ {
		buf.Reset()
		ref, err := domain.NewReference(rng)
		if err != nil {
			t.Fatal(err)
		}
		if len(ref) != domain.ReferenceLen || !strings.HasPrefix(ref, "AP") || !domain.ValidReference(ref) || strings.ContainsAny(ref, "01ILO") {
			t.Fatalf("reference %q", ref)
		}
		seen[ref] = true
	}
	if len(seen) < 1990 {
		t.Errorf("only %d distinct references in 2000", len(seen))
	}
	if domain.ValidReference("AP7K3QX") || domain.ValidReference("XX7K3QX2") || domain.ValidReference("AP7K3QX0") || domain.ValidReference("ap7k3qx2") {
		t.Error("a malformed reference was accepted")
	}
	if _, err := domain.NewReference(strings.NewReader("short")); err == nil {
		t.Error("a source that ran dry was not an error")
	}
}

func TestEveryCharacterOfTheAlphabetCanBeChosen(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	got := map[rune]bool{}
	for i := 0; i < 3000; i++ {
		ref, _ := domain.NewReference(rng)
		for _, c := range ref[2:] {
			got[c] = true
		}
	}
	if len(got) != 31 {
		t.Errorf("%d of the 31 characters were ever chosen", len(got))
	}
}

func TestAReceiptNumberHasTheClinicsCodeTheYearInKenyaAndASixDigitSerial(t *testing.T) {
	if got := domain.ReceiptNumber("NBO01", time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC), 123); got != "AP-NBO01-2026-000123" {
		t.Errorf("number %q", got)
	}
	// Kenya is three hours ahead: 22:00 UTC on New Year's Eve is already next year there.
	if got := domain.ReceiptNumber("NBO01", time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC), 1); got != "AP-NBO01-2027-000001" {
		t.Errorf("number %q", got)
	}
	if got := domain.ReceiptNumber("NBO01", time.Date(2026, 12, 31, 20, 59, 0, 0, time.UTC), 1); got != "AP-NBO01-2026-000001" {
		t.Errorf("number %q", got)
	}
	if got := domain.ReceiptNumber("X1Y", t0, 1234567); got != "AP-X1Y-2026-1234567" {
		t.Errorf("a serial past six digits keeps all of them: %q", got)
	}
}

func TestAClinicsDefaultReceiptCodeIsValidAndComesFromTheRandomEndOfItsId(t *testing.T) {
	a, b := ids.New(), ids.New()
	ca, cb := domain.DefaultReceiptCode(a), domain.DefaultReceiptCode(b)
	if !domain.ValidReceiptCode(ca) || len(ca) != 5 || ca[0] != 'C' || !strings.HasSuffix(strings.ToUpper(strings.ReplaceAll(a.String(), "-", "")), ca[1:]) {
		t.Errorf("code %q for %s", ca, a)
	}
	if ca == cb {
		t.Errorf("two clinics made a moment apart share %q: the code reads the time part of the id", ca)
	}
	for _, bad := range []string{"", "ab", "NBO 1", "NBO-01", "TOOLONG123", "nbo01"} {
		if domain.ValidReceiptCode(bad) {
			t.Errorf("%q accepted as a receipt code", bad)
		}
	}
	if !domain.ValidReceiptCode("NBO01") {
		t.Error("NBO01 refused")
	}
}

func TestRefundsCannotAddUpToMoreThanWasPaid(t *testing.T) {
	paid := kes(t, 1000)
	for _, c := range []struct {
		live, asking int64
		ok           bool
	}{{0, 1000, true}, {0, 1001, false}, {600, 400, true}, {600, 401, false}, {1000, 1, false}, {0, 1, true}} {
		err := domain.CheckRefundLimit(paid, kes(t, c.live), kes(t, c.asking))
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, domain.ErrRefundTooLarge)) {
			t.Errorf("live %d asking %d: %v", c.live, c.asking, err)
		}
	}
}

func TestARefundMovesOnlyForwardAndRejectedOnesNoLongerCount(t *testing.T) {
	if !domain.RefundRequested.CanMoveTo(domain.RefundApproved) || !domain.RefundRequested.CanMoveTo(domain.RefundRejected) ||
		!domain.RefundApproved.CanMoveTo(domain.RefundPaidOut) {
		t.Error("an allowed move was refused")
	}
	for _, c := range [][2]domain.RefundStatus{
		{domain.RefundRequested, domain.RefundPaidOut}, {domain.RefundApproved, domain.RefundRejected}, {domain.RefundApproved, domain.RefundRequested},
		{domain.RefundPaidOut, domain.RefundApproved}, {domain.RefundRejected, domain.RefundApproved}, {domain.RefundPaidOut, domain.RefundRejected},
	} {
		if c[0].CanMoveTo(c[1]) {
			t.Errorf("%s -> %s allowed", c[0], c[1])
		}
	}
	if domain.RefundRejected.Live() || !domain.RefundRequested.Live() || !domain.RefundApproved.Live() || !domain.RefundPaidOut.Live() {
		t.Error("Live is wrong")
	}
}
