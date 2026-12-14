package payments

// This file is the public contract of the payments module: the interface other modules may call and the types it
// returns. Money is never held or moved here; the module records what was paid, makes it real in one transaction,
// numbers the receipt, and tells the Consultation module it is paid.

import (
	"context"
	"errors"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// CreatePaymentInput is what Consultation gives to have a payment made for a consult. The amount is in Kenyan
// shillings and a whole number of them; zero is a follow-up that costs nothing and is settled with Waive.
type CreatePaymentInput struct {
	ConsultID ids.ID
	Amount    money.Money
}

// PaymentStatus is where a payment is.
type PaymentStatus = domain.PaymentStatus

// The states of a payment, for callers that branch on Status.
const (
	StatusOpen          = domain.PaymentOpen
	StatusPendingReview = domain.PaymentPendingReview
	StatusConfirmed     = domain.PaymentConfirmed
	StatusCancelled     = domain.PaymentCancelled
)

// Status is what a consult's payment looks like from outside: its id, state, the short reference the patient
// quotes, what is due and what has been paid.
type Status = app.Status

// ConfirmedPayment is what the handler Consultation registers is told, inside the confirming transaction.
type ConfirmedPayment = domain.ConfirmedPayment

// OnPaymentConfirmed is what Consultation registers so that "payment confirmed" and "consult PAID" commit
// together (decision PM2). It runs in the confirming transaction with the clinic's context; if it returns an error
// the whole confirmation rolls back. It is the only synchronous call between modules.
type OnPaymentConfirmed = app.OnConfirmed

// Payments is what other modules may call. Each method that takes a transaction runs inside it, so the consult and
// its payment exist together or not at all; q must belong to the clinic of ctx (tenant.InTx) and ctx must carry
// who is acting (internal/platform/principal).
type Payments interface {
	// CreateForConsult makes the payment a consult owes and returns its id. Repeating it for the same consult and
	// fee returns the same payment; another fee is ErrAmountChanged.
	CreateForConsult(ctx context.Context, q db.DBTX, in CreatePaymentInput) (ids.ID, error)
	// StatusForConsult says where a consult's payment stands, or ErrNotFound if it has none.
	StatusForConsult(ctx context.Context, consult ids.ID) (Status, error)
	// CancelOpenForConsult cancels the consult's payment when the consult expired or was abandoned. why is a short
	// code of lower-case letters and underscores, such as "expired". A consult with no payment, or one already
	// confirmed, is left alone.
	CancelOpenForConsult(ctx context.Context, q db.DBTX, consult ids.ID, why string) error
	// Waive settles a payment with nothing due through the same confirmation as every other payment, with no
	// receipt. Only the system or a member of staff may call it.
	Waive(ctx context.Context, q db.DBTX, payment ids.ID) error
}

// Errors the module returns. Match them with errors.Is.
var (
	ErrNotFound          = ports.ErrNotFound
	ErrCodeInUse         = ports.ErrCodeInUse
	ErrStale             = ports.ErrStale
	ErrAmountChanged     = app.ErrAmountChanged
	ErrNoActor           = app.ErrNoActor
	ErrNoClinic          = app.ErrNoClinic
	ErrBadReason         = app.ErrBadReason
	ErrIllegalTransition = domain.ErrIllegalTransition
	ErrPaymentCancelled  = domain.ErrPaymentCancelled
	ErrNotZeroFee        = domain.ErrNotZeroFee
	ErrNotWholeShillings = domain.ErrNotWholeShillings
	ErrBadCode           = domain.ErrBadCode
	ErrCodeMismatch      = domain.ErrCodeMismatch
	ErrZeroAmount        = domain.ErrZeroAmount
	ErrRefundTooLarge    = domain.ErrRefundTooLarge
)

// Facts is where Payments records what it did in the audit trail, in the transaction of the change. internal/wiring
// implements it with the audit module; the module itself imports no other module.
type Facts interface {
	PaymentConfirmed(ctx context.Context, q db.DBTX, payment ids.ID) error
	PaymentWaived(ctx context.Context, q db.DBTX, payment ids.ID) error
	RefundRequested(ctx context.Context, q db.DBTX, refund ids.ID) error
}

var _ ports.Facts = Facts(nil)

// ErrNotConfigured is what a process built without a database pool answers.
var ErrNotConfigured = errors.New("payments: this process was not given a database")
