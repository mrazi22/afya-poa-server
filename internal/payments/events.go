package payments

// This file holds the events the payments module publishes through its outbox. They are public so that other
// modules can subscribe to them. Every event carries a unique id, and a payload of ids, amounts in minor units and
// times: never a name, a phone number or an M-Pesa code.

import "github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"

// The event types, which are also the routing keys.
const (
	EventPaymentCreated    = domain.EventPaymentCreated
	EventPaymentConfirmed  = domain.EventPaymentConfirmed
	EventReceiptIssued     = domain.EventReceiptIssued
	EventPaymentPartial    = domain.EventPaymentPartial
	EventDuplicateDetected = domain.EventDuplicateDetected
	EventRefundRequested   = domain.EventRefundRequested
)

// The payloads.
type (
	PaymentCreated    = domain.PaymentCreatedEvent
	PaymentConfirmed  = domain.PaymentConfirmedEvent
	ReceiptIssued     = domain.ReceiptIssuedEvent
	PaymentPartial    = domain.PaymentPartialEvent
	DuplicateDetected = domain.DuplicateDetectedEvent
	RefundRequested   = domain.RefundRequestedEvent
)
