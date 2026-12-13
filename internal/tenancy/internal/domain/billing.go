package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// What the platform charges its clinics (design TC7, TC8). Fees are not decided, so plans and prices
// are data; the rules here are the same whatever the numbers are. Every amount is an integer number of
// cents of Kenyan shillings. Invoices carry no tax-invoice wording until eTIMS is built (UX-P6-8).

// Platform time zone: Kenya has no daylight saving, so a fixed offset is the zone. Billing days, due
// dates and the clocks count in it (design risk 16).
var platformZone = time.FixedZone("EAT", 3*60*60)

// Day returns the platform's calendar date of t, as midnight UTC of that date. Dates in this package
// are always such values, so two dates compare and subtract without a zone.
func Day(t time.Time) time.Time {
	y, m, d := t.In(platformZone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// ParseDay reads a date written 2006-01-02.
func ParseDay(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02", s)
	return t, err == nil
}

// The terms of the clocks (TC8). DueDays is the default of the invoice_due_days platform setting; the
// suspension day is fixed by the design.
const (
	DueDays          = 7  // an invoice is due this many days after it is issued, unless the setting says otherwise
	SuspendAfterDays = 14 // days late when a clinic is suspended for non-payment
)

// ReminderDays are the days late at which the clinic is told: 1 (it is past due), 3 and 7.
var ReminderDays = []int{1, 3, 7}

// A PlanKind says what a plan charges for.
type PlanKind string

// The kinds of plan.
const (
	PlanSetup    PlanKind = "SETUP"
	PlanPlatform PlanKind = "PLATFORM"
	PlanSMS      PlanKind = "SMS"
)

// A Period says how often a plan is charged.
type Period string

// The periods.
const (
	Once    Period = "ONCE"
	Monthly Period = "MONTHLY"
	Yearly  Period = "YEARLY"
)

// A Plan is something the platform charges for. Prices are in cents.
type Plan struct {
	ID         ids.ID
	Name       string
	Kind       PlanKind
	Period     Period
	PriceMinor int64
	// SMSCredits are added to the clinic when an invoice with this plan's line is paid; only SMS plans have them.
	SMSCredits int64
	Active     bool
}

// A PlanInput is a plan as the operator typed it.
type PlanInput struct {
	ID         ids.ID
	Name       string
	Kind       string
	Period     string
	PriceMinor int64
	SMSCredits int64
	Active     bool
}

// Limits on money, so a typo cannot make an invoice of a billion shillings.
const (
	MaxPriceMinor = 100_000_000_00 // 100 million shillings
	maxCredits    = 1_000_000_000
)

// Clean checks the plan. Every problem is reported.
func (in PlanInput) Clean() (Plan, error) {
	var bad []FieldError
	add := func(f, r string) { bad = append(bad, FieldError{Field: f, Reason: r}) }
	p := Plan{ID: in.ID, Kind: PlanKind(in.Kind), Period: Period(in.Period), PriceMinor: in.PriceMinor, SMSCredits: in.SMSCredits, Active: in.Active}
	if in.ID.IsZero() {
		add("id", "is required")
	}
	p.Name = clip(in.Name, 80)
	if p.Name == "" {
		add("name", "is required")
	}
	switch p.Kind {
	case PlanSetup:
		if p.Period != Once {
			add("period", "a setup fee is charged once")
		}
	case PlanPlatform:
		if p.Period != Monthly && p.Period != Yearly {
			add("period", "a platform fee is charged monthly or yearly")
		}
	case PlanSMS:
		if p.Period != Monthly {
			add("period", "an SMS plan is charged monthly")
		}
	default:
		add("kind", "must be SETUP, PLATFORM or SMS")
	}
	if in.PriceMinor < 0 || in.PriceMinor > MaxPriceMinor {
		add("price_minor", "is out of range")
	}
	switch {
	case p.Kind == PlanSMS && (in.SMSCredits <= 0 || in.SMSCredits > maxCredits):
		add("sms_credits", "an SMS plan needs a number of credits")
	case p.Kind != PlanSMS && in.SMSCredits != 0:
		add("sms_credits", "only an SMS plan has credits")
	}
	if len(bad) > 0 {
		return Plan{}, &ValidationError{Fields: bad}
	}
	return p, nil
}

// A SubscriptionItem is one plan a clinic takes, with its own price if the operator agreed one.
type SubscriptionItem struct {
	ID       ids.ID
	Clinic   ids.ID
	PlanID   ids.ID
	Override *int64 // a price for this clinic instead of the plan's
	StartsOn time.Time
	EndsOn   *time.Time // the last day it is charged for, or nil
	// BilledThrough is the day the charges already invoiced run up to, exclusive; nil if never billed.
	BilledThrough *time.Time
}

// A SubscriptionInput is an item as typed.
type SubscriptionInput struct {
	ID       ids.ID
	PlanID   ids.ID
	Override *int64
	StartsOn string
	EndsOn   string
}

// Clean checks the item.
func (in SubscriptionInput) Clean(clinic ids.ID) (SubscriptionItem, error) {
	var bad []FieldError
	add := func(f, r string) { bad = append(bad, FieldError{Field: f, Reason: r}) }
	it := SubscriptionItem{ID: in.ID, Clinic: clinic, PlanID: in.PlanID, Override: in.Override}
	if in.ID.IsZero() {
		add("id", "is required")
	}
	if in.PlanID.IsZero() {
		add("plan_id", "is required")
	}
	if in.Override != nil && (*in.Override < 0 || *in.Override > MaxPriceMinor) {
		add("price_override_minor", "is out of range")
	}
	if d, ok := ParseDay(in.StartsOn); ok {
		it.StartsOn = d
	} else {
		add("starts_on", "must be a date like 2026-12-01")
	}
	if in.EndsOn != "" {
		d, ok := ParseDay(in.EndsOn)
		switch {
		case !ok:
			add("ends_on", "must be a date like 2026-12-01")
		case !it.StartsOn.IsZero() && d.Before(it.StartsOn):
			add("ends_on", "is before the start")
		default:
			it.EndsOn = &d
		}
	}
	if len(bad) > 0 {
		return SubscriptionItem{}, &ValidationError{Fields: bad}
	}
	return it, nil
}

// Price is what the clinic pays for one charge of this item: its own price if it has one.
func (it SubscriptionItem) Price(p Plan) int64 {
	if it.Override != nil {
		return *it.Override
	}
	return p.PriceMinor
}

// ValidBillingDay reports whether d is a day the billing cycle can start on. Days after the 28th are
// not allowed, so every month has the day.
func ValidBillingDay(d int) bool { return d >= 1 && d <= 28 }

// CycleStart is the first day of the billing cycle that contains on: the latest day up to on whose
// day of the month is billingDay.
func CycleStart(billingDay int, on time.Time) time.Time {
	on = Day(on)
	start := time.Date(on.Year(), on.Month(), billingDay, 0, 0, 0, 0, time.UTC)
	if start.After(on) {
		start = start.AddDate(0, -1, 0)
	}
	return start
}

// CycleEnd is the first day of the next cycle.
func CycleEnd(start time.Time) time.Time { return start.AddDate(0, 1, 0) }

// An ItemPlan is a subscription item with its plan.
type ItemPlan struct {
	Item SubscriptionItem
	Plan Plan
}

// A DraftLine is one line of an invoice being drafted. It remembers which item it bills and how far
// that item was billed before, so voiding the draft puts the item back.
type DraftLine struct {
	ItemID      ids.ID
	Kind        LineKind
	Description string
	Quantity    int
	UnitMinor   int64
	AmountMinor int64
	SMSCredits  int64
	// PrevBilledThrough and NewBilledThrough are the item's billed-through day before and after.
	PrevBilledThrough *time.Time
	NewBilledThrough  time.Time
}

// A LineKind says what an invoice line is for.
type LineKind string

// The kinds of line.
const (
	LineSetup      LineKind = "SETUP"
	LinePlatform   LineKind = "PLATFORM"
	LineSMSPlan    LineKind = "SMS_PLAN"
	LineAdjustment LineKind = "ADJUSTMENT"
)

// PlanDraft says what the cycle containing on charges for: the lines of the next invoice, and the
// period it covers. An item is charged when it has started and not ended, and has not been billed for
// this cycle (monthly), for these twelve months (yearly) or at all (once). The full price is charged:
// there is no proration, and the operator edits the draft if the clinic should pay less.
func PlanDraft(billingDay int, items []ItemPlan, on time.Time) (periodStart, periodEnd time.Time, lines []DraftLine) {
	periodStart = CycleStart(billingDay, on)
	periodEnd = CycleEnd(periodStart)
	for _, ip := range items {
		it, p := ip.Item, ip.Plan
		// A fee that recurs starts with the first cycle that begins on or after the day it starts, so a
		// clinic taken on mid-cycle is not billed for the part of the month gone by; a one-off charge is
		// billed in the cycle it falls in.
		started := !it.StartsOn.After(periodStart)
		if p.Period == Once {
			started = it.StartsOn.Before(periodEnd)
		}
		if !started || it.EndsOn != nil && it.EndsOn.Before(periodStart) {
			continue
		}
		due := it.BilledThrough == nil || p.Period != Once && !it.BilledThrough.After(periodStart)
		if !due {
			continue
		}
		through := periodEnd
		desc := p.Name + ", " + periodStart.Format("2 Jan 2006") + " to " + periodEnd.AddDate(0, 0, -1).Format("2 Jan 2006")
		switch p.Period {
		case Yearly:
			through = periodStart.AddDate(1, 0, 0)
			desc = p.Name + ", " + periodStart.Format("2 Jan 2006") + " to " + through.AddDate(0, 0, -1).Format("2 Jan 2006")
		case Once:
			desc = p.Name
		}
		kind := LinePlatform
		switch p.Kind {
		case PlanSetup:
			kind = LineSetup
		case PlanSMS:
			kind = LineSMSPlan
		}
		price := it.Price(p)
		lines = append(lines, DraftLine{
			ItemID: it.ID, Kind: kind, Description: desc, Quantity: 1, UnitMinor: price, AmountMinor: price, SMSCredits: p.SMSCredits,
			PrevBilledThrough: it.BilledThrough, NewBilledThrough: through,
		})
	}
	return periodStart, periodEnd, lines
}

// An InvoiceStatus is where an invoice is.
type InvoiceStatus string

// The statuses of an invoice. A DRAFT can be changed and thrown away; once ISSUED it is never edited.
// VOID is a draft thrown away, or an invoice wholly cancelled by credit notes before anything was paid.
const (
	InvoiceDraft  InvoiceStatus = "DRAFT"
	InvoiceIssued InvoiceStatus = "ISSUED"
	InvoicePaid   InvoiceStatus = "PAID"
	InvoiceVoid   InvoiceStatus = "VOID"
)

// Valid reports whether s is a status of an invoice.
func (s InvoiceStatus) Valid() bool {
	return s == InvoiceDraft || s == InvoiceIssued || s == InvoicePaid || s == InvoiceVoid
}

// An InvoiceLine is one line of an invoice.
type InvoiceLine struct {
	ID          ids.ID
	Kind        LineKind
	Description string
	Quantity    int
	UnitMinor   int64
	AmountMinor int64
	SMSCredits  int64
}

// A PayMethod is how a clinic paid.
type PayMethod string

// The methods.
const (
	PayMpesa PayMethod = "MPESA"
	PayBank  PayMethod = "BANK"
	PayOther PayMethod = "OTHER"
)

// A Payment is money the operator recorded against an invoice, by hand: the clinic pays outside the system.
type Payment struct {
	ID          ids.ID
	Invoice     ids.ID
	AmountMinor int64
	Method      PayMethod
	Reference   string
	ReceivedOn  time.Time
	By          ids.ID
	At          time.Time
}

// A CreditNote reduces what an invoice asks for. It is the only correction to an issued invoice.
type CreditNote struct {
	ID          ids.ID
	Invoice     ids.ID
	Number      string
	AmountMinor int64
	Reason      string
	IssuedOn    time.Time
	By          ids.ID
	At          time.Time
}

// An Invoice is a bill to a clinic, with everything recorded against it.
type Invoice struct {
	ID          ids.ID
	Clinic      ids.ID
	PeriodStart time.Time
	PeriodEnd   time.Time // exclusive
	Number      string    // empty until issued
	Status      InvoiceStatus
	Currency    string
	TotalMinor  int64
	IssueDate   *time.Time
	DueDate     *time.Time
	CreatedAt   time.Time
	Lines       []InvoiceLine
	Payments    []Payment
	Credits     []CreditNote
}

// Paid is the money recorded against the invoice.
func (i Invoice) Paid() int64 {
	var n int64
	for _, p := range i.Payments {
		n += p.AmountMinor
	}
	return n
}

// Credited is what credit notes take off.
func (i Invoice) Credited() int64 {
	var n int64
	for _, c := range i.Credits {
		n += c.AmountMinor
	}
	return n
}

// Balance is what the clinic still owes: never below zero.
func (i Invoice) Balance() int64 { return Balance(i.TotalMinor, i.Paid(), i.Credited()) }

// Balance is total less paid and credited, and never negative.
func Balance(total, paid, credited int64) int64 { return max(total-paid-credited, 0) }

// Settle is the status an issued invoice has once paid and credited are known: still ISSUED while
// something is owed, PAID when payments cover it, VOID when credit notes wiped it out and nothing was paid.
func Settle(total, paid, credited int64) InvoiceStatus {
	switch {
	case Balance(total, paid, credited) > 0:
		return InvoiceIssued
	case paid > 0:
		return InvoicePaid
	default:
		return InvoiceVoid
	}
}

// Owing reports whether the invoice asks for money: it is issued and something is left.
func (i Invoice) Owing() bool { return i.Status == InvoiceIssued && i.Balance() > 0 }

// DaysLate is how many days past its due date the invoice is on this day, or 0 if it is not late.
func (i Invoice) DaysLate(today time.Time) int {
	if i.DueDate == nil || !i.Owing() {
		return 0
	}
	return max(int(Day(today).Sub(*i.DueDate).Hours()/24), 0)
}

// Invoice numbers are gapless per kind and year: AP-INV-2026-000001, and AP-CN-2026-000001 for credit notes.
const (
	SeriesInvoice    = "INV"
	SeriesCreditNote = "CN"
)

// Number formats the n-th document of a series in a year.
func Number(series string, year, n int) string {
	return fmt.Sprintf("AP-%s-%d-%06d", series, year, n)
}

// A LineInput is an invoice line as typed when the operator adjusts a draft.
type LineInput struct {
	Kind        string
	Description string
	Quantity    int
	UnitMinor   int64
	SMSCredits  int64
}

// MaxLines bounds an invoice.
const MaxLines = 30

// CleanLines checks the lines of a draft and works out their amounts. Every problem is reported. A
// draft with no line cannot be issued, but may be saved with none.
func CleanLines(in []LineInput) ([]InvoiceLine, int64, error) {
	var bad []FieldError
	add := func(i int, f, r string) {
		bad = append(bad, FieldError{Field: fmt.Sprintf("lines.%d.%s", i, f), Reason: r})
	}
	if len(in) > MaxLines {
		return nil, 0, &ValidationError{Fields: []FieldError{{Field: "lines", Reason: fmt.Sprintf("at most %d lines", MaxLines)}}}
	}
	out := make([]InvoiceLine, 0, len(in))
	var total int64
	for i, l := range in {
		line := InvoiceLine{Kind: LineKind(l.Kind), Quantity: l.Quantity, UnitMinor: l.UnitMinor, SMSCredits: l.SMSCredits}
		line.Description = clip(l.Description, 200)
		if line.Description == "" {
			add(i, "description", "is required")
		}
		switch line.Kind {
		case LineSetup, LinePlatform, LineSMSPlan, LineAdjustment:
		default:
			add(i, "kind", "must be SETUP, PLATFORM, SMS_PLAN or ADJUSTMENT")
		}
		if l.Quantity < 1 || l.Quantity > 10000 {
			add(i, "quantity", "must be between 1 and 10000")
		}
		if l.UnitMinor < 0 || l.UnitMinor > MaxPriceMinor {
			add(i, "unit_minor", "is out of range")
		}
		if l.SMSCredits < 0 || l.SMSCredits > maxCredits || l.SMSCredits > 0 && line.Kind != LineSMSPlan {
			add(i, "sms_credits", "only an SMS line has credits")
		}
		if len(bad) == 0 {
			line.AmountMinor = line.UnitMinor * int64(line.Quantity)
			total += line.AmountMinor
		}
		out = append(out, line)
	}
	if total > MaxPriceMinor {
		bad = append(bad, FieldError{Field: "lines", Reason: "the total is too large"})
	}
	if len(bad) > 0 {
		return nil, 0, &ValidationError{Fields: bad}
	}
	return out, total, nil
}

var referencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/\-]{2,59}$`)

// A PaymentInput is a payment as typed.
type PaymentInput struct {
	AmountMinor int64
	Method      string
	Reference   string
	ReceivedOn  string
}

// Clean checks the payment against today's date: money cannot have been received tomorrow, or more
// than a year ago.
func (in PaymentInput) Clean(today time.Time) (amount int64, method PayMethod, reference string, received time.Time, err error) {
	var bad []FieldError
	add := func(f, r string) { bad = append(bad, FieldError{Field: f, Reason: r}) }
	method = PayMethod(in.Method)
	if method != PayMpesa && method != PayBank && method != PayOther {
		add("method", "must be MPESA, BANK or OTHER")
	}
	if in.AmountMinor <= 0 || in.AmountMinor > MaxPriceMinor {
		add("amount_minor", "must be more than zero")
	}
	reference = strings.TrimSpace(in.Reference)
	if !referencePattern.MatchString(reference) {
		add("reference", "must be 3 to 60 letters, digits, spaces or . _ / -")
	}
	if d, ok := ParseDay(in.ReceivedOn); !ok {
		add("received_on", "must be a date like 2026-12-01")
	} else {
		received = d
		if d.After(Day(today)) || d.Before(Day(today).AddDate(-1, 0, 0)) {
			add("received_on", "cannot be in the future or over a year ago")
		}
	}
	if len(bad) > 0 {
		return 0, "", "", time.Time{}, &ValidationError{Fields: bad}
	}
	return in.AmountMinor, method, reference, received, nil
}

// CleanCreditReason checks the reason of a credit note.
func CleanCreditReason(amount int64, reason string) (string, error) {
	var bad []FieldError
	reason = clip(reason, 300)
	if reason == "" {
		bad = append(bad, FieldError{Field: "reason", Reason: "is required"})
	}
	if amount <= 0 || amount > MaxPriceMinor {
		bad = append(bad, FieldError{Field: "amount_minor", Reason: "must be more than zero"})
	}
	if len(bad) > 0 {
		return "", &ValidationError{Fields: bad}
	}
	return reason, nil
}

// Errors of billing that the domain can tell without a store.
var (
	// ErrNothingToBill: an invoice with a total of nothing is not issued.
	ErrNothingToBill = errors.New("tenancy: the invoice has nothing to bill")
)

// The clock (TC8). A clinic with invoices late is PAST_DUE from the first day, SUSPENDED for
// non-payment at 14 days, and back to ACTIVE when nothing is late any more.

// ClockStep says what a clinic with this status and reason should become, given how many days late its
// latest invoice is (0 when nothing is late). It changes nothing that is not about non-payment: a
// clinic that is suspended for another reason, archived or still in setup stays as it is, and so does a
// DEMO clinic, which has no invoices.
func ClockStep(kind Kind, status Status, reason Reason, maxDaysLate int) (to Status, why Reason, changed bool) {
	if kind != Real {
		return status, reason, false
	}
	switch status {
	case Active:
		switch {
		case maxDaysLate >= SuspendAfterDays:
			return Suspended, Nonpayment, true
		case maxDaysLate >= 1:
			return PastDue, "", true
		}
	case PastDue:
		switch {
		case maxDaysLate >= SuspendAfterDays:
			return Suspended, Nonpayment, true
		case maxDaysLate < 1:
			return Active, "", true
		}
	case Suspended:
		if reason == Nonpayment && maxDaysLate < 1 {
			return Active, "", true
		}
	}
	return status, reason, false
}

// DueMilestones are the reminder days an invoice that is daysLate late has reached.
func DueMilestones(daysLate int) []int {
	var out []int
	for _, d := range ReminderDays {
		if daysLate >= d {
			out = append(out, d)
		}
	}
	return out
}

// A ClockOutcome is what reconciling one clinic with its invoices did.
type ClockOutcome struct {
	Clinic ids.ID
	From   Status
	To     Status
	// Reminders are the milestones newly reached, one per invoice and day.
	Reminders []Reminder
}

// A Reminder is a milestone of one late invoice.
type Reminder struct {
	Invoice  ids.ID
	DaysLate int
}

// Changed reports whether the clinic's status moved.
func (o ClockOutcome) Changed() bool { return o.From != o.To }

// Events of billing, raised through the outbox. Ids and amounts only: no name, address or phone.
const (
	EventInvoiceIssued  = "invoice.issued"
	EventInvoiceOverdue = "invoice.overdue"
	EventInvoicePaid    = "invoice.paid"
	EventPlanChanged    = "plan.changed"
	EventPastDue        = "clinic.past_due"
	EventSuspended      = "clinic.suspended"
	EventReinstated     = "clinic.reinstated"
)

// InvoiceIssuedEvent is the payload of invoice.issued.
type InvoiceIssuedEvent struct {
	InvoiceID  ids.ID `json:"invoice_id"`
	ClinicID   ids.ID `json:"clinic_id"`
	Number     string `json:"number"`
	TotalMinor int64  `json:"total_minor"`
	Currency   string `json:"currency"`
	DueDate    string `json:"due_date"`
}

// InvoiceOverdueEvent is the payload of invoice.overdue: the clinic is told at 1, 3 and 7 days late.
type InvoiceOverdueEvent struct {
	InvoiceID    ids.ID `json:"invoice_id"`
	ClinicID     ids.ID `json:"clinic_id"`
	Number       string `json:"number"`
	DaysLate     int    `json:"days_late"`
	BalanceMinor int64  `json:"balance_minor"`
	DueDate      string `json:"due_date"`
}

// SMSCreditLine is a paid invoice line that adds SMS credits. Messaging adds them once per line id.
type SMSCreditLine struct {
	LineID  ids.ID `json:"line_id"`
	Credits int64  `json:"credits"`
}

// InvoicePaidEvent is the payload of invoice.paid.
type InvoicePaidEvent struct {
	InvoiceID ids.ID          `json:"invoice_id"`
	ClinicID  ids.ID          `json:"clinic_id"`
	Number    string          `json:"number"`
	SMSLines  []SMSCreditLine `json:"sms_lines,omitempty"`
}

// PlanChangedEvent is the payload of plan.changed, raised when a clinic's subscription changes.
type PlanChangedEvent struct {
	ClinicID ids.ID `json:"clinic_id"`
	ItemID   ids.ID `json:"item_id"`
	PlanID   ids.ID `json:"plan_id"`
}

// StatusChangedEvent is the payload of clinic.past_due, clinic.suspended and clinic.reinstated. Reason is
// set when suspended; Mode is what the clinic is now in.
type StatusChangedEvent struct {
	ClinicID ids.ID `json:"clinic_id"`
	From     Status `json:"from"`
	To       Status `json:"to"`
	Reason   Reason `json:"reason,omitempty"`
	Mode     Mode   `json:"mode"`
}

// EventFor is the event that announces a clinic's move to status to.
func EventFor(to Status) string {
	switch to {
	case PastDue:
		return EventPastDue
	case Suspended:
		return EventSuspended
	case Archived:
		return EventArchived
	case Deleted:
		return EventErased
	default:
		return EventReinstated
	}
}

// SMSLinesOf lists the lines of the invoice that add credits when it is paid.
func SMSLinesOf(lines []InvoiceLine) []SMSCreditLine {
	var out []SMSCreditLine
	for _, l := range lines {
		if l.SMSCredits > 0 {
			out = append(out, SMSCreditLine{LineID: l.ID, Credits: l.SMSCredits})
		}
	}
	return out
}

// SortInvoices orders invoices newest first, the way the console lists them.
func SortInvoices(in []InvoiceSummary) {
	slices.SortStableFunc(in, func(a, b InvoiceSummary) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID.String(), a.ID.String())
	})
}

// An InvoiceSummary is a row of the invoice list.
type InvoiceSummary struct {
	ID           ids.ID
	Clinic       ids.ID
	Slug         string
	PeriodStart  time.Time
	PeriodEnd    time.Time
	Number       string
	Status       InvoiceStatus
	TotalMinor   int64
	BalanceMinor int64
	DueDate      *time.Time
	CreatedAt    time.Time
}

// An InvoiceFilter narrows the invoice list.
type InvoiceFilter struct {
	Status InvoiceStatus
	Clinic ids.ID
	// Overdue keeps only invoices that are late on Today.
	Overdue bool
	Today   time.Time
	Limit   int
}

// BillingAccount is a clinic's billing: the day its cycle starts and what it takes.
type BillingAccount struct {
	Clinic     ids.ID
	BillingDay int // zero when the clinic has none yet
	Items      []ItemPlan
}
