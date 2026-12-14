package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Payments' actions (design decision AU3), written with Record in the same transaction as the change, so an entry
// exists if and only if the change committed. They are CHANGE entries kept as long as financial records. No entry
// holds an amount, a code or a phone number: the subject is the payment or refund, and the numbers are in the
// payment's own history, which is append-only.
var (
	// PaymentsPaymentConfirmed: a payment became confirmed (the verified prompt, an admin's decision or the
	// automatic check of a typed code; who it was is the entry's actor). The subject is the payment.
	PaymentsPaymentConfirmed = define("payments", "payment.confirmed", domain.Def{
		Category: domain.Change, Retention: domain.RetainFinancial,
		Subjects: []string{"payment"}, SubjectRequired: true,
	})

	// PaymentsPaymentWaived: a payment with nothing due was settled by a waiver. The subject is the payment.
	PaymentsPaymentWaived = define("payments", "payment.waived", domain.Def{
		Category: domain.Change, Retention: domain.RetainFinancial,
		Subjects: []string{"payment"}, SubjectRequired: true,
	})

	// PaymentsRefundRequested: money was recorded as owed back (a duplicate, an overpayment, or, later, a refund
	// the admin asked for). The subject is the refund.
	PaymentsRefundRequested = define("payments", "refund.requested", domain.Def{
		Category: domain.Change, Retention: domain.RetainFinancial,
		Subjects: []string{"refund"}, SubjectRequired: true,
	})
)
