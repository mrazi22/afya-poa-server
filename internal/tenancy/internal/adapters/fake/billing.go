package fake

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// A BillingEvent is one billing event added to the fake outbox.
type BillingEvent struct {
	Type    string
	Clinic  ids.ID
	Payload any
}

// billing is the fake's billing tables. Methods that change several things work on a copy and keep it
// only when they succeed, as a transaction that is rolled back would.
type billing struct {
	plans      map[ids.ID]domain.Plan
	days       map[ids.ID]int
	items      map[ids.ID]domain.SubscriptionItem
	itemSeq    map[ids.ID]int // the order items were made in, which breaks ties between items that start on one day
	invoices   map[ids.ID]domain.Invoice
	links      map[ids.ID][]lineLink // by invoice: the item each line bills, by position
	references map[string]bool       // method + reference
	counters   map[string]int        // series + year
	milestones map[string]bool       // invoice + days late
	events     []BillingEvent
	history    []HistoryRow
	clinics    map[ids.ID]domain.Clinic
	exit       exitState
}

// A lineLink is the item a draft line bills and how far it was billed before and after.
type lineLink struct {
	kind       domain.LineKind
	item       ids.ID
	prev, next *time.Time
}

func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	out := make(map[K]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func newBilling() billing {
	return billing{
		plans: map[ids.ID]domain.Plan{}, days: map[ids.ID]int{}, items: map[ids.ID]domain.SubscriptionItem{}, itemSeq: map[ids.ID]int{},
		invoices: map[ids.ID]domain.Invoice{}, links: map[ids.ID][]lineLink{}, references: map[string]bool{},
		counters: map[string]int{}, milestones: map[string]bool{}, exit: newExitState(),
	}
}

var _ ports.BillingStore = (*Store)(nil)

// BillingEvents returns the billing events added to the outbox, oldest first.
func (s *Store) BillingEvents() []BillingEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bill.events)
}

// BillingHistory returns the status changes the clock and payments made, oldest first.
func (s *Store) BillingHistory() []HistoryRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bill.history)
}

// transact runs f on a copy of the billing tables and the clinics and keeps the copy when f succeeds.
// The caller holds the lock.
func (s *Store) transact(f func(b *billing) error) error {
	b := s.bill
	b.plans, b.days, b.items, b.itemSeq = cloneMap(s.bill.plans), cloneMap(s.bill.days), cloneMap(s.bill.items), cloneMap(s.bill.itemSeq)
	b.invoices, b.links = cloneMap(s.bill.invoices), cloneMap(s.bill.links)
	b.references, b.counters, b.milestones = cloneMap(s.bill.references), cloneMap(s.bill.counters), cloneMap(s.bill.milestones)
	b.events, b.history = slices.Clone(s.bill.events), slices.Clone(s.bill.history)
	b.clinics = cloneMap(s.clinics)
	b.exit = s.bill.exit.clone()
	if err := f(&b); err != nil {
		return err
	}
	s.clinics = b.clinics
	b.clinics = nil
	s.bill = b
	return nil
}

func (b *billing) raise(clinic ids.ID, typ string, payload any) {
	b.events = append(b.events, BillingEvent{Type: typ, Clinic: clinic, Payload: payload})
}

// Plans implements ports.BillingStore.
func (s *Store) Plans(context.Context) ([]domain.Plan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Plans"); err != nil {
		return nil, err
	}
	var out []domain.Plan
	for _, p := range s.bill.plans {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b domain.Plan) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	return out, nil
}

// UpsertPlan implements ports.BillingStore.
func (s *Store) UpsertPlan(ctx context.Context, p domain.Plan, _ ids.ID, _ time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("UpsertPlan"); err != nil {
		return err
	}
	return s.transact(func(b *billing) error {
		if old, ok := b.plans[p.ID]; ok && (old.Kind != p.Kind || old.Period != p.Period) {
			return ports.ErrPlanKindFixed
		}
		b.plans[p.ID] = p
		return record(ctx, nil)
	})
}

// Account implements ports.BillingStore.
func (s *Store) Account(_ context.Context, clinic ids.ID) (domain.BillingAccount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Account"); err != nil {
		return domain.BillingAccount{}, err
	}
	return s.account(clinic), nil
}

func (s *Store) account(clinic ids.ID) domain.BillingAccount {
	acc := domain.BillingAccount{Clinic: clinic, BillingDay: s.bill.days[clinic]}
	var items []domain.SubscriptionItem
	for _, it := range s.bill.items {
		if it.Clinic == clinic {
			items = append(items, it)
		}
	}
	slices.SortFunc(items, func(a, b domain.SubscriptionItem) int {
		if c := a.StartsOn.Compare(b.StartsOn); c != 0 {
			return c
		}
		return s.bill.itemSeq[a.ID] - s.bill.itemSeq[b.ID]
	})
	for _, it := range items {
		acc.Items = append(acc.Items, domain.ItemPlan{Item: it, Plan: s.bill.plans[it.PlanID]})
	}
	return acc
}

// SetBillingDay implements ports.BillingStore.
func (s *Store) SetBillingDay(ctx context.Context, clinic ids.ID, day int, _ ids.ID, _ time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("SetBillingDay"); err != nil {
		return err
	}
	if _, ok := s.clinics[clinic]; !ok {
		return ports.ErrNoClinic
	}
	return s.transact(func(b *billing) error {
		b.days[clinic] = day
		return record(ctx, nil)
	})
}

// UpsertItem implements ports.BillingStore.
func (s *Store) UpsertItem(ctx context.Context, it domain.SubscriptionItem, defaultDay int, _ ids.ID, _ time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("UpsertItem"); err != nil {
		return err
	}
	if _, ok := s.clinics[it.Clinic]; !ok {
		return ports.ErrNoClinic
	}
	if _, ok := s.bill.plans[it.PlanID]; !ok {
		return ports.ErrNoPlan
	}
	return s.transact(func(b *billing) error {
		if _, ok := b.days[it.Clinic]; !ok {
			b.days[it.Clinic] = defaultDay
		}
		old, exists := b.items[it.ID]
		if exists && old.Clinic != it.Clinic {
			return ports.ErrItemElsewhere
		}
		if exists {
			it.BilledThrough = old.BilledThrough // what was billed already is kept
		} else {
			it.BilledThrough = nil
			b.itemSeq[it.ID] = len(b.itemSeq)
		}
		b.items[it.ID] = it
		b.raise(it.Clinic, domain.EventPlanChanged, domain.PlanChangedEvent{ClinicID: it.Clinic, ItemID: it.ID, PlanID: it.PlanID})
		return record(ctx, nil)
	})
}

// BillableClinics implements ports.BillingStore.
func (s *Store) BillableClinics(context.Context) ([]ids.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("BillableClinics"); err != nil {
		return nil, err
	}
	var out []ids.ID
	for id, c := range s.clinics {
		if _, ok := s.bill.days[id]; !ok || c.Kind != domain.Real {
			continue
		}
		switch c.Status {
		case domain.PendingSetup, domain.Active, domain.PastDue, domain.Suspended:
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b ids.ID) int { return strings.Compare(a.String(), b.String()) })
	return out, nil
}

// Draft implements ports.BillingStore.
func (s *Store) Draft(_ context.Context, clinic ids.ID, on, now time.Time) (domain.Invoice, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Draft"); err != nil {
		return domain.Invoice{}, false, err
	}
	c, ok := s.clinics[clinic]
	if !ok {
		return domain.Invoice{}, false, errors.New("fake: no such clinic")
	}
	acc := s.account(clinic)
	if acc.BillingDay == 0 || c.Kind != domain.Real {
		return domain.Invoice{}, false, nil
	}
	start, end, lines := domain.PlanDraft(acc.BillingDay, acc.Items, on)
	if len(lines) == 0 {
		return domain.Invoice{}, false, nil
	}
	for _, inv := range s.bill.invoices {
		if inv.Clinic == clinic && inv.Status != domain.InvoiceVoid && inv.PeriodStart.Equal(start) && inv.PeriodEnd.Equal(end) {
			return domain.Invoice{}, false, nil
		}
	}
	var out domain.Invoice
	err := s.transact(func(b *billing) error {
		inv := domain.Invoice{ID: ids.New(), Clinic: clinic, PeriodStart: start, PeriodEnd: end, Status: domain.InvoiceDraft, Currency: "KES", CreatedAt: now}
		var links []lineLink
		for _, l := range lines {
			inv.Lines = append(inv.Lines, domain.InvoiceLine{ID: ids.New(), Kind: l.Kind, Description: l.Description, Quantity: l.Quantity,
				UnitMinor: l.UnitMinor, AmountMinor: l.AmountMinor, SMSCredits: l.SMSCredits})
			inv.TotalMinor += l.AmountMinor
			next := l.NewBilledThrough
			links = append(links, lineLink{kind: l.Kind, item: l.ItemID, prev: l.PrevBilledThrough, next: &next})
			it := b.items[l.ItemID]
			it.BilledThrough = &next
			b.items[l.ItemID] = it
		}
		b.invoices[inv.ID], b.links[inv.ID] = inv, links
		out = inv
		return nil
	})
	return out, err == nil, err
}

// Invoice implements ports.BillingStore.
func (s *Store) Invoice(_ context.Context, id ids.ID) (domain.Invoice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Invoice"); err != nil {
		return domain.Invoice{}, err
	}
	inv, ok := s.bill.invoices[id]
	if !ok {
		return domain.Invoice{}, ports.ErrNoInvoice
	}
	return inv, nil
}

// Invoices implements ports.BillingStore.
func (s *Store) Invoices(_ context.Context, f domain.InvoiceFilter) ([]domain.InvoiceSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Invoices"); err != nil {
		return nil, err
	}
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var out []domain.InvoiceSummary
	for _, inv := range s.bill.invoices {
		if f.Status != "" && inv.Status != f.Status || !f.Clinic.IsZero() && inv.Clinic != f.Clinic {
			continue
		}
		if f.Overdue && !(inv.Status == domain.InvoiceIssued && inv.DueDate != nil && inv.DueDate.Before(domain.Day(f.Today))) {
			continue
		}
		out = append(out, domain.InvoiceSummary{
			ID: inv.ID, Clinic: inv.Clinic, Slug: s.clinics[inv.Clinic].Slug.String(), PeriodStart: inv.PeriodStart, PeriodEnd: inv.PeriodEnd,
			Number: inv.Number, Status: inv.Status, TotalMinor: inv.TotalMinor, BalanceMinor: inv.Balance(), DueDate: inv.DueDate, CreatedAt: inv.CreatedAt,
		})
	}
	domain.SortInvoices(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ReplaceDraftLines implements ports.BillingStore.
func (s *Store) ReplaceDraftLines(ctx context.Context, id ids.ID, lines []domain.InvoiceLine, total int64, record ports.RecordInvoice) (domain.Invoice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("ReplaceDraftLines"); err != nil {
		return domain.Invoice{}, err
	}
	var out domain.Invoice
	err := s.transact(func(b *billing) error {
		inv, ok := b.invoices[id]
		if !ok {
			return ports.ErrNoInvoice
		}
		if inv.Status != domain.InvoiceDraft {
			return ports.ErrNotDraft
		}
		old := b.links[id]
		var links []lineLink
		inv.Lines = nil
		for i, l := range lines {
			l.ID = ids.New()
			inv.Lines = append(inv.Lines, l)
			var lk lineLink
			if i < len(old) && old[i].kind == l.Kind {
				lk = old[i]
			}
			links = append(links, lk)
		}
		inv.TotalMinor = total
		b.invoices[id], b.links[id] = inv, links
		out = inv
		return record(ctx, nil, id)
	})
	return out, err
}

// VoidDraft implements ports.BillingStore.
func (s *Store) VoidDraft(ctx context.Context, id ids.ID, record ports.RecordInvoice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("VoidDraft"); err != nil {
		return err
	}
	return s.transact(func(b *billing) error {
		inv, ok := b.invoices[id]
		if !ok {
			return ports.ErrNoInvoice
		}
		if inv.Status != domain.InvoiceDraft {
			return ports.ErrNotDraft
		}
		for _, lk := range b.links[id] {
			if lk.item.IsZero() {
				continue
			}
			it := b.items[lk.item]
			it.BilledThrough = lk.prev
			b.items[lk.item] = it
		}
		inv.Status = domain.InvoiceVoid
		b.invoices[id] = inv
		return record(ctx, nil, id)
	})
}

func counterKey(series string, year int) string { return series + "/" + strconv.Itoa(year) }

// NextNumber implements ports.BillingStore.
func (s *Store) NextNumber(_ context.Context, today time.Time) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("NextNumber"); err != nil {
		return "", err
	}
	year := domain.Day(today).Year()
	return domain.Number(domain.SeriesInvoice, year, s.bill.counters[counterKey(domain.SeriesInvoice, year)]+1), nil
}

// Issue implements ports.BillingStore.
func (s *Store) Issue(ctx context.Context, drafts []ids.ID, firstNumber string, by ids.ID, now time.Time, dueDays int, record ports.RecordInvoice) ([]domain.Invoice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Issue"); err != nil {
		return nil, err
	}
	var out []domain.Invoice
	today := domain.Day(now)
	err := s.transact(func(b *billing) error {
		key := counterKey(domain.SeriesInvoice, today.Year())
		last := b.counters[key]
		if firstNumber != "" && firstNumber != domain.Number(domain.SeriesInvoice, today.Year(), last+1) {
			return ports.ErrNumberStale
		}
		due := today.AddDate(0, 0, dueDays)
		for _, id := range drafts {
			inv, ok := b.invoices[id]
			if !ok {
				return ports.ErrNoInvoice
			}
			if inv.Status != domain.InvoiceDraft {
				return ports.ErrNotDraft
			}
			if len(inv.Lines) == 0 || inv.TotalMinor <= 0 {
				return domain.ErrNothingToBill
			}
			last++
			issued, dueDate := today, due
			inv.Number, inv.Status, inv.IssueDate, inv.DueDate = domain.Number(domain.SeriesInvoice, today.Year(), last), domain.InvoiceIssued, &issued, &dueDate
			b.invoices[id] = inv
			b.raise(inv.Clinic, domain.EventInvoiceIssued, domain.InvoiceIssuedEvent{
				InvoiceID: id, ClinicID: inv.Clinic, Number: inv.Number, TotalMinor: inv.TotalMinor, Currency: inv.Currency, DueDate: due.Format("2006-01-02"),
			})
			if err := record(ctx, nil, id); err != nil {
				return err
			}
			out = append(out, inv)
		}
		b.counters[key] = last
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RecordPayment implements ports.BillingStore.
func (s *Store) RecordPayment(ctx context.Context, p domain.Payment, now time.Time, record ports.RecordInvoice) (ports.PaymentResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("RecordPayment"); err != nil {
		return ports.PaymentResult{}, err
	}
	var res ports.PaymentResult
	err := s.transact(func(b *billing) error {
		inv, ok := b.invoices[p.Invoice]
		if !ok {
			return ports.ErrNoInvoice
		}
		if inv.Status != domain.InvoiceIssued {
			return ports.ErrNotPayable
		}
		if p.AmountMinor > inv.Balance() {
			return ports.ErrOverBalance
		}
		ref := string(p.Method) + "/" + p.Reference
		if b.references[ref] {
			return ports.ErrDuplicateReference
		}
		b.references[ref] = true
		inv.Payments = append(slices.Clone(inv.Payments), p)
		b.settle(&inv)
		b.invoices[inv.ID] = inv
		out, err := b.reconcile(inv.Clinic, now, "platform:"+p.By.String())
		if err != nil {
			return err
		}
		res = ports.PaymentResult{Invoice: inv, Clinic: out}
		return record(ctx, nil, p.Invoice)
	})
	if err != nil {
		return ports.PaymentResult{}, err
	}
	return res, nil
}

func (b *billing) settle(inv *domain.Invoice) {
	to := domain.Settle(inv.TotalMinor, inv.Paid(), inv.Credited())
	if to == inv.Status {
		return
	}
	inv.Status = to
	if to == domain.InvoicePaid {
		b.raise(inv.Clinic, domain.EventInvoicePaid, domain.InvoicePaidEvent{InvoiceID: inv.ID, ClinicID: inv.Clinic, Number: inv.Number, SMSLines: domain.SMSLinesOf(inv.Lines)})
	}
}

// AddCredit implements ports.BillingStore.
func (s *Store) AddCredit(ctx context.Context, c domain.CreditNote, now time.Time, record ports.RecordInvoice) (ports.CreditResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("AddCredit"); err != nil {
		return ports.CreditResult{}, err
	}
	var res ports.CreditResult
	err := s.transact(func(b *billing) error {
		inv, ok := b.invoices[c.Invoice]
		if !ok {
			return ports.ErrNoInvoice
		}
		if inv.Status != domain.InvoiceIssued && inv.Status != domain.InvoicePaid {
			return ports.ErrNotPayable
		}
		if inv.Credited()+c.AmountMinor > inv.TotalMinor {
			return ports.ErrCreditTooLarge
		}
		year := domain.Day(now).Year()
		key := counterKey(domain.SeriesCreditNote, year)
		b.counters[key]++
		c.Number = domain.Number(domain.SeriesCreditNote, year, b.counters[key])
		inv.Credits = append(slices.Clone(inv.Credits), c)
		b.settle(&inv)
		b.invoices[inv.ID] = inv
		out, err := b.reconcile(inv.Clinic, now, "platform:"+c.By.String())
		if err != nil {
			return err
		}
		res = ports.CreditResult{Invoice: inv, Credit: c, Clinic: out}
		return record(ctx, nil, c.Invoice)
	})
	if err != nil {
		return ports.CreditResult{}, err
	}
	return res, nil
}

// ClockClinics implements ports.BillingStore.
func (s *Store) ClockClinics(_ context.Context, today time.Time) ([]ids.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("ClockClinics"); err != nil {
		return nil, err
	}
	var out []ids.ID
	for id, c := range s.clinics {
		if c.Kind != domain.Real {
			continue
		}
		pick := c.Status == domain.PastDue || c.Status == domain.Suspended && c.Reason == domain.Nonpayment
		if c.Status == domain.Active {
			for _, inv := range s.bill.invoices {
				if inv.Clinic == id && inv.Status == domain.InvoiceIssued && inv.DueDate != nil && inv.DueDate.Before(domain.Day(today)) {
					pick = true
				}
			}
		}
		if pick {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b ids.ID) int { return strings.Compare(a.String(), b.String()) })
	return out, nil
}

// Reconcile implements ports.BillingStore.
func (s *Store) Reconcile(_ context.Context, clinic ids.ID, now time.Time, actor string) (domain.ClockOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Reconcile"); err != nil {
		return domain.ClockOutcome{}, err
	}
	var out domain.ClockOutcome
	err := s.transact(func(b *billing) error {
		var err error
		out, err = b.reconcile(clinic, now, actor)
		return err
	})
	return out, err
}

// reconcile mirrors the database's clock for one clinic.
func (b *billing) reconcile(clinic ids.ID, now time.Time, actor string) (domain.ClockOutcome, error) {
	c, ok := b.clinics[clinic]
	if !ok {
		return domain.ClockOutcome{}, ports.ErrNoClinic
	}
	today := domain.Day(now)
	out := domain.ClockOutcome{Clinic: clinic, From: c.Status, To: c.Status}
	if c.Kind != domain.Real {
		return out, nil
	}
	type late struct {
		inv      domain.Invoice
		daysLate int
	}
	var overdue []late
	maxLate := 0
	for _, inv := range b.invoices {
		if inv.Clinic != clinic || inv.Status != domain.InvoiceIssued || inv.DueDate == nil || !inv.DueDate.Before(today) || inv.Balance() <= 0 {
			continue
		}
		l := late{inv, int(today.Sub(*inv.DueDate).Hours() / 24)}
		maxLate = max(maxLate, l.daysLate)
		overdue = append(overdue, l)
	}
	slices.SortFunc(overdue, func(x, y late) int {
		if c := x.inv.DueDate.Compare(*y.inv.DueDate); c != 0 {
			return c
		}
		return strings.Compare(x.inv.ID.String(), y.inv.ID.String())
	})
	if to, reason, changed := domain.ClockStep(c.Kind, c.Status, c.Reason, maxLate); changed {
		mode, _ := domain.ModeOf(to, reason)
		why := map[domain.Status]string{domain.PastDue: "OVERDUE", domain.Suspended: "NONPAYMENT", domain.Active: "PAID"}[to]
		c.Status, c.Reason = to, reason
		b.clinics[clinic] = c
		b.history = append(b.history, HistoryRow{Clinic: clinic, From: out.From, To: to, Actor: actor, Reason: why})
		b.raise(clinic, domain.EventFor(to), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: to, Reason: reason, Mode: mode})
		out.To = to
	}
	for _, l := range overdue {
		newest := 0
		for _, d := range domain.DueMilestones(l.daysLate) {
			key := l.inv.ID.String() + "/" + strconv.Itoa(d)
			if b.milestones[key] {
				continue
			}
			b.milestones[key] = true
			newest = d
		}
		if newest == 0 {
			continue
		}
		b.raise(clinic, domain.EventInvoiceOverdue, domain.InvoiceOverdueEvent{
			InvoiceID: l.inv.ID, ClinicID: clinic, Number: l.inv.Number, DaysLate: newest, BalanceMinor: l.inv.Balance(), DueDate: l.inv.DueDate.Format("2006-01-02"),
		})
		out.Reminders = append(out.Reminders, domain.Reminder{Invoice: l.inv.ID, DaysLate: newest})
	}
	slices.SortFunc(out.Reminders, func(a, b domain.Reminder) int { return a.DaysLate - b.DaysLate })
	return out, nil
}
