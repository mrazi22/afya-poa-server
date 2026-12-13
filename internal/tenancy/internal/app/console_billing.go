package app

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// invoiceRecorder writes a fact about one invoice in the transaction of the action it describes.
func (c *Console) invoiceRecorder(f ports.Fact) ports.RecordInvoice {
	return func(ctx context.Context, tx db.DBTX, invoice ids.ID) error {
		return c.Facts.RecordPlatform(ctx, tx, f, ports.Subject{Kind: "invoice", ID: invoice})
	}
}

// Plans lists the plans.
func (c *Console) Plans(ctx context.Context) ([]domain.Plan, error) {
	if _, err := c.operator(ctx); err != nil {
		return nil, err
	}
	return c.Bill.Plans(ctx)
}

// SavePlan creates a plan or changes one.
func (c *Console) SavePlan(ctx context.Context, in domain.PlanInput) (domain.Plan, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.Plan{}, err
	}
	return c.Bill.SavePlan(ctx, in, c.recorder(ports.FactPlanChanged, ports.Subject{Kind: "plan", ID: in.ID}))
}

// ClinicBilling returns a clinic's billing.
func (c *Console) ClinicBilling(ctx context.Context, clinic ids.ID) (ClinicBilling, error) {
	if _, err := c.operator(ctx); err != nil {
		return ClinicBilling{}, err
	}
	return c.Bill.Clinic(ctx, clinic)
}

// SetBillingDay sets the day a clinic's billing cycle starts.
func (c *Console) SetBillingDay(ctx context.Context, clinic ids.ID, day int) error {
	if _, err := c.operator(ctx); err != nil {
		return err
	}
	return c.Bill.SetBillingDay(ctx, clinic, day, c.recorder(ports.FactBillingDaySet, ports.Subject{Kind: "clinic", ID: clinic}))
}

// SaveItem adds a plan to a clinic or changes one.
func (c *Console) SaveItem(ctx context.Context, clinic ids.ID, in domain.SubscriptionInput) (domain.SubscriptionItem, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.SubscriptionItem{}, err
	}
	return c.Bill.SaveItem(ctx, clinic, in, c.recorder(ports.FactSubscriptionChanged, ports.Subject{Kind: "clinic", ID: clinic}))
}

// Invoices lists invoices.
func (c *Console) Invoices(ctx context.Context, f domain.InvoiceFilter) ([]domain.InvoiceSummary, error) {
	if _, err := c.operator(ctx); err != nil {
		return nil, err
	}
	return c.Bill.Invoices(ctx, f)
}

// Invoice returns one invoice and its clinic's address.
func (c *Console) Invoice(ctx context.Context, id ids.ID) (domain.Invoice, string, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.Invoice{}, "", err
	}
	return c.Bill.Invoice(ctx, id)
}

// GenerateInvoices runs the billing-day batch now, for the cycle that contains on (today when zero).
func (c *Console) GenerateInvoices(ctx context.Context, on time.Time) (DraftReport, error) {
	if _, err := c.operator(ctx); err != nil {
		return DraftReport{}, err
	}
	return c.Bill.Generate(ctx, on)
}

// EditDraft changes the lines of a draft.
func (c *Console) EditDraft(ctx context.Context, id ids.ID, lines []domain.LineInput) (domain.Invoice, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.Invoice{}, err
	}
	return c.Bill.EditDraft(ctx, id, lines, c.invoiceRecorder(ports.FactInvoiceEdited))
}

// VoidDraft throws a draft away.
func (c *Console) VoidDraft(ctx context.Context, id ids.ID) error {
	if _, err := c.operator(ctx); err != nil {
		return err
	}
	return c.Bill.VoidDraft(ctx, id, c.invoiceRecorder(ports.FactInvoiceVoided))
}

// NextInvoiceNumber is the number the next invoice would get.
func (c *Console) NextInvoiceNumber(ctx context.Context) (string, error) {
	if _, err := c.operator(ctx); err != nil {
		return "", err
	}
	return c.Bill.NextNumber(ctx)
}

// IssueInvoices numbers and issues drafts. It needs a fresh second factor: an issued invoice is final.
func (c *Console) IssueInvoices(ctx context.Context, drafts []ids.ID, expectedFirst string) ([]domain.Invoice, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return nil, err
	}
	return c.Bill.Issue(ctx, drafts, expectedFirst, c.invoiceRecorder(ports.FactInvoiceIssued))
}

// RecordPayment records a payment against an invoice. It needs a fresh second factor: it can bring a
// suspended clinic back.
func (c *Console) RecordPayment(ctx context.Context, invoice ids.ID, in domain.PaymentInput) (Settled, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return Settled{}, err
	}
	return c.Bill.RecordPayment(ctx, invoice, in, c.invoiceRecorder(ports.FactInvoicePaymentRecorded))
}

// IssueCreditNote issues a credit note against an invoice. It needs a fresh second factor.
func (c *Console) IssueCreditNote(ctx context.Context, invoice ids.ID, amountMinor int64, reason string) (Settled, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return Settled{}, err
	}
	return c.Bill.IssueCredit(ctx, invoice, amountMinor, reason, c.invoiceRecorder(ports.FactInvoiceCreditNoted))
}

// SuspendClinic suspends a REAL clinic for cause or incident (READ_ONLY). It needs a fresh second factor
// and a note; the entry is written in the same transaction as the change.
func (c *Console) SuspendClinic(ctx context.Context, clinic ids.ID, reason domain.Reason, note string) (domain.Transition, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.Transition{}, err
	}
	return c.Bill.Suspend(ctx, clinic, reason, note, c.recorder(ports.FactClinicSuspended, ports.Subject{Kind: "clinic", ID: clinic}))
}

// ReinstateClinic returns a clinic suspended for cause or incident to ACTIVE, with a fresh second factor
// and a note.
func (c *Console) ReinstateClinic(ctx context.Context, clinic ids.ID, note string) (domain.Transition, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.Transition{}, err
	}
	return c.Bill.Reinstate(ctx, clinic, note, c.recorder(ports.FactClinicReinstated, ports.Subject{Kind: "clinic", ID: clinic}))
}
