package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// The billing tests run in a year no real clock reaches, so the invoice numbers they use belong to them.
var (
	bT0       = time.Date(2150, 3, 10, 6, 0, 0, 0, time.UTC) // 09:00 on 10 March 2150 at Nairobi
	noInvoice = func(context.Context, db.DBTX, ids.ID) error { return nil }
	billEvent = []string{domain.EventInvoiceIssued, domain.EventInvoiceOverdue, domain.EventInvoicePaid, domain.EventPlanChanged,
		domain.EventPastDue, domain.EventSuspended, domain.EventReinstated}
)

func day150(m time.Month, d int) time.Time { return time.Date(2150, m, d, 0, 0, 0, 0, time.UTC) }

// billSide is what one kind of store looks like to the billing contract tests.
type billSide struct {
	bill    ports.BillingStore
	console ports.Console
	op      ids.ID
	// setStatus changes a clinic behind the store's back.
	setStatus func(clinic ids.ID, st domain.Status, reason domain.Reason)
	status    func(clinic ids.ID) (domain.Status, domain.Reason)
	// history is the status changes billing made, as "FROM>TO reason by actor".
	history func(clinic ids.ID) []string
	// events are the billing events the clinic has, as their types and payloads.
	events func(clinic ids.ID) []billingEvent
	clean  func(clinics ...ids.ID)
	// pg is true for the database, which has things the fake cannot show.
	pg *env
}

type billingEvent struct {
	Type    string
	Payload map[string]any
}

func eachBillStore(t *testing.T, run func(t *testing.T, s billSide)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) {
		f := fake.NewStore(func() time.Time { return bT0 })
		run(t, billSide{bill: f, console: f, op: ids.New(), clean: func(...ids.ID) {},
			setStatus: func(c ids.ID, st domain.Status, r domain.Reason) { f.SetStatus(c, st, r) },
			status: func(c ids.ID) (domain.Status, domain.Reason) {
				cl, _, _ := f.Find(context.Background(), c)
				return cl.Status, cl.Reason
			},
			history: func(c ids.ID) []string {
				var out []string
				for _, h := range f.BillingHistory() {
					if h.Clinic == c {
						out = append(out, fmt.Sprintf("%s>%s %s by %s", h.From, h.To, h.Reason, h.Actor))
					}
				}
				return out
			},
			events: func(c ids.ID) []billingEvent {
				var out []billingEvent
				for _, ev := range f.BillingEvents() {
					if ev.Clinic != c {
						continue
					}
					raw, _ := json.Marshal(ev.Payload)
					out = append(out, billingEvent{ev.Type, decodeMap(raw)})
				}
				return out
			}})
	})
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		// The billing batch and the clock look at every clinic there is, so two packages' tests that
		// bill must not run at the same time on one database.
		testkit.Exclusive(t, e.owner, "tenancy.billing")
		op := e.operator(t)
		w, err := outbox.NewWriter("tenancy", clock.System{})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		run(t, billSide{bill: &postgres.Billing{Pool: e.console, Outbox: w}, console: e.consoleStore(t), op: op.ID, pg: &e,
			clean: func(c ...ids.ID) { e.clean(t, c...) },
			setStatus: func(c ids.ID, st domain.Status, r domain.Reason) {
				var reason any
				if r != "" {
					reason = string(r)
				}
				if _, err := e.owner.Exec(ctx, `UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = $3 WHERE clinic_id = $1`, c, string(st), reason); err != nil {
					t.Fatal(err)
				}
			},
			status: func(c ids.ID) (domain.Status, domain.Reason) {
				var st string
				var r *string
				if err := e.owner.QueryRow(ctx, `SELECT status::text, status_reason FROM tenancy.clinic WHERE clinic_id = $1`, c).Scan(&st, &r); err != nil {
					t.Fatal(err)
				}
				if r == nil {
					return domain.Status(st), ""
				}
				return domain.Status(st), domain.Reason(*r)
			},
			history: func(c ids.ID) []string {
				rows, err := e.owner.Query(ctx, `SELECT from_status::text, to_status::text, reason, actor FROM tenancy.status_history WHERE clinic_id = $1 AND actor <> 'platform:test' ORDER BY id`, c)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var out []string
				for rows.Next() {
					var from, to, reason, actor string
					if err := rows.Scan(&from, &to, &reason, &actor); err != nil {
						t.Fatal(err)
					}
					out = append(out, fmt.Sprintf("%s>%s %s by %s", from, to, reason, actor))
				}
				return out
			},
			events: func(c ids.ID) []billingEvent {
				rows, err := e.owner.Query(ctx, `SELECT type, payload::text FROM tenancy.outbox WHERE clinic_id = $1 AND type = ANY($2) ORDER BY occurred_at, id`, c, billEvent)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var out []billingEvent
				for rows.Next() {
					var typ, payload string
					if err := rows.Scan(&typ, &payload); err != nil {
						t.Fatal(err)
					}
					out = append(out, billingEvent{typ, decodeMap([]byte(payload))})
				}
				return out
			}})
	})
}

func decodeMap(raw []byte) map[string]any {
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	return m
}

func types(evs []billingEvent) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	slices.Sort(out)
	return out
}

func (s billSide) newClinic(t *testing.T, name string, kind domain.Kind) domain.Clinic {
	t.Helper()
	c := clinic(t, name)
	c.Kind = kind
	s.clean(c.ID)
	if _, err := s.console.Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	return c
}

func (s billSide) plan(t *testing.T, name string, kind domain.PlanKind, period domain.Period, price, credits int64) domain.Plan {
	t.Helper()
	p := domain.Plan{ID: ids.New(), Name: "test-pg-" + name + "-" + ids.New().String()[24:], Kind: kind, Period: period, PriceMinor: price, SMSCredits: credits, Active: true}
	if err := s.bill.UpsertPlan(context.Background(), p, s.op, bT0, func(context.Context, db.DBTX) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return p
}

func (s billSide) item(t *testing.T, c domain.Clinic, p domain.Plan, override *int64) domain.SubscriptionItem {
	t.Helper()
	it := domain.SubscriptionItem{ID: ids.New(), Clinic: c.ID, PlanID: p.ID, Override: override, StartsOn: day150(time.January, 1)}
	if err := s.bill.UpsertItem(context.Background(), it, 5, s.op, bT0, noEntry); err != nil {
		t.Fatal(err)
	}
	return it
}

// drafted makes a clinic with a platform fee and an SMS plan, takes its billing day to the 5th, and drafts
// its invoice for the cycle that began on 5 March.
func (s billSide) drafted(t *testing.T, name string) (domain.Clinic, domain.Invoice) {
	t.Helper()
	c := s.newClinic(t, name, domain.Real)
	fee := s.plan(t, "fee", domain.PlanPlatform, domain.Monthly, 5_000_00, 0)
	sms := s.plan(t, "sms", domain.PlanSMS, domain.Monthly, 1_500_00, 1000)
	s.item(t, c, fee, nil)
	s.item(t, c, sms, nil)
	inv, made, err := s.bill.Draft(context.Background(), c.ID, bT0, bT0)
	if err != nil || !made {
		t.Fatalf("Draft: %v, %v", made, err)
	}
	return c, inv
}

func (s billSide) issue(t *testing.T, now time.Time, drafts ...ids.ID) []domain.Invoice {
	t.Helper()
	out, err := s.bill.Issue(context.Background(), drafts, "", s.op, now, domain.DueDays, noInvoice)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (s billSide) pay(t *testing.T, inv ids.ID, amount int64, method domain.PayMethod, ref string, now time.Time) ports.PaymentResult {
	t.Helper()
	res, err := s.bill.RecordPayment(context.Background(), domain.Payment{ID: ids.New(), Invoice: inv, AmountMinor: amount, Method: method, Reference: ref, ReceivedOn: domain.Day(now), By: s.op, At: now}, now, noInvoice)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPlansAreKeptByNameAndTheirKindIsFixed(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		s.newClinic(t, "anchor", domain.Real) // makes sure cleanup runs
		p := s.plan(t, "b-platform", domain.PlanPlatform, domain.Monthly, 5_000_00, 0)
		q := s.plan(t, "a-sms", domain.PlanSMS, domain.Monthly, 1_500_00, 1000)

		list, err := s.bill.Plans(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var mine []domain.Plan
		for _, x := range list {
			if x.ID == p.ID || x.ID == q.ID {
				mine = append(mine, x)
			}
		}
		if len(mine) != 2 || mine[0] != q || mine[1] != p {
			t.Fatalf("plans %+v", mine)
		}

		// A price, a name and being on offer change; the plan stays one plan.
		p.PriceMinor, p.Active, p.Name = 6_000_00, false, p.Name+"-renamed"
		entries := 0
		if err := s.bill.UpsertPlan(ctx, p, s.op, bT0, func(context.Context, db.DBTX) error { entries++; return nil }); err != nil || entries != 1 {
			t.Fatalf("change: %v, entries %d", err, entries)
		}
		list, _ = s.bill.Plans(ctx)
		if i := slices.IndexFunc(list, func(x domain.Plan) bool { return x.ID == p.ID }); i < 0 || list[i] != p {
			t.Errorf("read back %+v", list)
		}

		// What it is cannot change: invoices and subscriptions refer to it.
		moved := p
		moved.Kind, moved.Period = domain.PlanSetup, domain.Once
		if err := s.bill.UpsertPlan(ctx, moved, s.op, bT0, noEntry); !errors.Is(err, ports.ErrPlanKindFixed) {
			t.Errorf("changing the kind: %v", err)
		}
		// The entry and the plan go together.
		boom := errors.New("audit is down")
		fresh := domain.Plan{ID: ids.New(), Name: "test-pg-fresh-" + ids.New().String()[24:], Kind: domain.PlanSetup, Period: domain.Once, PriceMinor: 1, Active: true}
		if err := s.bill.UpsertPlan(ctx, fresh, s.op, bT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		list, _ = s.bill.Plans(ctx)
		if slices.ContainsFunc(list, func(x domain.Plan) bool { return x.ID == fresh.ID }) {
			t.Error("a plan was kept without its entry")
		}
	})
}

func TestASubscriptionIsKeptWithItsBillingDayAndEventAndOnlyForItsOwnClinic(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		a, b := s.newClinic(t, "a", domain.Real), s.newClinic(t, "b", domain.Real)
		fee := s.plan(t, "fee", domain.PlanPlatform, domain.Monthly, 5_000_00, 0)

		if acc, err := s.bill.Account(ctx, a.ID); err != nil || acc.BillingDay != 0 || len(acc.Items) != 0 {
			t.Fatalf("a clinic with nothing: %+v, %v", acc, err)
		}
		// Unknown things.
		it := domain.SubscriptionItem{ID: ids.New(), Clinic: a.ID, PlanID: fee.ID, StartsOn: day150(time.March, 1)}
		if err := s.bill.UpsertItem(ctx, domain.SubscriptionItem{ID: ids.New(), Clinic: ids.New(), PlanID: fee.ID, StartsOn: it.StartsOn}, 5, s.op, bT0, noEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
		if err := s.bill.UpsertItem(ctx, domain.SubscriptionItem{ID: ids.New(), Clinic: a.ID, PlanID: ids.New(), StartsOn: it.StartsOn}, 5, s.op, bT0, noEntry); !errors.Is(err, ports.ErrNoPlan) {
			t.Errorf("an unknown plan: %v", err)
		}
		if acc, _ := s.bill.Account(ctx, a.ID); acc.BillingDay != 0 {
			t.Errorf("a failed item made an account: %+v", acc)
		}

		entries := 0
		rec := func(context.Context, db.DBTX) error { entries++; return nil }
		own := int64(4_000_00)
		it.Override = &own
		if err := s.bill.UpsertItem(ctx, it, 9, s.op, bT0, rec); err != nil || entries != 1 {
			t.Fatalf("UpsertItem: %v, entries %d", err, entries)
		}
		acc, err := s.bill.Account(ctx, a.ID)
		if err != nil || acc.BillingDay != 9 || len(acc.Items) != 1 {
			t.Fatalf("account %+v, %v", acc, err)
		}
		got := acc.Items[0]
		if got.Item.ID != it.ID || got.Item.Override == nil || *got.Item.Override != own || !got.Item.StartsOn.Equal(it.StartsOn) || got.Item.EndsOn != nil || got.Item.BilledThrough != nil || got.Plan.ID != fee.ID || got.Plan.PriceMinor != 5_000_00 {
			t.Errorf("item %+v", got)
		}
		if ev := s.events(a.ID); len(ev) != 1 || ev[0].Type != domain.EventPlanChanged || ev[0].Payload["item_id"] != it.ID.String() {
			t.Errorf("events %+v", ev)
		}

		// A billing day already set is not changed by a new item; the operator sets it on purpose.
		if err := s.bill.UpsertItem(ctx, domain.SubscriptionItem{ID: ids.New(), Clinic: a.ID, PlanID: fee.ID, StartsOn: it.StartsOn}, 20, s.op, bT0, noEntry); err != nil {
			t.Fatal(err)
		}
		if acc, _ := s.bill.Account(ctx, a.ID); acc.BillingDay != 9 || len(acc.Items) != 2 {
			t.Errorf("account %+v", acc)
		}
		if err := s.bill.SetBillingDay(ctx, a.ID, 15, s.op, bT0, rec); err != nil || entries != 2 {
			t.Fatalf("SetBillingDay: %v, entries %d", err, entries)
		}
		if acc, _ := s.bill.Account(ctx, a.ID); acc.BillingDay != 15 {
			t.Errorf("billing day %d", acc.BillingDay)
		}
		// Setting a day for a clinic with no account makes one.
		if err := s.bill.SetBillingDay(ctx, b.ID, 3, s.op, bT0, noEntry); err != nil {
			t.Fatal(err)
		}
		if acc, _ := s.bill.Account(ctx, b.ID); acc.BillingDay != 3 {
			t.Errorf("billing day %d", acc.BillingDay)
		}
		if err := s.bill.SetBillingDay(ctx, ids.New(), 3, s.op, bT0, noEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}

		// An item belongs to its clinic: another clinic cannot take it over by using its id.
		stolen := it
		stolen.Clinic = b.ID
		if err := s.bill.UpsertItem(ctx, stolen, 5, s.op, bT0, noEntry); !errors.Is(err, ports.ErrItemElsewhere) {
			t.Errorf("an item of another clinic: %v", err)
		}
		if acc, _ := s.bill.Account(ctx, b.ID); len(acc.Items) != 0 {
			t.Errorf("clinic b took the item: %+v", acc.Items)
		}

		// The entry and the change go together.
		boom := errors.New("audit is down")
		if err := s.bill.UpsertItem(ctx, domain.SubscriptionItem{ID: ids.New(), Clinic: b.ID, PlanID: fee.ID, StartsOn: it.StartsOn}, 5, s.op, bT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if err := s.bill.SetBillingDay(ctx, b.ID, 20, s.op, bT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if acc, _ := s.bill.Account(ctx, b.ID); len(acc.Items) != 0 || acc.BillingDay != 3 {
			t.Errorf("something was kept without its entry: %+v", acc)
		}
		if n := len(s.events(b.ID)); n != 0 {
			t.Errorf("%d events for a change that was undone", n)
		}
	})
}

func TestADraftIsMadeOncePerCycleAndOnlyForRealClinicsThatAreBilled(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, inv := s.drafted(t, "cycle")
		if inv.Status != domain.InvoiceDraft || inv.Clinic != c.ID || !inv.PeriodStart.Equal(day150(time.March, 5)) || !inv.PeriodEnd.Equal(day150(time.April, 5)) ||
			inv.TotalMinor != 6_500_00 || len(inv.Lines) != 2 || inv.Currency != "KES" || inv.Number != "" {
			t.Fatalf("the draft: %+v", inv)
		}
		// The second run of the batch makes nothing and changes nothing.
		again, made, err := s.bill.Draft(ctx, c.ID, bT0.Add(48*time.Hour), bT0)
		if err != nil || made || again.ID != (ids.ID{}) {
			t.Fatalf("a second Draft: %+v, %v, %v", again, made, err)
		}
		read, err := s.bill.Invoice(ctx, inv.ID)
		if err != nil || read.ID != inv.ID || read.Status != domain.InvoiceDraft || len(read.Lines) != 2 || read.TotalMinor != inv.TotalMinor {
			t.Fatalf("read back %+v, %v", read, err)
		}
		if read.Lines[0].Kind != domain.LinePlatform || read.Lines[1].Kind != domain.LineSMSPlan || read.Lines[1].SMSCredits != 1000 {
			t.Errorf("lines %+v", read.Lines)
		}
		acc, _ := s.bill.Account(ctx, c.ID)
		for _, ip := range acc.Items {
			if ip.Item.BilledThrough == nil || !ip.Item.BilledThrough.Equal(day150(time.April, 5)) {
				t.Errorf("item billed through %v", ip.Item.BilledThrough)
			}
		}
		// The next cycle is its own invoice.
		next, made, err := s.bill.Draft(ctx, c.ID, day150(time.April, 6), bT0)
		if err != nil || !made || !next.PeriodStart.Equal(day150(time.April, 5)) || next.ID == inv.ID {
			t.Errorf("next cycle: %+v, %v, %v", next, made, err)
		}

		// A demo clinic is never billed, even with an item; a clinic with no account has nothing to bill.
		demo := s.newClinic(t, "demo", domain.Demo)
		s.item(t, demo, s.plan(t, "demo-fee", domain.PlanPlatform, domain.Monthly, 100, 0), nil)
		if _, made, err := s.bill.Draft(ctx, demo.ID, bT0, bT0); made || err != nil {
			t.Errorf("a demo clinic was drafted: %v, %v", made, err)
		}
		bare := s.newClinic(t, "bare", domain.Real)
		if _, made, err := s.bill.Draft(ctx, bare.ID, bT0, bT0); made || err != nil {
			t.Errorf("a clinic with no account was drafted: %v, %v", made, err)
		}

		// Who the batch looks at: real clinics with an account that are not archived.
		billable, err := s.bill.BillableClinics(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(billable, c.ID) || slices.Contains(billable, demo.ID) || slices.Contains(billable, bare.ID) {
			t.Errorf("billable %v", billable)
		}
		for _, st := range []domain.Status{domain.PendingSetup, domain.Active, domain.PastDue} {
			s.setStatus(c.ID, st, "")
			if b, _ := s.bill.BillableClinics(ctx); !slices.Contains(b, c.ID) {
				t.Errorf("a clinic that is %s is not billed", st)
			}
		}
		s.setStatus(c.ID, domain.Suspended, domain.Nonpayment)
		if b, _ := s.bill.BillableClinics(ctx); !slices.Contains(b, c.ID) {
			t.Error("a suspended clinic is not billed")
		}
		s.setStatus(c.ID, domain.Archived, "")
		if b, _ := s.bill.BillableClinics(ctx); slices.Contains(b, c.ID) {
			t.Error("an archived clinic is billed")
		}
	})
}

func TestEditingADraftKeepsWhatItBilledAndVoidingItPutsTheRestBack(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, inv := s.drafted(t, "edit")
		// Keep the platform fee, waive the SMS plan, add a goodwill line.
		lines := []domain.InvoiceLine{
			{Kind: domain.LinePlatform, Description: "Platform fee", Quantity: 1, UnitMinor: 5_000_00, AmountMinor: 5_000_00},
			{Kind: domain.LineAdjustment, Description: "Goodwill", Quantity: 1, UnitMinor: 0, AmountMinor: 0},
		}
		entries := 0
		got, err := s.bill.ReplaceDraftLines(ctx, inv.ID, lines, 5_000_00, func(context.Context, db.DBTX, ids.ID) error { entries++; return nil })
		if err != nil || entries != 1 || got.TotalMinor != 5_000_00 || len(got.Lines) != 2 || got.Lines[1].Description != "Goodwill" {
			t.Fatalf("ReplaceDraftLines: %+v, %v", got, err)
		}
		read, _ := s.bill.Invoice(ctx, inv.ID)
		if read.TotalMinor != 5_000_00 || len(read.Lines) != 2 || read.Lines[0].Description != "Platform fee" {
			t.Fatalf("read back %+v", read)
		}
		// An entry that fails leaves the draft as it was.
		boom := errors.New("audit is down")
		if _, err := s.bill.ReplaceDraftLines(ctx, inv.ID, nil, 0, func(context.Context, db.DBTX, ids.ID) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if again, _ := s.bill.Invoice(ctx, inv.ID); len(again.Lines) != 2 || again.TotalMinor != 5_000_00 {
			t.Errorf("the draft changed without its entry: %+v", again)
		}
		if _, err := s.bill.ReplaceDraftLines(ctx, ids.New(), lines, 1, noInvoice); !errors.Is(err, ports.ErrNoInvoice) {
			t.Errorf("an unknown invoice: %v", err)
		}

		// Voiding gives the platform fee back to the next batch; the waived SMS plan stays billed.
		if err := s.bill.VoidDraft(ctx, inv.ID, func(context.Context, db.DBTX, ids.ID) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if v, _ := s.bill.Invoice(ctx, inv.ID); v.Status != domain.InvoiceDraft {
			t.Errorf("voided without its entry: %s", v.Status)
		}
		if err := s.bill.VoidDraft(ctx, inv.ID, noInvoice); err != nil {
			t.Fatal(err)
		}
		if v, _ := s.bill.Invoice(ctx, inv.ID); v.Status != domain.InvoiceVoid {
			t.Errorf("status %s", v.Status)
		}
		if err := s.bill.VoidDraft(ctx, inv.ID, noInvoice); !errors.Is(err, ports.ErrNotDraft) {
			t.Errorf("voiding twice: %v", err)
		}
		if _, err := s.bill.ReplaceDraftLines(ctx, inv.ID, lines, 1, noInvoice); !errors.Is(err, ports.ErrNotDraft) {
			t.Errorf("editing a voided draft: %v", err)
		}
		redo, made, err := s.bill.Draft(ctx, c.ID, bT0, bT0)
		if err != nil || !made || len(redo.Lines) != 1 || redo.Lines[0].Kind != domain.LinePlatform || redo.TotalMinor != 5_000_00 {
			t.Fatalf("the next batch: %+v, %v, %v", redo, made, err)
		}
		if redo.ID == inv.ID {
			t.Error("the voided draft came back")
		}
		if err := s.bill.VoidDraft(ctx, ids.New(), noInvoice); !errors.Is(err, ports.ErrNoInvoice) {
			t.Errorf("an unknown invoice: %v", err)
		}
	})
}

func TestIssuingNumbersInvoicesInOrderAllOrNone(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		_, a := s.drafted(t, "a")
		_, b := s.drafted(t, "b")
		_, c := s.drafted(t, "c")

		first, err := s.bill.NextNumber(ctx, bT0)
		if err != nil {
			t.Fatal(err)
		}
		if first != "AP-INV-2150-000001" && s.pg == nil {
			t.Errorf("the first number of a fresh store: %s", first)
		}
		// A number the operator did not see is refused, and nothing is issued.
		if _, err := s.bill.Issue(ctx, []ids.ID{a.ID}, "AP-INV-2150-000009", s.op, bT0, domain.DueDays, noInvoice); !errors.Is(err, ports.ErrNumberStale) {
			t.Fatalf("a stale number: %v", err)
		}
		// One entry that fails undoes the whole batch, numbers included.
		boom := errors.New("audit is down")
		calls := 0
		if _, err := s.bill.Issue(ctx, []ids.ID{a.ID, b.ID}, first, s.op, bT0, domain.DueDays, func(context.Context, db.DBTX, ids.ID) error {
			if calls++; calls == 2 {
				return boom
			}
			return nil
		}); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		for _, id := range []ids.ID{a.ID, b.ID} {
			if v, _ := s.bill.Invoice(ctx, id); v.Status != domain.InvoiceDraft || v.Number != "" {
				t.Errorf("an invoice was issued by a batch that failed: %+v", v)
			}
		}
		if n, _ := s.bill.NextNumber(ctx, bT0); n != first {
			t.Errorf("a failed batch used numbers: next is %s, was %s", n, first)
		}
		if n := len(s.events(a.Clinic)); n != 2 { // the two plan.changed of drafted(), nothing issued
			t.Errorf("events of a failed batch: %+v", s.events(a.Clinic))
		}

		// Now for real: the order given is the order numbered.
		entries := []ids.ID{}
		out, err := s.bill.Issue(ctx, []ids.ID{c.ID, a.ID, b.ID}, first, s.op, bT0, domain.DueDays, func(_ context.Context, _ db.DBTX, id ids.ID) error { entries = append(entries, id); return nil })
		if err != nil || len(out) != 3 {
			t.Fatalf("Issue: %v, %v", out, err)
		}
		year, base := 2150, 0
		fmt.Sscanf(first, "AP-INV-%d-%d", &year, &base)
		for i, inv := range out {
			want := domain.Number(domain.SeriesInvoice, 2150, base+i)
			if inv.Number != want || inv.Status != domain.InvoiceIssued || inv.IssueDate == nil || !inv.IssueDate.Equal(day150(time.March, 10)) || inv.DueDate == nil || !inv.DueDate.Equal(day150(time.March, 17)) {
				t.Errorf("invoice %d: %+v, want number %s", i, inv, want)
			}
		}
		if !slices.Equal(entries, []ids.ID{c.ID, a.ID, b.ID}) {
			t.Errorf("entries %v", entries)
		}
		read, _ := s.bill.Invoice(ctx, a.ID)
		if read.Number != out[1].Number || read.Status != domain.InvoiceIssued || read.DueDate == nil || !read.DueDate.Equal(day150(time.March, 17)) {
			t.Errorf("read back %+v", read)
		}
		if ev := types(s.events(a.Clinic)); !slices.Contains(ev, domain.EventInvoiceIssued) {
			t.Errorf("events %v", ev)
		} else {
			for _, e := range s.events(a.Clinic) {
				if e.Type == domain.EventInvoiceIssued && (e.Payload["number"] != read.Number || e.Payload["due_date"] != "2150-03-17" || e.Payload["total_minor"] != float64(6_500_00)) {
					t.Errorf("payload %+v", e.Payload)
				}
			}
		}
		if n, _ := s.bill.NextNumber(ctx, bT0); n != domain.Number(domain.SeriesInvoice, 2150, base+3) {
			t.Errorf("next number %s", n)
		}
		// An issued invoice is not a draft any more; one that is not there is not an invoice.
		if _, err := s.bill.Issue(ctx, []ids.ID{a.ID}, "", s.op, bT0, domain.DueDays, noInvoice); !errors.Is(err, ports.ErrNotDraft) {
			t.Errorf("issuing twice: %v", err)
		}
		if _, err := s.bill.Issue(ctx, []ids.ID{ids.New()}, "", s.op, bT0, domain.DueDays, noInvoice); !errors.Is(err, ports.ErrNoInvoice) {
			t.Errorf("an unknown invoice: %v", err)
		}
		// The same draft twice in one batch is refused and numbers nothing.
		_, d := s.drafted(t, "d")
		before, _ := s.bill.NextNumber(ctx, bT0)
		if _, err := s.bill.Issue(ctx, []ids.ID{d.ID, d.ID}, "", s.op, bT0, domain.DueDays, noInvoice); !errors.Is(err, ports.ErrNotDraft) {
			t.Errorf("the same draft twice: %v", err)
		}
		if after, _ := s.bill.NextNumber(ctx, bT0); after != before {
			t.Errorf("numbers used: %s to %s", before, after)
		}
	})
}

func TestAnInvoiceWithNothingToBillIsNotIssued(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c := s.newClinic(t, "free", domain.Real)
		zero := int64(0)
		s.item(t, c, s.plan(t, "free", domain.PlanPlatform, domain.Monthly, 5_000_00, 0), &zero)
		inv, made, err := s.bill.Draft(ctx, c.ID, bT0, bT0)
		if err != nil || !made || inv.TotalMinor != 0 {
			t.Fatalf("Draft: %+v, %v, %v", inv, made, err)
		}
		before, _ := s.bill.NextNumber(ctx, bT0)
		if _, err := s.bill.Issue(ctx, []ids.ID{inv.ID}, "", s.op, bT0, domain.DueDays, noInvoice); !errors.Is(err, domain.ErrNothingToBill) {
			t.Errorf("a zero invoice: %v", err)
		}
		if after, _ := s.bill.NextNumber(ctx, bT0); after != before {
			t.Error("a number was used by a refused invoice")
		}
		// An empty draft too.
		if _, err := s.bill.ReplaceDraftLines(ctx, inv.ID, nil, 0, noInvoice); err != nil {
			t.Fatal(err)
		}
		if _, err := s.bill.Issue(ctx, []ids.ID{inv.ID}, "", s.op, bT0, domain.DueDays, noInvoice); !errors.Is(err, domain.ErrNothingToBill) {
			t.Errorf("an empty invoice: %v", err)
		}
	})
}

func TestPaymentsAreRecordedOnceEachAndTheLastOnePaysTheInvoice(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, draft := s.drafted(t, "pay")
		_, other := s.drafted(t, "other")
		out := s.issue(t, bT0, draft.ID, other.ID)
		inv, otherInv := out[0], out[1]
		ref := "SLK" + ids.New().String()[24:]

		pay := func(id ids.ID, amount int64, method domain.PayMethod, reference string) error {
			_, err := s.bill.RecordPayment(ctx, domain.Payment{ID: ids.New(), Invoice: id, AmountMinor: amount, Method: method, Reference: reference, ReceivedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, noInvoice)
			return err
		}
		// A draft takes no payment, and neither does an invoice that is not there.
		_, spare := s.drafted(t, "spare")
		if err := pay(spare.ID, 100, domain.PayMpesa, "DRAFT"+ref); !errors.Is(err, ports.ErrNotPayable) {
			t.Errorf("paying a draft: %v", err)
		}
		if err := pay(ids.New(), 100, domain.PayMpesa, "NONE"+ref); !errors.Is(err, ports.ErrNoInvoice) {
			t.Errorf("paying nothing: %v", err)
		}
		// More than is owed is refused, and the reference is not used up by it.
		if err := pay(inv.ID, inv.TotalMinor+1, domain.PayMpesa, ref); !errors.Is(err, ports.ErrOverBalance) {
			t.Errorf("overpaying: %v", err)
		}

		// A part payment leaves the invoice issued.
		res := s.pay(t, inv.ID, 2_000_00, domain.PayMpesa, ref, bT0)
		if res.Invoice.Status != domain.InvoiceIssued || res.Invoice.Balance() != 4_500_00 || res.Clinic.Changed() {
			t.Fatalf("a part payment: %+v", res)
		}
		// What is left, not the total, is the limit once something has been paid.
		if err := pay(inv.ID, 4_500_01, domain.PayMpesa, "OVER"+ref); !errors.Is(err, ports.ErrOverBalance) {
			t.Errorf("overpaying what is left: %v", err)
		}
		// The same reference is not recorded twice, on the same invoice or on another.
		if err := pay(inv.ID, 100, domain.PayMpesa, ref); !errors.Is(err, ports.ErrDuplicateReference) {
			t.Errorf("the same reference again: %v", err)
		}
		if err := pay(otherInv.ID, 100, domain.PayMpesa, ref); !errors.Is(err, ports.ErrDuplicateReference) {
			t.Errorf("the same reference on another invoice: %v", err)
		}
		// A different method may have the same number: a bank slip is not an M-Pesa code.
		if err := pay(otherInv.ID, 100, domain.PayBank, ref); err != nil {
			t.Errorf("the same text by another method: %v", err)
		}
		read, _ := s.bill.Invoice(ctx, inv.ID)
		if len(read.Payments) != 1 || read.Paid() != 2_000_00 || read.Payments[0].Reference != ref || read.Payments[0].By != s.op || !read.Payments[0].ReceivedOn.Equal(day150(time.March, 10)) {
			t.Errorf("payments %+v", read.Payments)
		}

		// An entry that fails undoes the payment, and the reference can be used again.
		boom := errors.New("audit is down")
		again := "AGAIN" + ref
		if _, err := s.bill.RecordPayment(ctx, domain.Payment{ID: ids.New(), Invoice: inv.ID, AmountMinor: 4_500_00, Method: domain.PayBank, Reference: again, ReceivedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0,
			func(context.Context, db.DBTX, ids.ID) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if r, _ := s.bill.Invoice(ctx, inv.ID); r.Status != domain.InvoiceIssued || len(r.Payments) != 1 {
			t.Errorf("a payment kept without its entry: %+v", r)
		}
		if ev := types(s.events(c.ID)); !slices.Equal(ev, []string{domain.EventInvoiceIssued, domain.EventPlanChanged, domain.EventPlanChanged}) {
			t.Errorf("events of a payment that was undone: %v", ev)
		}

		// The rest pays it: the invoice is paid, and messaging is told which lines add SMS credits, once.
		res = s.pay(t, inv.ID, 4_500_00, domain.PayBank, again, bT0)
		if res.Invoice.Status != domain.InvoicePaid || res.Invoice.Balance() != 0 {
			t.Fatalf("the last payment: %+v", res.Invoice)
		}
		var paid []billingEvent
		for _, e := range s.events(c.ID) {
			if e.Type == domain.EventInvoicePaid {
				paid = append(paid, e)
			}
		}
		if len(paid) != 1 || paid[0].Payload["number"] != inv.Number {
			t.Fatalf("invoice.paid events %+v", paid)
		}
		lines, _ := paid[0].Payload["sms_lines"].([]any)
		if len(lines) != 1 || lines[0].(map[string]any)["credits"] != float64(1000) || lines[0].(map[string]any)["line_id"] != read.Lines[1].ID.String() {
			t.Errorf("sms lines %+v", paid[0].Payload["sms_lines"])
		}
		// A paid invoice takes no more.
		if err := pay(inv.ID, 1, domain.PayOther, "LATE"+ref); !errors.Is(err, ports.ErrNotPayable) {
			t.Errorf("paying a paid invoice: %v", err)
		}
	})
}

func TestACreditNoteIsNumberedFromItsOwnSeriesAndNeverTakesOffMoreThanTheInvoice(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, draft := s.drafted(t, "credit")
		inv := s.issue(t, bT0, draft.ID)[0]
		credit := func(amount int64, reason string) (ports.CreditResult, error) {
			return s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: inv.ID, AmountMinor: amount, Reason: reason, IssuedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, noInvoice)
		}
		// A draft takes no credit note.
		_, spare := s.drafted(t, "spare")
		if _, err := s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: spare.ID, AmountMinor: 1, Reason: "x", IssuedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, noInvoice); !errors.Is(err, ports.ErrNotPayable) {
			t.Errorf("a credit note on a draft: %v", err)
		}
		if _, err := s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: ids.New(), AmountMinor: 1, Reason: "x", IssuedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, noInvoice); !errors.Is(err, ports.ErrNoInvoice) {
			t.Errorf("a credit note on nothing: %v", err)
		}
		if _, err := credit(inv.TotalMinor+1, "too much"); !errors.Is(err, ports.ErrCreditTooLarge) {
			t.Errorf("a credit note for more than the invoice: %v", err)
		}
		// A part credit lowers what is owed.
		first, err := credit(1_000_00, "goodwill")
		if err != nil || first.Invoice.Balance() != 5_500_00 || first.Invoice.Status != domain.InvoiceIssued || !strings.HasPrefix(first.Credit.Number, "AP-CN-2150-") {
			t.Fatalf("a part credit: %+v, %v", first, err)
		}
		// And together they cannot pass the total.
		if _, err := credit(5_500_01, "too much"); !errors.Is(err, ports.ErrCreditTooLarge) {
			t.Errorf("credits that together pass the total: %v", err)
		}
		// The numbers of the series follow one another.
		second, err := credit(500_00, "again")
		if err != nil || second.Credit.Number == first.Credit.Number {
			t.Fatalf("a second credit: %+v, %v", second, err)
		}
		var n1, n2 int
		fmt.Sscanf(first.Credit.Number, "AP-CN-2150-%d", &n1)
		fmt.Sscanf(second.Credit.Number, "AP-CN-2150-%d", &n2)
		if n2 != n1+1 {
			t.Errorf("credit numbers %s then %s", first.Credit.Number, second.Credit.Number)
		}
		read, _ := s.bill.Invoice(ctx, inv.ID)
		if len(read.Credits) != 2 || read.Credited() != 1_500_00 || read.Credits[0].Reason != "goodwill" || read.Credits[0].By != s.op {
			t.Errorf("credits %+v", read.Credits)
		}

		// Credit for the whole of what is left, with nothing paid, cancels the invoice.
		last, err := credit(5_000_00, "the clinic never took the service")
		if err != nil || last.Invoice.Status != domain.InvoiceVoid || last.Invoice.Balance() != 0 {
			t.Fatalf("the last credit: %+v, %v", last, err)
		}
		if ev := types(s.events(c.ID)); slices.Contains(ev, domain.EventInvoicePaid) {
			t.Errorf("a cancelled invoice was announced as paid: %v", ev)
		}
		// A voided invoice takes nothing more.
		if _, err := credit(1, "x"); !errors.Is(err, ports.ErrNotPayable) {
			t.Errorf("credit on a cancelled invoice: %v", err)
		}

		// An entry that fails undoes the credit note and gives its number back.
		_, d2 := s.drafted(t, "credit2")
		inv2 := s.issue(t, bT0, d2.ID)[0]
		boom := errors.New("audit is down")
		if _, err := s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: inv2.ID, AmountMinor: 100, Reason: "x", IssuedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, func(context.Context, db.DBTX, ids.ID) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		okc, err := s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: inv2.ID, AmountMinor: 100, Reason: "x", IssuedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, noInvoice)
		var n3 int
		fmt.Sscanf(okc.Credit.Number, "AP-CN-2150-%d", &n3)
		if err != nil || n3 != n2+2 {
			t.Errorf("after the failed one: %s (%v), want number %d", okc.Credit.Number, err, n2+2)
		}

		// A credit note on a paid invoice leaves it paid and announces nothing more.
		_, d3 := s.drafted(t, "credit3")
		inv3 := s.issue(t, bT0, d3.ID)[0]
		s.pay(t, inv3.ID, inv3.TotalMinor, domain.PayBank, "FULL"+ids.New().String()[24:], bT0)
		res, err := s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: inv3.ID, AmountMinor: inv3.TotalMinor, Reason: "paid twice by mistake", IssuedOn: day150(time.March, 10), By: s.op, At: bT0}, bT0, noInvoice)
		if err != nil || res.Invoice.Status != domain.InvoicePaid {
			t.Errorf("credit on a paid invoice: %+v, %v", res, err)
		}
		paidEvents := 0
		for _, e := range s.events(d3.Clinic) {
			if e.Type == domain.EventInvoicePaid {
				paidEvents++
			}
		}
		if paidEvents != 1 {
			t.Errorf("%d invoice.paid events", paidEvents)
		}
	})
}

func TestTheClockTurnsLateInvoicesIntoPastDueAndSuspendedAndPaymentTurnsThemBack(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, draft := s.drafted(t, "clock")
		s.setStatus(c.ID, domain.Active, "")
		inv := s.issue(t, bT0, draft.ID)[0] // due on 17 March
		at := func(d int) time.Time { return time.Date(2150, 3, d, 7, 0, 0, 0, time.UTC) }
		reconcile := func(now time.Time) domain.ClockOutcome {
			t.Helper()
			out, err := s.bill.Reconcile(ctx, c.ID, now, "system:billing-clock")
			if err != nil {
				t.Fatal(err)
			}
			return out
		}

		// Not late on the due day itself; the clock has nothing to say about a clinic that is not late.
		if out := reconcile(at(17)); out.Changed() || len(out.Reminders) != 0 {
			t.Fatalf("on the due day: %+v", out)
		}
		clinics, _ := s.bill.ClockClinics(ctx, at(17))
		if slices.Contains(clinics, c.ID) {
			t.Error("a clinic that is not late is on the clock's list")
		}
		clinics, _ = s.bill.ClockClinics(ctx, at(18))
		if !slices.Contains(clinics, c.ID) {
			t.Error("a clinic with a late invoice is not on the clock's list")
		}

		// One day late: past due, and the first reminder.
		out := reconcile(at(18))
		if out.From != domain.Active || out.To != domain.PastDue || len(out.Reminders) != 1 || out.Reminders[0].DaysLate != 1 || out.Reminders[0].Invoice != inv.ID {
			t.Fatalf("one day late: %+v", out)
		}
		if st, _ := s.status(c.ID); st != domain.PastDue {
			t.Errorf("status %s", st)
		}
		// Running it again, or twice at once, changes nothing and tells nobody twice.
		if out := reconcile(at(18)); out.Changed() || len(out.Reminders) != 0 {
			t.Errorf("a second run: %+v", out)
		}
		if out := reconcile(at(19)); out.Changed() || len(out.Reminders) != 0 {
			t.Errorf("two days late: %+v", out)
		}
		if out := reconcile(at(20)); len(out.Reminders) != 1 || out.Reminders[0].DaysLate != 3 {
			t.Errorf("three days late: %+v", out)
		}
		// A run that skipped days raises every reminder it missed, once.
		if out := reconcile(at(24)); len(out.Reminders) != 1 || out.Reminders[0].DaysLate != 7 || out.Changed() {
			t.Errorf("seven days late: %+v", out)
		}
		if out := reconcile(at(30)); out.Changed() || len(out.Reminders) != 0 {
			t.Errorf("thirteen days late: %+v", out)
		}
		// Fourteen days late: suspended for non-payment.
		out = reconcile(at(31))
		if out.From != domain.PastDue || out.To != domain.Suspended {
			t.Fatalf("fourteen days late: %+v", out)
		}
		if st, why := s.status(c.ID); st != domain.Suspended || why != domain.Nonpayment {
			t.Errorf("status %s %s", st, why)
		}
		if out := reconcile(at(31)); out.Changed() || len(out.Reminders) != 0 {
			t.Errorf("a second run: %+v", out)
		}
		clinics, _ = s.bill.ClockClinics(ctx, at(31))
		if !slices.Contains(clinics, c.ID) {
			t.Error("a suspended clinic is not on the clock's list")
		}
		wantHistory := []string{"ACTIVE>PAST_DUE OVERDUE by system:billing-clock", "PAST_DUE>SUSPENDED NONPAYMENT by system:billing-clock"}
		if h := s.history(c.ID); !slices.Equal(h, wantHistory) {
			t.Errorf("history %v", h)
		}
		got := types(s.events(c.ID))
		want := []string{domain.EventInvoiceIssued, domain.EventInvoiceOverdue, domain.EventInvoiceOverdue, domain.EventInvoiceOverdue, domain.EventPastDue, domain.EventPlanChanged, domain.EventPlanChanged, domain.EventSuspended}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("events %v, want %v", got, want)
		}
		for _, e := range s.events(c.ID) {
			if e.Type == domain.EventSuspended && (e.Payload["reason"] != "NONPAYMENT" || e.Payload["mode"] != "WIND_DOWN" || e.Payload["to"] != "SUSPENDED") {
				t.Errorf("suspended payload %+v", e.Payload)
			}
		}

		// A part payment does not bring the clinic back; paying all of it does, in the same step.
		res := s.pay(t, inv.ID, 1_000_00, domain.PayMpesa, "PART"+ids.New().String()[24:], at(31))
		if res.Clinic.Changed() {
			t.Errorf("a part payment moved the clinic: %+v", res.Clinic)
		}
		if st, _ := s.status(c.ID); st != domain.Suspended {
			t.Errorf("status after a part payment: %s", st)
		}
		res = s.pay(t, inv.ID, 5_500_00, domain.PayBank, "REST"+ids.New().String()[24:], at(31))
		if !res.Clinic.Changed() || res.Clinic.From != domain.Suspended || res.Clinic.To != domain.Active || res.Invoice.Status != domain.InvoicePaid {
			t.Fatalf("the payment that settles it: %+v", res)
		}
		if st, why := s.status(c.ID); st != domain.Active || why != "" {
			t.Errorf("status %s %s", st, why)
		}
		h := s.history(c.ID)
		if len(h) != 3 || h[2] != "SUSPENDED>ACTIVE PAID by platform:"+s.op.String() {
			t.Errorf("history %v", h)
		}
		if ev := types(s.events(c.ID)); !slices.Contains(ev, domain.EventReinstated) || !slices.Contains(ev, domain.EventInvoicePaid) {
			t.Errorf("events %v", ev)
		}
	})
}

func TestAClockThatWasNotRunningTellsTheClinicOnlyTheLatestReminderAndNeverTheOthersLater(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, d := s.drafted(t, "skipped")
		s.setStatus(c.ID, domain.Active, "")
		inv := s.issue(t, bT0, d.ID)[0]
		// Nobody ran the clock until nine days after the due date.
		out, err := s.bill.Reconcile(ctx, c.ID, time.Date(2150, 3, 26, 7, 0, 0, 0, time.UTC), "system:billing-clock")
		if err != nil || len(out.Reminders) != 1 || out.Reminders[0].DaysLate != 7 || out.Reminders[0].Invoice != inv.ID {
			t.Fatalf("%+v, %v", out, err)
		}
		again, err := s.bill.Reconcile(ctx, c.ID, time.Date(2150, 3, 27, 7, 0, 0, 0, time.UTC), "system:billing-clock")
		if err != nil || len(again.Reminders) != 0 {
			t.Errorf("the reminders it skipped came later: %+v, %v", again, err)
		}
		n := 0
		for _, e := range s.events(c.ID) {
			if e.Type == domain.EventInvoiceOverdue {
				n++
				if e.Payload["days_late"] != float64(7) || e.Payload["balance_minor"] != float64(6_500_00) || e.Payload["due_date"] != "2150-03-17" {
					t.Errorf("payload %+v", e.Payload)
				}
			}
		}
		if n != 1 {
			t.Errorf("%d reminders were raised", n)
		}
	})
}

func TestAClinicIsReinstatedOnlyWhenNothingIsLateAnyMoreAndOnlyIfItWasSuspendedForNonpayment(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, d1 := s.drafted(t, "two")
		s.setStatus(c.ID, domain.Active, "")
		first := s.issue(t, bT0, d1.ID)[0]
		// A second invoice for the next cycle, issued a week later.
		d2, made, err := s.bill.Draft(ctx, c.ID, day150(time.April, 6), bT0)
		if err != nil || !made {
			t.Fatal(made, err)
		}
		later := bT0.Add(7 * 24 * time.Hour)
		second := s.issue(t, later, d2.ID)[0] // due 24 March
		now := time.Date(2150, 4, 10, 7, 0, 0, 0, time.UTC)
		if _, err := s.bill.Reconcile(ctx, c.ID, now, "system:billing-clock"); err != nil {
			t.Fatal(err)
		}
		if st, why := s.status(c.ID); st != domain.Suspended || why != domain.Nonpayment {
			t.Fatalf("status %s %s", st, why)
		}
		// Paying one of two late invoices leaves the clinic suspended.
		res := s.pay(t, first.ID, first.TotalMinor, domain.PayBank, "ONE"+ids.New().String()[24:], now)
		if res.Clinic.Changed() {
			t.Errorf("paying one of two: %+v", res.Clinic)
		}
		if st, _ := s.status(c.ID); st != domain.Suspended {
			t.Errorf("status %s", st)
		}
		res = s.pay(t, second.ID, second.TotalMinor, domain.PayBank, "TWO"+ids.New().String()[24:], now)
		if res.Clinic.To != domain.Active {
			t.Errorf("paying both: %+v", res.Clinic)
		}

		// A clinic suspended for cause stays so however its invoices stand.
		cause, d := s.drafted(t, "cause")
		s.setStatus(cause.ID, domain.Suspended, domain.Cause)
		inv := s.issue(t, bT0, d.ID)[0]
		res = s.pay(t, inv.ID, inv.TotalMinor, domain.PayBank, "CAUSE"+ids.New().String()[24:], bT0)
		if res.Clinic.Changed() {
			t.Errorf("a clinic suspended for cause: %+v", res.Clinic)
		}
		if st, why := s.status(cause.ID); st != domain.Suspended || why != domain.Cause {
			t.Errorf("status %s %s", st, why)
		}
		// A credit note that wipes out what is late brings a clinic back too.
		cn, d4 := s.drafted(t, "creditback")
		s.setStatus(cn.ID, domain.Active, "")
		inv4 := s.issue(t, bT0, d4.ID)[0]
		if _, err := s.bill.Reconcile(ctx, cn.ID, time.Date(2150, 3, 20, 7, 0, 0, 0, time.UTC), "system:billing-clock"); err != nil {
			t.Fatal(err)
		}
		if st, _ := s.status(cn.ID); st != domain.PastDue {
			t.Fatalf("status %s", st)
		}
		cres, err := s.bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: inv4.ID, AmountMinor: inv4.TotalMinor, Reason: "billed in error", IssuedOn: day150(time.March, 20), By: s.op, At: bT0}, time.Date(2150, 3, 20, 7, 0, 0, 0, time.UTC), noInvoice)
		if err != nil || cres.Clinic.To != domain.Active {
			t.Errorf("a credit note that clears it: %+v, %v", cres, err)
		}
	})
}

func TestTheClockLeavesSetupDemoAndArchivedClinicsAlone(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		for name, tc := range map[string]struct {
			kind   domain.Kind
			status domain.Status
		}{"setup": {domain.Real, domain.PendingSetup}, "archived": {domain.Real, domain.Archived}, "demo": {domain.Demo, domain.Active}} {
			c, d := s.drafted(t, name)
			if tc.kind == domain.Demo {
				c = s.newClinic(t, "demo-late", domain.Demo)
				s.item(t, c, s.plan(t, "demo", domain.PlanPlatform, domain.Monthly, 100, 0), nil)
				d = domain.Invoice{}
			}
			s.setStatus(c.ID, tc.status, "")
			if !d.ID.IsZero() {
				s.issue(t, bT0, d.ID)
			}
			out, err := s.bill.Reconcile(ctx, c.ID, time.Date(2150, 6, 1, 7, 0, 0, 0, time.UTC), "system:billing-clock")
			if err != nil || out.Changed() {
				t.Errorf("%s: %+v, %v", name, out, err)
			}
			if st, _ := s.status(c.ID); st != tc.status {
				t.Errorf("%s: status %s", name, st)
			}
			if clinics, _ := s.bill.ClockClinics(ctx, time.Date(2150, 6, 1, 7, 0, 0, 0, time.UTC)); slices.Contains(clinics, c.ID) {
				t.Errorf("%s is on the clock's list", name)
			}
		}
		if _, err := s.bill.Reconcile(ctx, ids.New(), bT0, "system:billing-clock"); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
	})
}

func TestInvoicesAreListedNewestFirstAndCanBeFiltered(t *testing.T) {
	eachBillStore(t, func(t *testing.T, s billSide) {
		ctx := context.Background()
		c, d1 := s.drafted(t, "list")
		s.setStatus(c.ID, domain.Active, "")
		first := s.issue(t, bT0, d1.ID)[0]
		d2, _, _ := s.bill.Draft(ctx, c.ID, day150(time.April, 6), bT0.Add(time.Hour))
		s.pay(t, first.ID, 1_000_00, domain.PayBank, "LIST"+ids.New().String()[24:], bT0)

		all, err := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: c.ID, Today: bT0})
		if err != nil || len(all) != 2 || all[0].ID != d2.ID || all[1].ID != first.ID {
			t.Fatalf("all %+v, %v", all, err)
		}
		if all[1].Number != first.Number || all[1].BalanceMinor != 5_500_00 || all[1].TotalMinor != 6_500_00 || all[1].Slug != c.Slug.String() || all[1].DueDate == nil || all[0].Number != "" || all[0].DueDate != nil {
			t.Errorf("summaries %+v", all)
		}
		issued, _ := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: c.ID, Status: domain.InvoiceIssued, Today: bT0})
		drafts, _ := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: c.ID, Status: domain.InvoiceDraft, Today: bT0})
		if len(issued) != 1 || issued[0].ID != first.ID || len(drafts) != 1 || drafts[0].ID != d2.ID {
			t.Errorf("by status: %+v, %+v", issued, drafts)
		}
		// Overdue means issued, owing, and past its due date.
		if late, _ := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: c.ID, Overdue: true, Today: bT0.Add(7 * 24 * time.Hour)}); len(late) != 0 {
			t.Errorf("late on the due day: %+v", late)
		}
		if late, _ := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: c.ID, Overdue: true, Today: bT0.Add(8 * 24 * time.Hour)}); len(late) != 1 || late[0].ID != first.ID {
			t.Errorf("late the day after: %+v", late)
		}
		if one, _ := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: c.ID, Limit: 1, Today: bT0}); len(one) != 1 || one[0].ID != d2.ID {
			t.Errorf("limit: %+v", one)
		}
		if other, _ := s.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: ids.New(), Today: bT0}); len(other) != 0 {
			t.Errorf("another clinic's: %+v", other)
		}
		if _, err := s.bill.Invoice(ctx, ids.New()); !errors.Is(err, ports.ErrNoInvoice) {
			t.Errorf("an unknown invoice: %v", err)
		}
	})
}

// --- What only the database can show ----------------------------------------------------------

func newBillEnv(t *testing.T) (env, *postgres.Billing, ids.ID) {
	t.Helper()
	e := newEnv(t)
	op := e.operator(t)
	w, err := outbox.NewWriter("tenancy", clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	return e, &postgres.Billing{Pool: e.console, Outbox: w}, op.ID
}

func TestTheDatabaseRefusesToEditAnIssuedInvoiceItsLinesItsPaymentsOrItsNumbers(t *testing.T) {
	e, bill, op := newBillEnv(t)
	ctx := context.Background()
	side := billSide{bill: bill, console: e.consoleStore(t), op: op, clean: func(c ...ids.ID) { e.clean(t, c...) }}
	c, draft := side.drafted(t, "locked")
	// A draft's lines can be edited by the console role; once issued they cannot.
	if _, err := e.console.Exec(ctx, `UPDATE tenancy.invoice_line SET description = 'x' WHERE invoice_id = $1`, draft.ID); err != nil {
		t.Fatalf("editing a draft's line: %v", err)
	}
	inv := side.issue(t, bT0, draft.ID)[0]
	side.pay(t, inv.ID, 100, domain.PayMpesa, "LOCK"+ids.New().String()[24:], bT0)
	_, err := bill.AddCredit(ctx, domain.CreditNote{ID: ids.New(), Invoice: inv.ID, AmountMinor: 100, Reason: "x", IssuedOn: day150(time.March, 10), By: op, At: bT0}, bT0, noInvoice)
	if err != nil {
		t.Fatal(err)
	}

	refused := func(what, sql string, args ...any) {
		t.Helper()
		_, err := e.console.Exec(ctx, sql, args...)
		if err == nil {
			t.Errorf("%s was allowed", what)
			return
		}
		if code, _ := pgCode(err); code != "42501" {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused("raising an issued invoice's total", `UPDATE tenancy.invoice SET total_minor = total_minor + 1 WHERE invoice_id = $1`, inv.ID)
	refused("renumbering an issued invoice", `UPDATE tenancy.invoice SET number = 'AP-INV-2150-999999' WHERE invoice_id = $1`, inv.ID)
	refused("moving the due date", `UPDATE tenancy.invoice SET due_date = due_date + 30 WHERE invoice_id = $1`, inv.ID)
	refused("moving an invoice to another clinic", `UPDATE tenancy.invoice SET clinic_id = $2 WHERE invoice_id = $1`, inv.ID, ids.New())
	refused("deleting an invoice", `DELETE FROM tenancy.invoice WHERE invoice_id = $1`, inv.ID)
	refused("truncating invoices", `TRUNCATE tenancy.invoice CASCADE`)
	refused("editing a line of an issued invoice", `UPDATE tenancy.invoice_line SET amount_minor = 1, unit_minor = 1 WHERE invoice_id = $1`, inv.ID)
	refused("deleting a line of an issued invoice", `DELETE FROM tenancy.invoice_line WHERE invoice_id = $1`, inv.ID)
	refused("adding a line to an issued invoice", `INSERT INTO tenancy.invoice_line (line_id, invoice_id, clinic_id, position, kind, description, quantity, unit_minor, amount_minor) VALUES ($1, $2, $3, 9, 'ADJUSTMENT', 'x', 1, 1, 1)`, ids.New(), inv.ID, c.ID)
	refused("editing a payment", `UPDATE tenancy.invoice_payment SET amount_minor = 1 WHERE invoice_id = $1`, inv.ID)
	refused("deleting a payment", `DELETE FROM tenancy.invoice_payment WHERE invoice_id = $1`, inv.ID)
	refused("truncating payments", `TRUNCATE tenancy.invoice_payment`)
	refused("editing a credit note", `UPDATE tenancy.credit_note SET amount_minor = 1 WHERE invoice_id = $1`, inv.ID)
	refused("deleting a credit note", `DELETE FROM tenancy.credit_note WHERE invoice_id = $1`, inv.ID)
	refused("truncating credit notes", `TRUNCATE tenancy.credit_note`)
	refused("truncating lines", `TRUNCATE tenancy.invoice_line CASCADE`)

	// An issued invoice cannot go back to a draft, and a void one never comes back.
	refused("taking an invoice back to draft", `UPDATE tenancy.invoice SET status = 'DRAFT' WHERE invoice_id = $1`, inv.ID)
	_, d2 := side.drafted(t, "voided")
	if err := bill.VoidDraft(ctx, d2.ID, noInvoice); err != nil {
		t.Fatal(err)
	}
	refused("reviving a void invoice", `UPDATE tenancy.invoice SET status = 'DRAFT' WHERE invoice_id = $1`, d2.ID)
	// The status itself is allowed to follow the money.
	if _, err := e.console.Exec(ctx, `UPDATE tenancy.invoice SET status = 'ISSUED' WHERE invoice_id = $1`, inv.ID); err != nil {
		t.Errorf("a no-op status change: %v", err)
	}
}

func pgCode(err error) (string, string) {
	var pge interface {
		SQLState() string
	}
	if errors.As(err, &pge) {
		return pge.SQLState(), ""
	}
	return "", ""
}

func TestTheDatabaseKeepsOneInvoicePerPeriodAndOneNumberPerInvoice(t *testing.T) {
	e, bill, op := newBillEnv(t)
	ctx := context.Background()
	side := billSide{bill: bill, console: e.consoleStore(t), op: op, clean: func(c ...ids.ID) { e.clean(t, c...) }}
	c, draft := side.drafted(t, "unique")
	// Another invoice for the same clinic and period is refused while the first is live...
	_, err := e.console.Exec(ctx, `INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, created_at) VALUES ($1, $2, $3, $4, 'DRAFT', 1, now())`,
		ids.New(), c.ID, draft.PeriodStart, draft.PeriodEnd)
	if code, _ := pgCode(err); code != "23505" {
		t.Errorf("a second invoice for the period: %v", err)
	}
	// ...and allowed once it is void, because the period is free again.
	if err := bill.VoidDraft(ctx, draft.ID, noInvoice); err != nil {
		t.Fatal(err)
	}
	if _, err := e.console.Exec(ctx, `INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, created_at) VALUES ($1, $2, $3, $4, 'DRAFT', 1, now())`,
		ids.New(), c.ID, draft.PeriodStart, draft.PeriodEnd); err != nil {
		t.Errorf("the period of a void invoice: %v", err)
	}
	// An issued invoice must have a number and dates; a draft none of them.
	for name, sql := range map[string]string{
		"a numbered draft":             `INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, number, total_minor, created_at) VALUES ($1, $2, '2150-08-01', '2150-09-01', 'DRAFT', 'AP-INV-2150-000777', 1, now())`,
		"an unnumbered issued invoice": `INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, issue_date, due_date, created_at) VALUES ($1, $2, '2150-08-01', '2150-09-01', 'ISSUED', 1, '2150-08-01', '2150-08-08', now())`,
		"a negative total":             `INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, created_at) VALUES ($1, $2, '2150-08-01', '2150-09-01', 'DRAFT', -1, now())`,
		"a backwards period":           `INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, created_at) VALUES ($1, $2, '2150-09-01', '2150-08-01', 'DRAFT', 1, now())`,
	} {
		if _, err := e.console.Exec(ctx, sql, ids.New(), c.ID); err == nil {
			t.Errorf("%s was allowed", name)
		}
	}
	// A payment, a line and a credit note cannot be made up for an invoice of another clinic.
	other := side.newClinic(t, "other", domain.Real)
	_, d := side.drafted(t, "owner")
	inv := side.issue(t, bT0, d.ID)[0]
	if _, err := e.console.Exec(ctx, `INSERT INTO tenancy.invoice_payment (payment_id, invoice_id, clinic_id, amount_minor, method, reference, received_on, recorded_by, recorded_at) VALUES ($1, $2, $3, 1, 'BANK', 'MIXED-UP-1', '2150-03-10', $4, now())`,
		ids.New(), inv.ID, other.ID, op); err == nil {
		t.Error("a payment for an invoice of another clinic")
	}
	// Numbers: no two invoices share one, even if the trigger that guards them were off.
	_, d2 := side.drafted(t, "second")
	inv2 := side.issue(t, bT0, d2.ID)[0]
	tx, err := e.owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `UPDATE tenancy.invoice SET number = $2 WHERE invoice_id = $1`, inv2.ID, inv.Number)
	if code, _ := pgCode(err); code != "23505" {
		t.Errorf("two invoices with one number: %v", err)
	}
}

// Many issuers at once take turns on the counter: numbers are distinct and follow one another, and the
// ones a failed issue took are given back (design test T9).
func TestInvoiceNumbersHaveNoGapsAndNoDuplicatesUnderConcurrentIssuing(t *testing.T) {
	e, bill, op := newBillEnv(t)
	ctx := context.Background()
	side := billSide{bill: bill, console: e.consoleStore(t), op: op, clean: func(c ...ids.ID) { e.clean(t, c...) }}
	const n = 12
	var drafts []ids.ID
	for i := 0; i < n; i++ {
		_, d := side.drafted(t, fmt.Sprintf("race%d", i))
		drafts = append(drafts, d.ID)
	}
	// Four of the twelve fail after taking a number, as an audit write that errors would.
	boom := errors.New("audit is down")
	var wg sync.WaitGroup
	numbers := make([]string, n)
	errs := make([]error, n)
	for i := range drafts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := noInvoice
			if i%3 == 0 {
				rec = func(context.Context, db.DBTX, ids.ID) error { return boom }
			}
			out, err := bill.Issue(ctx, []ids.ID{drafts[i]}, "", op, bT0, domain.DueDays, rec)
			errs[i] = err
			if err == nil {
				numbers[i] = out[0].Number
			}
		}()
	}
	wg.Wait()
	var got []int
	for i := range drafts {
		switch {
		case i%3 == 0 && !errors.Is(errs[i], boom):
			t.Errorf("issue %d: %v", i, errs[i])
		case i%3 != 0 && errs[i] != nil:
			t.Errorf("issue %d: %v", i, errs[i])
		case i%3 != 0:
			var k int
			fmt.Sscanf(numbers[i], "AP-INV-2150-%d", &k)
			got = append(got, k)
		}
	}
	slices.Sort(got)
	if len(got) != 8 {
		t.Fatalf("%d numbers: %v", len(got), got)
	}
	for i := 1; i < len(got); i++ {
		if got[i] != got[i-1]+1 {
			t.Fatalf("numbers with a gap or a repeat: %v", got)
		}
	}
	if got[0] != 1 {
		t.Errorf("numbers start at %d, and the failed issues should have given theirs back", got[0])
	}
	for i := range drafts {
		if i%3 != 0 {
			continue
		}
		if v, _ := bill.Invoice(ctx, drafts[i]); v.Status != domain.InvoiceDraft {
			t.Errorf("a failed issue left %s", v.Status)
		}
	}
}

// Two payments with one reference racing: one wins, the other is a duplicate (design test T10).
func TestTheSamePaymentReferenceRecordedAtTheSameTimeIsRecordedOnce(t *testing.T) {
	e, bill, op := newBillEnv(t)
	ctx := context.Background()
	side := billSide{bill: bill, console: e.consoleStore(t), op: op, clean: func(c ...ids.ID) { e.clean(t, c...) }}
	_, a := side.drafted(t, "refa")
	_, b := side.drafted(t, "refb")
	out := side.issue(t, bT0, a.ID, b.ID)
	ref := "RACE" + ids.New().String()[24:]
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = bill.RecordPayment(ctx, domain.Payment{ID: ids.New(), Invoice: out[i%2].ID, AmountMinor: 100, Method: domain.PayMpesa, Reference: ref, ReceivedOn: day150(time.March, 10), By: op, At: bT0}, bT0, noInvoice)
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ports.ErrDuplicateReference):
			t.Errorf("a loser: %v", err)
		}
	}
	if won != 1 {
		t.Errorf("%d payments were recorded with one reference", won)
	}
	// Payments against one invoice at once cannot together pass its balance.
	_, d := side.drafted(t, "overpay")
	inv := side.issue(t, bT0, d.ID)[0]
	var wg2 sync.WaitGroup
	var mu sync.Mutex
	paid := int64(0)
	for i := 0; i < 8; i++ {
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			if _, err := bill.RecordPayment(ctx, domain.Payment{ID: ids.New(), Invoice: inv.ID, AmountMinor: inv.TotalMinor / 2, Method: domain.PayBank, Reference: fmt.Sprintf("SPLIT-%d-%s", i, ids.New().String()[24:]), ReceivedOn: day150(time.March, 10), By: op, At: bT0}, bT0, noInvoice); err == nil {
				mu.Lock()
				paid += inv.TotalMinor / 2
				mu.Unlock()
			}
		}()
	}
	wg2.Wait()
	if v, _ := bill.Invoice(ctx, inv.ID); v.Paid() != paid || v.Paid() > v.TotalMinor {
		t.Errorf("paid %d of %d, recorded %d", v.Paid(), v.TotalMinor, paid)
	}
}

func TestTheClinicsOwnRoleReadsItsBillingButNotWhoRecordedWhatAndChangesNothing(t *testing.T) {
	e, bill, op := newBillEnv(t)
	ctx := context.Background()
	side := billSide{bill: bill, console: e.consoleStore(t), op: op, clean: func(c ...ids.ID) { e.clean(t, c...) }}
	c, d := side.drafted(t, "own")
	inv := side.issue(t, bT0, d.ID)[0]
	side.pay(t, inv.ID, 100, domain.PayMpesa, "OWN"+ids.New().String()[24:], bT0)

	read := func(clinic ids.ID, sql string, args ...any) (int, error) {
		tx, err := e.app.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if clinic != (ids.ID{}) {
			if _, err := tx.Exec(ctx, `SELECT set_config('app.clinic_id', $1, true)`, clinic.String()); err != nil {
				t.Fatal(err)
			}
		}
		var n int
		err = tx.QueryRow(ctx, sql, args...).Scan(&n)
		return n, err
	}
	const count = `SELECT count(*) FROM tenancy.invoice WHERE clinic_id = $1`
	if n, err := read(c.ID, count, c.ID); err != nil || n != 1 {
		t.Errorf("its own invoice: %d, %v", n, err)
	}
	if n, err := read(ids.New(), count, c.ID); err != nil || n != 0 {
		t.Errorf("another clinic's invoice: %d, %v", n, err)
	}
	if n, err := read(c.ID, `SELECT count(*) FROM tenancy.invoice_payment`); err != nil || n != 1 {
		t.Errorf("its payments: %d, %v", n, err)
	}
	// Not the operator's id, and nothing it can change.
	for name, sql := range map[string]string{
		"who recorded a payment":          `SELECT count(recorded_by) FROM tenancy.invoice_payment`,
		"who issued an invoice":           `SELECT count(issued_by) FROM tenancy.invoice`,
		"the pdf key":                     `SELECT count(pdf_object_key) FROM tenancy.invoice`,
		"what an item was billed through": `SELECT count(billed_through) FROM tenancy.subscription_item`,
		"the plans":                       `SELECT count(*) FROM tenancy.plan`,
		"the counters":                    `SELECT count(*) FROM tenancy.invoice_counter`,
	} {
		if _, err := read(c.ID, sql); err == nil {
			t.Errorf("%s can be read by the clinic's role", name)
		}
	}
	for name, sql := range map[string]string{
		"a payment":  `INSERT INTO tenancy.invoice_payment (payment_id, invoice_id, clinic_id, amount_minor, method, reference, received_on, recorded_by, recorded_at) VALUES (gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), 1, 'BANK', 'X1234', now(), gen_random_uuid(), now())`,
		"the total":  `UPDATE tenancy.invoice SET total_minor = 0`,
		"an invoice": `DELETE FROM tenancy.invoice`,
	} {
		tx, _ := e.app.Begin(ctx)
		_, err := tx.Exec(ctx, sql)
		tx.Rollback(ctx) //nolint:errcheck
		if err == nil {
			t.Errorf("the clinic's role can change %s", name)
		}
	}
}

func TestTheClockSetsAndClearsTheSuspensionTime(t *testing.T) {
	e, bill, op := newBillEnv(t)
	ctx := context.Background()
	side := billSide{bill: bill, console: e.consoleStore(t), op: op, clean: func(c ...ids.ID) { e.clean(t, c...) }}
	c, d := side.drafted(t, "stamp")
	if _, err := e.owner.Exec(ctx, `UPDATE tenancy.clinic SET status = 'ACTIVE' WHERE clinic_id = $1`, c.ID); err != nil {
		t.Fatal(err)
	}
	inv := side.issue(t, bT0, d.ID)[0]
	now := time.Date(2150, 4, 5, 7, 0, 0, 0, time.UTC)
	if _, err := bill.Reconcile(ctx, c.ID, now, "system:billing-clock"); err != nil {
		t.Fatal(err)
	}
	var at *time.Time
	if err := e.owner.QueryRow(ctx, `SELECT suspended_at FROM tenancy.clinic WHERE clinic_id = $1`, c.ID).Scan(&at); err != nil || at == nil || !at.Equal(now) {
		t.Errorf("suspended at %v, %v", at, err)
	}
	side.pay(t, inv.ID, inv.TotalMinor, domain.PayBank, "STAMP"+ids.New().String()[24:], now)
	if err := e.owner.QueryRow(ctx, `SELECT suspended_at FROM tenancy.clinic WHERE clinic_id = $1`, c.ID).Scan(&at); err != nil || at != nil {
		t.Errorf("suspended at %v after paying, %v", at, err)
	}
}

var _ = pgx.ErrNoRows
