// Package domain holds Payments' pure rules: the states a payment, an attempt and a refund may be in and
// the moves between them, the one decision that makes a payment real, the short reference and the receipt
// number. It does no I/O and knows no database, so every rule here is tested on its own, with random
// sequences of events, before any of it is wired to anything.
package domain

import (
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// Errors the rules return. The use cases wrap or pass them on; the module's public package re-exports
// the ones a caller may meet.
var (
	ErrIllegalTransition = errors.New("payments: that move is not allowed from the current state")
	ErrPaymentCancelled  = errors.New("payments: the payment was cancelled")
	ErrZeroAmount        = errors.New("payments: an attempt that is not a waiver must bring money")
	ErrNotZeroFee        = errors.New("payments: only a payment with nothing due can be waived")
	ErrNotWholeShillings = errors.New("payments: the fee must be a whole number of shillings")
	ErrCurrency          = errors.New("payments: only Kenyan shillings are accepted")
	ErrCodeMismatch      = errors.New("payments: the code differs from the one on the attempt")
	ErrBadCode           = errors.New("payments: that is not an M-Pesa code")
	ErrRefundTooLarge    = errors.New("payments: refunds would exceed what was paid")
)

// PaymentStatus is where a payment is. A payment is the amount owed for one consult.
type PaymentStatus string

// The four states of a payment (design section 4.1). CONFIRMED and CANCELLED are final.
const (
	PaymentOpen          PaymentStatus = "OPEN"
	PaymentPendingReview PaymentStatus = "PENDING_REVIEW"
	PaymentConfirmed     PaymentStatus = "CONFIRMED"
	PaymentCancelled     PaymentStatus = "CANCELLED"
)

// Valid reports whether s is one of the four.
func (s PaymentStatus) Valid() bool {
	switch s {
	case PaymentOpen, PaymentPendingReview, PaymentConfirmed, PaymentCancelled:
		return true
	}
	return false
}

// Final reports whether nothing can change a payment in this state any more.
func (s PaymentStatus) Final() bool { return s == PaymentConfirmed || s == PaymentCancelled }

// CanMoveTo reports whether a payment may go from s to next (design diagram D3). Staying where it is is
// not a move: a short payment leaves an open payment open, and the use case simply keeps the status.
func (s PaymentStatus) CanMoveTo(next PaymentStatus) bool {
	switch s {
	case PaymentOpen:
		return next == PaymentPendingReview || next == PaymentConfirmed || next == PaymentCancelled
	case PaymentPendingReview:
		return next == PaymentOpen || next == PaymentConfirmed || next == PaymentCancelled
	}
	return false
}

// Payment is the amount owed for one consult, and what has been paid towards it.
type Payment struct {
	ID          ids.ID
	ClinicID    ids.ID
	ConsultID   ids.ID
	Reference   string // the short code the patient sees; for humans and statements, never a secret
	Due         money.Money
	Paid        money.Money
	Status      PaymentStatus
	ConfirmedAt *time.Time
	Version     int // optimistic concurrency: a write made on a stale copy fails loudly
	CreatedAt   time.Time
}

// Balance is what is still owed, never negative.
func (p Payment) Balance() money.Money {
	left, err := p.Due.Sub(p.Paid)
	if err != nil { // paid more than due: nothing is owed
		zero, _ := money.New(0, p.Due.Currency())
		return zero
	}
	return left
}

// NewPayment returns a payment for a consult: open, nothing paid. The fee must be in shillings and a
// whole number of them, because M-Pesa takes nothing finer (decision PM3); zero is allowed, and is the
// fee of a follow-up that will be waived.
func NewPayment(id, clinic, consult ids.ID, reference string, due money.Money, now time.Time) (Payment, error) {
	if due.Currency() != money.KES {
		return Payment{}, ErrCurrency
	}
	if !due.WholeShillings() {
		return Payment{}, ErrNotWholeShillings
	}
	paid, err := money.New(0, money.KES)
	if err != nil {
		return Payment{}, err
	}
	return Payment{
		ID: id, ClinicID: clinic, ConsultID: consult, Reference: reference,
		Due: due, Paid: paid, Status: PaymentOpen, Version: 1, CreatedAt: now.UTC(),
	}, nil
}

// ConfirmedPayment is what the Consultation module's handler is told, inside the transaction that
// confirms the payment (decision PM2). It carries ids, an amount and a number, never a name or a phone.
type ConfirmedPayment struct {
	PaymentID ids.ID
	ClinicID  ids.ID
	ConsultID ids.ID
	Paid      money.Money
	Receipt   string // the receipt number; empty for a waived payment, which has no receipt
	Waived    bool
	At        time.Time
}
