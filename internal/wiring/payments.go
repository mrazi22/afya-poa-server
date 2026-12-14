package wiring

import (
	"context"
	"errors"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/payments"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// PaymentsDeps is what Payments is built from.
type PaymentsDeps struct {
	// Audit is required: every confirmation, waiver and refund request is written to it in the transaction of the
	// change, so a change that cannot be recorded does not happen.
	Audit audit.Audit
	// Pool logs in as a member of app_role. Required.
	Pool db.Beginner
	// Clock is the time source; nil means the system clock.
	Clock clock.Clock
}

// Payments builds the payments module with its real adapters.
func Payments(d PaymentsDeps) (*payments.Module, error) {
	if d.Audit == nil {
		return nil, errors.New("wiring: Payments needs an audit module")
	}
	return payments.New(payments.Deps{Pool: d.Pool, Facts: paymentFacts{audit: d.Audit}, Clock: d.Clock})
}

// paymentFacts satisfies payments.Facts with the audit module.
type paymentFacts struct{ audit audit.Audit }

func (f paymentFacts) PaymentConfirmed(ctx context.Context, q db.DBTX, payment ids.ID) error {
	return f.audit.Record(ctx, q, audit.Entry{Action: audit.PaymentsPaymentConfirmed, Subject: audit.Subject{Kind: "payment", ID: payment}})
}

func (f paymentFacts) PaymentWaived(ctx context.Context, q db.DBTX, payment ids.ID) error {
	return f.audit.Record(ctx, q, audit.Entry{Action: audit.PaymentsPaymentWaived, Subject: audit.Subject{Kind: "payment", ID: payment}})
}

func (f paymentFacts) RefundRequested(ctx context.Context, q db.DBTX, refund ids.ID) error {
	return f.audit.Record(ctx, q, audit.Entry{Action: audit.PaymentsRefundRequested, Subject: audit.Subject{Kind: "refund", ID: refund}})
}
