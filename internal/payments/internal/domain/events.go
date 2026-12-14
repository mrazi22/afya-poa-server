package domain

import (
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The events Payments raises through its outbox (design section 7.2). They carry ids, amounts in minor units and
// times, never a name, a phone number or a code of M-Pesa's: a consumer that needs more asks the module by id.
const (
	EventPaymentCreated    = "payment.created"
	EventPaymentConfirmed  = "payment.confirmed"
	EventReceiptIssued     = "receipt.issued"
	EventPaymentPartial    = "payment.partial"
	EventDuplicateDetected = "payment.duplicate_detected"
	EventRefundRequested   = "refund.requested"
)

// PaymentCreatedEvent: a payment now exists for a consult.
type PaymentCreatedEvent struct {
	PaymentID      ids.ID `json:"payment_id"`
	ConsultID      ids.ID `json:"consult_id"`
	Reference      string `json:"reference"`
	AmountDueMinor int64  `json:"amount_due_minor"`
	Currency       string `json:"currency"`
}

// PaymentConfirmedEvent: a payment is covered. Waived is true when nothing was due and nothing was paid.
type PaymentConfirmedEvent struct {
	PaymentID       ids.ID    `json:"payment_id"`
	ConsultID       ids.ID    `json:"consult_id"`
	AttemptID       ids.ID    `json:"attempt_id"`
	AmountPaidMinor int64     `json:"amount_paid_minor"`
	AmountDueMinor  int64     `json:"amount_due_minor"`
	Waived          bool      `json:"waived"`
	At              time.Time `json:"at"`
}

// ReceiptIssuedEvent: a numbered receipt exists for a confirmed payment, and its PDF is to be made.
type ReceiptIssuedEvent struct {
	PaymentID ids.ID    `json:"payment_id"`
	ReceiptID ids.ID    `json:"receipt_id"`
	Number    string    `json:"number"`
	At        time.Time `json:"at"`
}

// PaymentPartialEvent: money arrived and counted, and the payment is still short.
type PaymentPartialEvent struct {
	PaymentID       ids.ID `json:"payment_id"`
	ConsultID       ids.ID `json:"consult_id"`
	AttemptID       ids.ID `json:"attempt_id"`
	AmountPaidMinor int64  `json:"amount_paid_minor"`
	AmountDueMinor  int64  `json:"amount_due_minor"`
}

// DuplicateDetectedEvent: a second success arrived for a consult already paid. A refund was requested for it.
type DuplicateDetectedEvent struct {
	PaymentID   ids.ID `json:"payment_id"`
	ConsultID   ids.ID `json:"consult_id"`
	AttemptID   ids.ID `json:"attempt_id"`
	RefundID    ids.ID `json:"refund_id"`
	AmountMinor int64  `json:"amount_minor"`
}

// RefundRequestedEvent: money is owed back. The admin decides.
type RefundRequestedEvent struct {
	RefundID    ids.ID `json:"refund_id"`
	PaymentID   ids.ID `json:"payment_id"`
	ConsultID   ids.ID `json:"consult_id"`
	Reason      string `json:"reason"`
	AmountMinor int64  `json:"amount_minor"`
}
