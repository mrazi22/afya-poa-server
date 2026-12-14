package domain

import (
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// Outcome says what a success did to a payment.
type Outcome string

// What Decide can come to.
const (
	// OutcomeRepeat: the attempt had already succeeded, or had already been recorded as a duplicate. Nothing
	// changes, and nothing is announced again.
	OutcomeRepeat Outcome = "REPEAT"
	// OutcomeDuplicate: the payment was already confirmed by another attempt, so this money is a second
	// payment for the same consult. The attempt becomes DUPLICATE and a refund is requested for it.
	OutcomeDuplicate Outcome = "DUPLICATE"
	// OutcomePartial: the money counts, but the payment is still short. It stays open for the balance.
	OutcomePartial Outcome = "PARTIAL"
	// OutcomeConfirmed: the money counts and covers what is due.
	OutcomeConfirmed Outcome = "CONFIRMED"
)

// Decision is what a success does. It changes nothing by itself; the use case applies it in one
// transaction, under the payment's row lock.
type Decision struct {
	Outcome Outcome
	// Attempt is the state the attempt moves to: SUCCEEDED, or DUPLICATE.
	Attempt AttemptStatus
	// Payment is the state of the payment afterwards.
	Payment PaymentStatus
	// Paid is the payment's total paid afterwards. For a duplicate it is unchanged: the second payment is
	// not counted, it is owed back.
	Paid money.Money
	// Surplus is what was paid beyond what is due, to be requested back as an overpayment. Zero unless
	// the outcome is CONFIRMED and the money exceeded the fee.
	Surplus money.Money
}

// Decide is the rule every route to "paid" ends in (design section 6.1): the verified M-Pesa prompt, an
// admin's confirmation, the automatic check of a typed code and a waiver. amount is the money that
// really arrived, as the route established it.
//
// The order matters and is part of the contract:
//  1. an attempt that already succeeded, or was already recorded as a duplicate, is a repeat of the same
//     request (a callback delivered twice), and nothing happens;
//  2. an attempt that cannot succeed from where it is is refused;
//  3. a cancelled payment takes no money (a caller stores it as an orphan);
//  4. a payment already confirmed turns the money into a duplicate (a second waiver has no money and is refused);
//  5. otherwise the amount is added; at least the fee confirms, less leaves the payment open.
//
// A waiver brings no money and is only for a payment with nothing due; any other attempt must bring some.
func Decide(p Payment, a Attempt, amount money.Money) (Decision, error) {
	if a.Status == AttemptSucceeded || a.Status == AttemptDuplicate {
		return Decision{Outcome: OutcomeRepeat, Attempt: a.Status, Payment: p.Status, Paid: p.Paid, Surplus: zero()}, nil
	}
	if !a.CanSucceed() {
		return Decision{}, ErrIllegalTransition
	}
	if p.Status == PaymentCancelled {
		return Decision{}, ErrPaymentCancelled
	}
	if amount.Currency() != p.Due.Currency() {
		return Decision{}, money.ErrCurrencyMismatch
	}
	if a.Method == Waived {
		if !p.Due.IsZero() {
			return Decision{}, ErrNotZeroFee
		}
		if !amount.IsZero() {
			return Decision{}, ErrIllegalTransition
		}
	} else if amount.IsZero() {
		return Decision{}, ErrZeroAmount
	}
	if p.Status == PaymentConfirmed && a.Method == Waived {
		// There is no money to give back for a second waiver; the caller sees the payment is confirmed and stops.
		return Decision{}, ErrIllegalTransition
	}
	if p.Status == PaymentConfirmed {
		return Decision{Outcome: OutcomeDuplicate, Attempt: AttemptDuplicate, Payment: PaymentConfirmed, Paid: p.Paid, Surplus: zero()}, nil
	}
	paid, err := p.Paid.Add(amount)
	if err != nil {
		return Decision{}, err
	}
	enough, err := paid.Cmp(p.Due)
	if err != nil {
		return Decision{}, err
	}
	if enough < 0 {
		return Decision{Outcome: OutcomePartial, Attempt: AttemptSucceeded, Payment: PaymentOpen, Paid: paid, Surplus: zero()}, nil
	}
	surplus, err := paid.Sub(p.Due)
	if err != nil {
		return Decision{}, err
	}
	return Decision{Outcome: OutcomeConfirmed, Attempt: AttemptSucceeded, Payment: PaymentConfirmed, Paid: paid, Surplus: surplus}, nil
}

// Apply returns the payment and the attempt as the decision leaves them. It is the one place the
// states of a payment and an attempt are written, so the rules of CanMoveTo are checked on every
// change. A repeat changes nothing.
func (d Decision) Apply(p Payment, a Attempt, code string, now time.Time) (Payment, Attempt, error) {
	if d.Outcome == OutcomeRepeat {
		return p, a, nil
	}
	if !a.CanMoveTo(d.Attempt) {
		return Payment{}, Attempt{}, ErrIllegalTransition
	}
	a.Status = d.Attempt
	if code != "" {
		a.Code = code
	}
	a.UpdatedAt = now.UTC()
	if d.Payment != p.Status {
		if !p.Status.CanMoveTo(d.Payment) {
			return Payment{}, Attempt{}, ErrIllegalTransition
		}
		p.Status = d.Payment
	}
	p.Paid = d.Paid
	if d.Outcome == OutcomeConfirmed {
		at := now.UTC()
		p.ConfirmedAt = &at
	}
	return p, a, nil
}

func zero() money.Money {
	m, _ := money.New(0, money.KES)
	return m
}
