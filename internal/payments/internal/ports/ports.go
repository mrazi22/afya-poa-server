// Package ports holds the interfaces Payments' use cases depend on: the store, the gateway to Safaricom, and the
// place facts are recorded. The use cases know these and nothing behind them, so each can be replaced in a test.
package ports

import (
	"context"
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// What a store says when a write cannot be made. The use cases turn the first three into their own answers.
var (
	// ErrNotFound: no such row in this clinic. Another clinic's row is not found either.
	ErrNotFound = errors.New("payments: not found")
	// ErrStale: the row was changed by someone else since it was read. A write on a stale copy fails loudly
	// rather than overwriting.
	ErrStale = errors.New("payments: the row changed since it was read")
	// ErrCodeInUse: the M-Pesa code is already live on another attempt at this clinic.
	ErrCodeInUse = errors.New("payments: that code is already in use")
	// ErrReferenceTaken: the short reference is already used at this clinic; make another.
	ErrReferenceTaken = errors.New("payments: that reference is taken")
	// ErrKeyUsed: the idempotency key was already used for another attempt.
	ErrKeyUsed = errors.New("payments: that idempotency key is already used")
)

// Store opens transactions in the clinic the context belongs to.
type Store interface {
	// InTx runs fn in one transaction that belongs to the clinic in ctx, like tenant.InTx.
	InTx(ctx context.Context, fn func(Tx) error) error
	// Bind wraps a transaction the caller already has (another module's, in the clinic's context) so the
	// same operations run inside it. It is how CreateForConsult and CancelOpenForConsult join the
	// Consultation module's transaction.
	Bind(q db.DBTX) Tx
}

// Tx is what a use case does to the money's tables inside one transaction. Reads that start a change take the
// row lock (the names say ForUpdate); the lock order is always payment, then attempt, then the receipt counter.
type Tx interface {
	// DB is the transaction itself, for the outbox writer and the audit trail, which write in the same one.
	DB() db.DBTX

	PaymentForUpdate(ctx context.Context, id ids.ID) (domain.Payment, error)
	PaymentByConsultForUpdate(ctx context.Context, consult ids.ID) (domain.Payment, error)
	PaymentByConsult(ctx context.Context, consult ids.ID) (domain.Payment, error)
	// InsertPayment adds a payment. It returns ErrReferenceTaken when the reference is already used at the
	// clinic, and ErrConsultTaken when another request just made the consult's payment.
	InsertPayment(ctx context.Context, p domain.Payment) error
	// SavePayment writes status, paid, confirmed_at and the version, and fails with ErrStale when the version
	// in the store is not the one the payment was read at. On success p.Version is the new version.
	SavePayment(ctx context.Context, p *domain.Payment) error

	AttemptForUpdate(ctx context.Context, id ids.ID) (domain.Attempt, error)
	// OpenAttempts lists a payment's attempts that are not final, locked.
	OpenAttempts(ctx context.Context, payment ids.ID) ([]domain.Attempt, error)
	InsertAttempt(ctx context.Context, a domain.Attempt) error
	// SaveAttempt writes status, code, decision and the version; ErrStale and ErrCodeInUse as above.
	SaveAttempt(ctx context.Context, a *domain.Attempt) error

	InsertRefund(ctx context.Context, r domain.Refund) error
	// LiveRefundTotal is the sum of the payment's refunds that count against what was paid: every live one
	// that is not a duplicate's.
	LiveRefundTotal(ctx context.Context, payment ids.ID) (money.Money, error)

	// IssueReceipt numbers a receipt for a confirmed payment from the clinic's counter, which it locks, and
	// stores it. The number is gapless: the counter moves only when the transaction commits.
	IssueReceipt(ctx context.Context, p domain.Payment, now time.Time) (domain.Receipt, error)

	// AddEvent appends to the payment's history.
	AddEvent(ctx context.Context, e Event) error
}

// ErrConsultTaken: a payment already exists for that consult. InsertPayment returns it when the consult's
// unique key says so, which means another request just made it.
var ErrConsultTaken = errors.New("payments: the consult already has a payment")

// Event is one line of a payment's history. Data holds ids, amounts and codes of the facts, never a name or a phone.
type Event struct {
	ClinicID  ids.ID
	PaymentID ids.ID
	AttemptID ids.ID // zero when the event is about the payment alone
	Type      string
	Actor     string // 'patient', 'admin:<id>', 'system', 'safaricom'
	Data      map[string]any
}

// Facts records what happened in the audit trail, in the transaction of the change. It is implemented in
// internal/wiring on top of the audit module, so Payments does not import another module.
type Facts interface {
	PaymentConfirmed(ctx context.Context, q db.DBTX, payment ids.ID) error
	PaymentWaived(ctx context.Context, q db.DBTX, payment ids.ID) error
	RefundRequested(ctx context.Context, q db.DBTX, refund ids.ID) error
}
