package ports

import (
	"context"
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// Errors of billing.
var (
	// ErrNoPlan: there is no such plan.
	ErrNoPlan = errors.New("tenancy: no such plan")
	// ErrNoInvoice: there is no such invoice.
	ErrNoInvoice = errors.New("tenancy: no such invoice")
	// ErrNotDraft: only a draft can be changed or thrown away.
	ErrNotDraft = errors.New("tenancy: the invoice is not a draft")
	// ErrNotPayable: only an issued invoice takes a payment, and only an issued or paid one a credit note.
	ErrNotPayable = errors.New("tenancy: the invoice is not in a state that allows this")
	// ErrNumberStale: the first number the operator confirmed is not the one the next invoice would get.
	ErrNumberStale = errors.New("tenancy: the invoice numbers changed since they were confirmed")
	// ErrDuplicateReference: the payment's method and reference were recorded already.
	ErrDuplicateReference = errors.New("tenancy: that payment reference is already recorded")
	// ErrOverBalance: the payment is more than the invoice still asks for.
	ErrOverBalance = errors.New("tenancy: the payment is more than the invoice's balance")
	// ErrPlanKindFixed: a plan's kind and period cannot change once it is made.
	ErrPlanKindFixed = errors.New("tenancy: a plan's kind and period cannot be changed")
	// ErrItemElsewhere: the subscription item belongs to another clinic.
	ErrItemElsewhere = errors.New("tenancy: that subscription item belongs to another clinic")
	// ErrCreditTooLarge: the credit notes would take off more than the invoice's total.
	ErrCreditTooLarge = errors.New("tenancy: the credit notes would be more than the invoice")
)

// RecordInvoice writes the audit entry of an action on one invoice, in the transaction of the action.
type RecordInvoice func(ctx context.Context, tx db.DBTX, invoice ids.ID) error

// A PaymentResult is what recording a payment did.
type PaymentResult struct {
	Invoice domain.Invoice
	// Clinic is what the clock did to the clinic as a result: paying the last late invoice reinstates it.
	Clinic domain.ClockOutcome
}

// A CreditResult is what a credit note did.
type CreditResult struct {
	Invoice domain.Invoice
	Credit  domain.CreditNote
	Clinic  domain.ClockOutcome
}

// BillingStore is the console's side of billing: plans, a clinic's subscription, invoices, the
// payments recorded and the clock. Each change is written together with the audit entry that records it
// (record runs in the same transaction and its error undoes the change) and with the events it raises.
// Callers pass the time; the store never reads a clock.
type BillingStore interface {
	// Plans lists every plan, active or not, by name.
	Plans(ctx context.Context) ([]domain.Plan, error)
	// UpsertPlan creates the plan or changes its name, price, credits and whether it is on offer.
	UpsertPlan(ctx context.Context, p domain.Plan, by ids.ID, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error

	// Account returns the clinic's billing day (0 when none) and its subscription items with their
	// plans. A clinic that has none is not an error.
	Account(ctx context.Context, clinic ids.ID) (domain.BillingAccount, error)
	// SetBillingDay sets the day the clinic's cycle starts, creating the account if there is none.
	SetBillingDay(ctx context.Context, clinic ids.ID, day int, by ids.ID, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error
	// UpsertItem adds a subscription item or changes its plan, price and dates; what was billed already
	// is kept. A clinic with no account gets one starting on defaultDay. It returns ErrNoClinic or ErrNoPlan.
	UpsertItem(ctx context.Context, it domain.SubscriptionItem, defaultDay int, by ids.ID, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error

	// BillableClinics lists the REAL clinics that have an account, which the batch drafts invoices for.
	BillableClinics(ctx context.Context) ([]ids.ID, error)
	// Draft drafts the clinic's invoice for the cycle containing on, in one transaction: the invoice, its
	// lines and the items' billed-through days. It returns false, and changes nothing, when nothing is
	// due or the cycle already has its invoice, so running it twice is the same as once.
	Draft(ctx context.Context, clinic ids.ID, on time.Time, now time.Time) (domain.Invoice, bool, error)

	// Invoice returns one invoice with its lines, payments and credit notes, or ErrNoInvoice.
	Invoice(ctx context.Context, id ids.ID) (domain.Invoice, error)
	// Invoices lists invoices, newest first.
	Invoices(ctx context.Context, f domain.InvoiceFilter) ([]domain.InvoiceSummary, error)
	// ReplaceDraftLines gives a draft these lines and their total. ErrNoInvoice or ErrNotDraft.
	ReplaceDraftLines(ctx context.Context, id ids.ID, lines []domain.InvoiceLine, total int64, record RecordInvoice) (domain.Invoice, error)
	// VoidDraft throws a draft away and puts the subscription items it billed back as they were.
	VoidDraft(ctx context.Context, id ids.ID, record RecordInvoice) error

	// NextNumber is the number the next invoice issued on this day would get.
	NextNumber(ctx context.Context, today time.Time) (string, error)
	// Issue numbers and issues the drafts, in the order given, all or none. firstNumber is what the
	// operator confirmed the first will be; it must still be so (ErrNumberStale). Every draft needs a line
	// and a total above zero (domain.ErrNothingToBill) and raises invoice.issued.
	Issue(ctx context.Context, drafts []ids.ID, firstNumber string, by ids.ID, now time.Time, dueDays int, record RecordInvoice) ([]domain.Invoice, error)

	// RecordPayment keeps a payment against an issued invoice, settles the invoice, raises invoice.paid
	// when it is paid, and lets the clock reinstate the clinic if nothing is late now. All together.
	RecordPayment(ctx context.Context, p domain.Payment, now time.Time, record RecordInvoice) (PaymentResult, error)
	// AddCredit keeps a credit note against an issued or paid invoice, numbered from its own series, and
	// settles the invoice and the clinic the same way.
	AddCredit(ctx context.Context, c domain.CreditNote, now time.Time, record RecordInvoice) (CreditResult, error)

	// ClockClinics lists the clinics the late-payment clock may have something to do for.
	ClockClinics(ctx context.Context, today time.Time) ([]ids.ID, error)
	// Reconcile brings one clinic's status in line with its invoices on the day of now, and raises the
	// reminders newly reached, in one transaction. Doing it again changes nothing.
	Reconcile(ctx context.Context, clinic ids.ID, now time.Time, actor string) (domain.ClockOutcome, error)
}
