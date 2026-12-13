package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ClockActor is who the late-payment clock is in a clinic's status history.
const ClockActor = "system:billing-clock"

// Billing is Tenancy S4: plans, a clinic's subscription, invoices without eTIMS, the payments the
// operator records, credit notes, and the clock that turns late invoices into PAST DUE and SUSPENDED.
// Everything but RunJobs is for the platform operator.
type Billing struct {
	// Clinics reads the clinic's row.
	Clinics ports.Console
	Store   ports.BillingStore
	// Life suspends and reinstates by the operator's decision; the store that bills is the one by default.
	Life ports.LifecycleStore
	// Settings gives invoice_due_days; without it, or when it cannot be read, an invoice falls due after
	// the default days (domain.DueDays).
	Settings ports.SettingReader
	Clock    clock.Clock
	Log      *slog.Logger
}

// NewBilling checks the dependencies.
func NewBilling(b *Billing) (*Billing, error) {
	if b.Clinics == nil || b.Store == nil {
		return nil, errors.New("tenancy: Billing needs the clinic store and the billing store")
	}
	if b.Life == nil {
		b.Life, _ = b.Store.(ports.LifecycleStore)
	}
	if b.Life == nil {
		return nil, errors.New("tenancy: Billing needs a lifecycle store")
	}
	if b.Clock == nil {
		b.Clock = clock.System{}
	}
	if b.Log == nil {
		b.Log = slog.Default()
	}
	return b, nil
}

func (b *Billing) today() time.Time { return domain.Day(b.Clock.Now()) }

// Plans lists the plans.
func (b *Billing) Plans(ctx context.Context) ([]domain.Plan, error) {
	if _, err := operatorID(ctx); err != nil {
		return nil, err
	}
	return b.Store.Plans(ctx)
}

// SavePlan creates a plan or changes its name, price, credits and whether it is on offer. A plan's kind
// and period cannot change once it is made. record writes the audit entry in the same transaction.
func (b *Billing) SavePlan(ctx context.Context, in domain.PlanInput, record func(ctx context.Context, tx db.DBTX) error) (domain.Plan, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return domain.Plan{}, err
	}
	p, err := in.Clean()
	if err != nil {
		return domain.Plan{}, err
	}
	if err := b.Store.UpsertPlan(ctx, p, by, b.Clock.Now().UTC(), record); err != nil {
		if errors.Is(err, ports.ErrPlanKindFixed) {
			return domain.Plan{}, &domain.ValidationError{Fields: []domain.FieldError{{Field: "kind", Reason: "cannot be changed once the plan exists"}}}
		}
		return domain.Plan{}, err
	}
	return p, nil
}

// A ClinicBilling is a clinic's billing as the console shows it.
type ClinicBilling struct {
	Clinic  ids.ID
	Slug    string
	Kind    domain.Kind
	Status  domain.Status
	Account domain.BillingAccount
	// Invoices are the clinic's, newest first, drafts and voided ones included.
	Invoices []domain.InvoiceSummary
	// OwingMinor is what the clinic owes on its issued invoices; LateDays is the most any is late.
	OwingMinor int64
	LateDays   int
}

func (b *Billing) clinic(ctx context.Context, id ids.ID) (domain.Clinic, error) {
	c, ok, err := b.Clinics.Find(ctx, id)
	if err != nil {
		return domain.Clinic{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok {
		return domain.Clinic{}, ErrNotFound
	}
	return c, nil
}

// Clinic returns the clinic's billing.
func (b *Billing) Clinic(ctx context.Context, id ids.ID) (ClinicBilling, error) {
	if _, err := operatorID(ctx); err != nil {
		return ClinicBilling{}, err
	}
	c, err := b.clinic(ctx, id)
	if err != nil {
		return ClinicBilling{}, err
	}
	acc, err := b.Store.Account(ctx, id)
	if err != nil {
		return ClinicBilling{}, err
	}
	today := b.today()
	list, err := b.Store.Invoices(ctx, domain.InvoiceFilter{Clinic: id, Today: today, Limit: 200})
	if err != nil {
		return ClinicBilling{}, err
	}
	out := ClinicBilling{Clinic: id, Slug: c.Slug.String(), Kind: c.Kind, Status: c.Status, Account: acc, Invoices: list}
	for _, s := range list {
		if s.Status != domain.InvoiceIssued {
			continue
		}
		out.OwingMinor += s.BalanceMinor
		if s.DueDate != nil && s.BalanceMinor > 0 {
			out.LateDays = max(out.LateDays, int(today.Sub(*s.DueDate).Hours()/24))
		}
	}
	return out, nil
}

// billable refuses a clinic that cannot take a subscription: a demo clinic is never billed and an
// archived or deleted one has no future to bill.
func billable(c domain.Clinic) error {
	if c.Kind != domain.Real {
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "clinic", Reason: "a demo clinic is never billed"}}}
	}
	if c.Status == domain.Archived || c.Status == domain.Deleted {
		return ErrWrongState
	}
	return nil
}

// SetBillingDay sets the day of the month the clinic's cycle starts, from 1 to 28.
func (b *Billing) SetBillingDay(ctx context.Context, clinic ids.ID, day int, record func(ctx context.Context, tx db.DBTX) error) error {
	by, err := operatorID(ctx)
	if err != nil {
		return err
	}
	if !domain.ValidBillingDay(day) {
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "billing_day", Reason: "must be a day from 1 to 28"}}}
	}
	c, err := b.clinic(ctx, clinic)
	if err != nil {
		return err
	}
	if err := billable(c); err != nil {
		return err
	}
	if err := b.Store.SetBillingDay(ctx, clinic, day, by, b.Clock.Now().UTC(), record); err != nil {
		return noClinic(err)
	}
	return nil
}

func noClinic(err error) error {
	if errors.Is(err, ports.ErrNoClinic) {
		return ErrNotFound
	}
	return err
}

// SaveItem adds a plan to a clinic or changes one it has: the plan, a price agreed for this clinic, the
// dates. A clinic with no billing day gets today's, or the 28th when today is later. A new item may not
// use a plan that is off offer.
func (b *Billing) SaveItem(ctx context.Context, clinic ids.ID, in domain.SubscriptionInput, record func(ctx context.Context, tx db.DBTX) error) (domain.SubscriptionItem, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	it, err := in.Clean(clinic)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	c, err := b.clinic(ctx, clinic)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	if err := billable(c); err != nil {
		return domain.SubscriptionItem{}, err
	}
	acc, err := b.Store.Account(ctx, clinic)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	isNew := true
	for _, ip := range acc.Items {
		if ip.Item.ID == it.ID {
			isNew = false
		}
	}
	plans, err := b.Store.Plans(ctx)
	if err != nil {
		return domain.SubscriptionItem{}, err
	}
	known, active := false, false
	for _, p := range plans {
		if p.ID == it.PlanID {
			known, active = true, p.Active
		}
	}
	switch {
	case !known:
		return domain.SubscriptionItem{}, &domain.ValidationError{Fields: []domain.FieldError{{Field: "plan_id", Reason: "there is no such plan"}}}
	case isNew && !active:
		return domain.SubscriptionItem{}, &domain.ValidationError{Fields: []domain.FieldError{{Field: "plan_id", Reason: "the plan is not on offer"}}}
	}
	day := min(b.today().Day(), 28)
	if err := b.Store.UpsertItem(ctx, it, day, by, b.Clock.Now().UTC(), record); err != nil {
		switch {
		case errors.Is(err, ports.ErrNoPlan):
			return domain.SubscriptionItem{}, &domain.ValidationError{Fields: []domain.FieldError{{Field: "plan_id", Reason: "there is no such plan"}}}
		case errors.Is(err, ports.ErrItemElsewhere):
			return domain.SubscriptionItem{}, ErrNotFound
		}
		return domain.SubscriptionItem{}, noClinic(err)
	}
	return it, nil
}

// --- Invoices ---------------------------------------------------------------------------------

// Invoice returns one invoice with its lines, payments and credit notes.
func (b *Billing) Invoice(ctx context.Context, id ids.ID) (domain.Invoice, string, error) {
	if _, err := operatorID(ctx); err != nil {
		return domain.Invoice{}, "", err
	}
	inv, err := b.Store.Invoice(ctx, id)
	if err != nil {
		return domain.Invoice{}, "", invoiceErr(err)
	}
	c, err := b.clinic(ctx, inv.Clinic)
	if err != nil {
		return domain.Invoice{}, "", err
	}
	return inv, c.Slug.String(), nil
}

func invoiceErr(err error) error {
	if errors.Is(err, ports.ErrNoInvoice) {
		return ErrNotFound
	}
	return err
}

// Invoices lists invoices, newest first.
func (b *Billing) Invoices(ctx context.Context, f domain.InvoiceFilter) ([]domain.InvoiceSummary, error) {
	if _, err := operatorID(ctx); err != nil {
		return nil, err
	}
	if f.Status != "" && !f.Status.Valid() {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "status", Reason: "is not an invoice status"}}}
	}
	f.Today = b.today()
	return b.Store.Invoices(ctx, f)
}

// A DraftReport is what a run of the batch did.
type DraftReport struct {
	// On is the day the cycle was taken from.
	On time.Time
	// Drafted are the invoices made; a clinic with nothing due, or whose invoice for the cycle exists, adds none.
	Drafted []domain.Invoice
	// Failed are the clinics that could not be drafted, with why; the others were.
	Failed []ClinicFailure
}

// A ClinicFailure is one clinic a batch could not do.
type ClinicFailure struct {
	Clinic ids.ID
	Err    error
}

// Generate drafts the invoices of the cycle that contains on, which is today when on is zero. It is
// safe to run any number of times: a cycle's invoice is made once.
func (b *Billing) Generate(ctx context.Context, on time.Time) (DraftReport, error) {
	if _, err := operatorID(ctx); err != nil {
		return DraftReport{}, err
	}
	return b.generate(ctx, on)
}

func (b *Billing) generate(ctx context.Context, on time.Time) (DraftReport, error) {
	now := b.Clock.Now().UTC()
	if on.IsZero() {
		on = now
	}
	rep := DraftReport{On: domain.Day(on)}
	clinics, err := b.Store.BillableClinics(ctx)
	if err != nil {
		return rep, err
	}
	for _, id := range clinics {
		inv, made, err := b.Store.Draft(ctx, id, on, now)
		if err != nil {
			b.Log.Error("tenancy: could not draft a clinic's invoice", "clinic", id.String(), "error", err)
			rep.Failed = append(rep.Failed, ClinicFailure{id, err})
			continue
		}
		if made {
			rep.Drafted = append(rep.Drafted, inv)
		}
	}
	return rep, nil
}

// EditDraft gives a draft the lines the operator typed. A line left out is a charge waived: the
// subscription is not billed for it again. record writes the audit entry in the same transaction.
func (b *Billing) EditDraft(ctx context.Context, id ids.ID, in []domain.LineInput, record ports.RecordInvoice) (domain.Invoice, error) {
	if _, err := operatorID(ctx); err != nil {
		return domain.Invoice{}, err
	}
	lines, total, err := domain.CleanLines(in)
	if err != nil {
		return domain.Invoice{}, err
	}
	inv, err := b.Store.ReplaceDraftLines(ctx, id, lines, total, record)
	if err != nil {
		return domain.Invoice{}, draftErr(err)
	}
	return inv, nil
}

func draftErr(err error) error {
	switch {
	case errors.Is(err, ports.ErrNoInvoice):
		return ErrNotFound
	case errors.Is(err, ports.ErrNotDraft):
		return ErrWrongState
	}
	return err
}

// VoidDraft throws a draft away; the next batch drafts it again.
func (b *Billing) VoidDraft(ctx context.Context, id ids.ID, record ports.RecordInvoice) error {
	if _, err := operatorID(ctx); err != nil {
		return err
	}
	if err := b.Store.VoidDraft(ctx, id, record); err != nil {
		return draftErr(err)
	}
	return nil
}

// NextNumber is the number the next invoice issued now would get, which the operator confirms.
func (b *Billing) NextNumber(ctx context.Context) (string, error) {
	if _, err := operatorID(ctx); err != nil {
		return "", err
	}
	return b.Store.NextNumber(ctx, b.today())
}

// MaxIssueBatch bounds how many invoices one request issues.
const MaxIssueBatch = 200

// Issue numbers and issues the drafts, all or none, in the order given. expectedFirst is the number the
// operator confirmed the first will get; if another invoice was issued since, nothing is issued.
func (b *Billing) Issue(ctx context.Context, drafts []ids.ID, expectedFirst string, record ports.RecordInvoice) ([]domain.Invoice, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return nil, err
	}
	if len(drafts) == 0 || len(drafts) > MaxIssueBatch {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "ids", Reason: fmt.Sprintf("between 1 and %d invoices", MaxIssueBatch)}}}
	}
	seen := map[ids.ID]bool{}
	for _, id := range drafts {
		if seen[id] {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "ids", Reason: "an invoice is listed twice"}}}
		}
		seen[id] = true
	}
	out, err := b.Store.Issue(ctx, drafts, expectedFirst, by, b.Clock.Now().UTC(), DueDays(ctx, b.Settings, b.Log), record)
	if err != nil {
		if errors.Is(err, ports.ErrNoInvoice) {
			return nil, ErrNotFound
		}
		if errors.Is(err, ports.ErrNotDraft) {
			return nil, ErrWrongState
		}
		return nil, err
	}
	return out, nil
}

// A Settled is what a payment or a credit note did to an invoice and its clinic.
type Settled struct {
	Invoice domain.Invoice
	Clinic  domain.ClockOutcome
	Credit  *domain.CreditNote
}

// RecordPayment records money the clinic paid outside the system against an issued invoice. It may be
// less than the balance; it may not be more. A reference already recorded is refused. Paying the last late
// invoice brings the clinic back in the same transaction.
func (b *Billing) RecordPayment(ctx context.Context, invoice ids.ID, in domain.PaymentInput, record ports.RecordInvoice) (Settled, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return Settled{}, err
	}
	now := b.Clock.Now().UTC()
	amount, method, ref, received, err := in.Clean(now)
	if err != nil {
		return Settled{}, err
	}
	p := domain.Payment{ID: ids.New(), Invoice: invoice, AmountMinor: amount, Method: method, Reference: ref, ReceivedOn: received, By: by, At: now}
	res, err := b.Store.RecordPayment(ctx, p, now, record)
	if err != nil {
		return Settled{}, moneyErr(err)
	}
	return Settled{Invoice: res.Invoice, Clinic: res.Clinic}, nil
}

// Errors the operator can fix by changing what they asked for.
var (
	// ErrDuplicateReference: the payment's method and reference were recorded already.
	ErrDuplicateReference = ports.ErrDuplicateReference
	// ErrOverBalance: the payment is more than the invoice asks for.
	ErrOverBalance = ports.ErrOverBalance
	// ErrCreditTooLarge: the credit notes would be more than the invoice.
	ErrCreditTooLarge = ports.ErrCreditTooLarge
	// ErrNumberStale: the invoice numbers moved since the operator confirmed them.
	ErrNumberStale = ports.ErrNumberStale
)

func moneyErr(err error) error {
	switch {
	case errors.Is(err, ports.ErrNoInvoice):
		return ErrNotFound
	case errors.Is(err, ports.ErrNotPayable):
		return ErrWrongState
	}
	return err
}

// IssueCredit issues a credit note against an issued or paid invoice: the way to correct one, and to
// reverse a payment recorded by mistake. It may take off no more than the invoice's total in all.
func (b *Billing) IssueCredit(ctx context.Context, invoice ids.ID, amountMinor int64, reason string, record ports.RecordInvoice) (Settled, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return Settled{}, err
	}
	reason, err = domain.CleanCreditReason(amountMinor, reason)
	if err != nil {
		return Settled{}, err
	}
	now := b.Clock.Now().UTC()
	c := domain.CreditNote{ID: ids.New(), Invoice: invoice, AmountMinor: amountMinor, Reason: reason, IssuedOn: domain.Day(now), By: by, At: now}
	res, err := b.Store.AddCredit(ctx, c, now, record)
	if err != nil {
		return Settled{}, moneyErr(err)
	}
	return Settled{Invoice: res.Invoice, Clinic: res.Clinic, Credit: &res.Credit}, nil
}

// --- The jobs ---------------------------------------------------------------------------------

// A JobReport is what one run of the billing jobs did.
type JobReport struct {
	Drafted   int
	Changed   []domain.ClockOutcome
	Reminders int
	Failures  int
	// Archived is how many clinics the exit's clock sealed (90 days suspended for non-payment or closure) and
	// ExpiredBundles how many unconfirmed export bundles it expired.
	Archived       int
	ExpiredBundles int
}

// RunJobs is the billing-day batch and the late-payment clock, run by the console process's ticker.
// It needs no operator: it is not reachable from any route. Both are idempotent, so a run that is cut
// short, or two runs at once, change nothing twice. A clinic that fails is logged and the rest go on.
func (b *Billing) RunJobs(ctx context.Context) (JobReport, error) {
	var rep JobReport
	drafts, err := b.generate(ctx, time.Time{})
	if err != nil {
		return rep, err
	}
	rep.Drafted, rep.Failures = len(drafts.Drafted), len(drafts.Failed)

	now := b.Clock.Now().UTC()
	clinics, err := b.Store.ClockClinics(ctx, now)
	if err != nil {
		return rep, err
	}
	for _, id := range clinics {
		out, err := b.Store.Reconcile(ctx, id, now, ClockActor)
		if err != nil {
			b.Log.Error("tenancy: the billing clock failed for a clinic", "clinic", id.String(), "error", err)
			rep.Failures++
			continue
		}
		rep.Reminders += len(out.Reminders)
		if out.Changed() {
			rep.Changed = append(rep.Changed, out)
		}
	}
	return rep, nil
}
