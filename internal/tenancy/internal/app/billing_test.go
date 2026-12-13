package app_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

var (
	noEntry   = func(context.Context, db.DBTX) error { return nil }
	noInvoice = func(context.Context, db.DBTX, ids.ID) error { return nil }
)

func (r *rig) plan(t *testing.T, name string, kind domain.PlanKind, period domain.Period, price, credits int64) domain.Plan {
	t.Helper()
	p, err := r.bill.SavePlan(r.operator(), domain.PlanInput{ID: ids.New(), Name: name, Kind: string(kind), Period: string(period), PriceMinor: price, SMSCredits: credits, Active: true}, noEntry)
	if err != nil {
		t.Fatalf("plan %s: %v", name, err)
	}
	return p
}

func (r *rig) subscribe(t *testing.T, clinic ids.ID, p domain.Plan, override *int64) domain.SubscriptionItem {
	t.Helper()
	it, err := r.bill.SaveItem(r.operator(), clinic, domain.SubscriptionInput{ID: ids.New(), PlanID: p.ID, Override: override, StartsOn: "2026-11-01"}, noEntry)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	return it
}

// billed makes a real clinic with a platform fee and an SMS plan and drafts its invoice for December.
func (r *rig) billed(t *testing.T, slug string) (ids.ID, domain.Invoice) {
	t.Helper()
	clinic := r.create(t, slug)
	r.subscribe(t, clinic, r.plan(t, "Platform fee "+slug, domain.PlanPlatform, domain.Monthly, 5_000_00, 0), nil)
	r.subscribe(t, clinic, r.plan(t, "SMS "+slug, domain.PlanSMS, domain.Monthly, 1_500_00, 1000), nil)
	rep, err := r.bill.Generate(r.operator(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, inv := range rep.Drafted {
		if inv.Clinic == clinic {
			return clinic, inv
		}
	}
	t.Fatalf("no draft for %s: %+v", slug, rep)
	return ids.ID{}, domain.Invoice{}
}

func (r *rig) issue(t *testing.T, drafts ...ids.ID) []domain.Invoice {
	t.Helper()
	out, err := r.bill.Issue(r.operator(), drafts, "", noInvoice)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *rig) status(clinic ids.ID) domain.Status {
	c, _, _ := r.store.Find(context.Background(), clinic)
	return c.Status
}

func TestEveryBillingActionIsForTheOperatorAlone(t *testing.T) {
	r := newRig(t)
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	platformNoID := principal.With(context.Background(), principal.Principal{Kind: principal.Platform})
	someID := ids.New()
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "staff": staff, "platform with no id": platformNoID} {
		for what, call := range map[string]func() error{
			"Plans":         func() error { _, err := r.bill.Plans(ctx); return err },
			"SavePlan":      func() error { _, err := r.bill.SavePlan(ctx, domain.PlanInput{}, noEntry); return err },
			"Clinic":        func() error { _, err := r.bill.Clinic(ctx, someID); return err },
			"SetBillingDay": func() error { return r.bill.SetBillingDay(ctx, someID, 5, noEntry) },
			"SaveItem":      func() error { _, err := r.bill.SaveItem(ctx, someID, domain.SubscriptionInput{}, noEntry); return err },
			"Invoice":       func() error { _, _, err := r.bill.Invoice(ctx, someID); return err },
			"Invoices":      func() error { _, err := r.bill.Invoices(ctx, domain.InvoiceFilter{}); return err },
			"Generate":      func() error { _, err := r.bill.Generate(ctx, time.Time{}); return err },
			"EditDraft":     func() error { _, err := r.bill.EditDraft(ctx, someID, nil, noInvoice); return err },
			"VoidDraft":     func() error { return r.bill.VoidDraft(ctx, someID, noInvoice) },
			"NextNumber":    func() error { _, err := r.bill.NextNumber(ctx); return err },
			"Issue":         func() error { _, err := r.bill.Issue(ctx, []ids.ID{someID}, "", noInvoice); return err },
			"RecordPayment": func() error {
				_, err := r.bill.RecordPayment(ctx, someID, domain.PaymentInput{}, noInvoice)
				return err
			},
			"IssueCredit": func() error { _, err := r.bill.IssueCredit(ctx, someID, 1, "x", noInvoice); return err },
		} {
			if err := call(); !errors.Is(err, app.ErrNotAllowed) {
				t.Errorf("%s as %s: %v", what, name, err)
			}
		}
	}
	if n := len(r.store.BillingEvents()); n != 0 {
		t.Errorf("%d events from refused calls", n)
	}
}

func TestAPlanIsCheckedKeptWithItsEntryAndKeepsItsKind(t *testing.T) {
	r := newRig(t)
	if _, err := r.bill.SavePlan(r.operator(), domain.PlanInput{Name: "x", Kind: "GOLD"}, noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a bad plan: %v", err)
	}
	rec := &recorder{}
	p, err := r.bill.SavePlan(r.operator(), domain.PlanInput{ID: ids.New(), Name: " Fee ", Kind: "PLATFORM", Period: "MONTHLY", PriceMinor: 100, Active: true}, rec.record)
	if err != nil || p.Name != "Fee" || rec.calls != 1 {
		t.Fatalf("%+v, %v, entries %d", p, err, rec.calls)
	}
	// A change of price is a change of the same plan.
	if _, err := r.bill.SavePlan(r.operator(), domain.PlanInput{ID: p.ID, Name: "Fee", Kind: "PLATFORM", Period: "MONTHLY", PriceMinor: 200}, noEntry); err != nil {
		t.Fatal(err)
	}
	plans, _ := r.bill.Plans(r.operator())
	if len(plans) != 1 || plans[0].PriceMinor != 200 || plans[0].Active {
		t.Errorf("plans %+v", plans)
	}
	// What it is does not change, and the operator is told which field.
	_, err = r.bill.SavePlan(r.operator(), domain.PlanInput{ID: p.ID, Name: "Fee", Kind: "SETUP", Period: "ONCE", PriceMinor: 200}, noEntry)
	var v *domain.ValidationError
	if !errors.As(err, &v) || v.Fields[0].Field != "kind" {
		t.Errorf("changing the kind: %v", err)
	}
	// A failing entry keeps nothing.
	boom := errors.New("audit is down")
	if _, err := r.bill.SavePlan(r.operator(), domain.PlanInput{ID: ids.New(), Name: "Other", Kind: "SETUP", Period: "ONCE"}, (&recorder{err: boom}).record); !errors.Is(err, boom) {
		t.Errorf("a failing entry: %v", err)
	}
	if plans, _ := r.bill.Plans(r.operator()); len(plans) != 1 {
		t.Errorf("a plan was kept without its entry: %+v", plans)
	}
}

func TestOnlyARealClinicThatIsNotArchivedTakesASubscriptionAndABillingDayFromOneToTwentyEight(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic := r.create(t, "billed")
	fee := r.plan(t, "Fee", domain.PlanPlatform, domain.Monthly, 100, 0)

	for _, day := range []int{0, 29, -1} {
		if err := r.bill.SetBillingDay(ctx, clinic, day, noEntry); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("day %d: %v", day, err)
		}
	}
	if err := r.bill.SetBillingDay(ctx, ids.New(), 5, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
	if err := r.bill.SetBillingDay(ctx, clinic, 28, noEntry); err != nil {
		t.Fatal(err)
	}
	if cb, _ := r.bill.Clinic(ctx, clinic); cb.Account.BillingDay != 28 {
		t.Errorf("billing day %d", cb.Account.BillingDay)
	}

	// A demo clinic is never billed.
	in := form("showcase")
	in.Kind = domain.Demo
	if res, err := r.prov.CreateClinic(ctx, in); err != nil || !res.Done {
		t.Fatal(res, err)
	}
	if err := r.bill.SetBillingDay(ctx, in.ID, 5, noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a demo clinic's billing day: %v", err)
	}
	if _, err := r.bill.SaveItem(ctx, in.ID, domain.SubscriptionInput{ID: ids.New(), PlanID: fee.ID, StartsOn: "2026-12-01"}, noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a demo clinic's subscription: %v", err)
	}
	// Nor one that has been archived.
	r.store.SetStatus(clinic, domain.Archived, "")
	if err := r.bill.SetBillingDay(ctx, clinic, 5, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("an archived clinic's billing day: %v", err)
	}
	if _, err := r.bill.SaveItem(ctx, clinic, domain.SubscriptionInput{ID: ids.New(), PlanID: fee.ID, StartsOn: "2026-12-01"}, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("an archived clinic's subscription: %v", err)
	}
}

func TestAnItemTakesTheDayItWasMadeOnAsTheBillingDayUnlessThereIsOneAndNeverPastTheTwentyEighth(t *testing.T) {
	r := newRig(t) // 10 December
	clinic := r.create(t, "first")
	fee := r.plan(t, "Fee", domain.PlanPlatform, domain.Monthly, 100, 0)
	r.subscribe(t, clinic, fee, nil)
	if cb, _ := r.bill.Clinic(r.operator(), clinic); cb.Account.BillingDay != 10 {
		t.Errorf("billing day %d, want 10", cb.Account.BillingDay)
	}
	late := r.create(t, "late")
	r.clock.Set(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC))
	r.subscribe(t, late, fee, nil)
	if cb, _ := r.bill.Clinic(r.operator(), late); cb.Account.BillingDay != 28 {
		t.Errorf("billing day %d, want 28", cb.Account.BillingDay)
	}
	// A second item does not move a day that is set.
	r.subscribe(t, late, fee, nil)
	if cb, _ := r.bill.Clinic(r.operator(), late); cb.Account.BillingDay != 28 || len(cb.Account.Items) != 2 {
		t.Errorf("%+v", cb.Account)
	}
}

func TestAnItemNeedsAPlanThatExistsAndANewOneAPlanThatIsOnOffer(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic := r.create(t, "plans")
	if _, err := r.bill.SaveItem(ctx, clinic, domain.SubscriptionInput{ID: ids.New(), PlanID: ids.New(), StartsOn: "2026-12-01"}, noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("an unknown plan: %v", err)
	}
	if _, err := r.bill.SaveItem(ctx, clinic, domain.SubscriptionInput{StartsOn: "x"}, noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a bad form: %v", err)
	}
	if _, err := r.bill.SaveItem(ctx, ids.New(), domain.SubscriptionInput{ID: ids.New(), PlanID: ids.New(), StartsOn: "2026-12-01"}, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
	fee := r.plan(t, "Fee", domain.PlanPlatform, domain.Monthly, 100, 0)
	item := r.subscribe(t, clinic, fee, nil)
	// The plan is taken off offer: new clinics cannot take it, the one that has it keeps it and may change its dates.
	if _, err := r.bill.SavePlan(ctx, domain.PlanInput{ID: fee.ID, Name: "Fee", Kind: "PLATFORM", Period: "MONTHLY", PriceMinor: 100, Active: false}, noEntry); err != nil {
		t.Fatal(err)
	}
	if _, err := r.bill.SaveItem(ctx, clinic, domain.SubscriptionInput{ID: ids.New(), PlanID: fee.ID, StartsOn: "2026-12-01"}, noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a plan that is not on offer: %v", err)
	}
	if _, err := r.bill.SaveItem(ctx, clinic, domain.SubscriptionInput{ID: item.ID, PlanID: fee.ID, StartsOn: "2026-11-01", EndsOn: "2027-06-30"}, noEntry); err != nil {
		t.Errorf("changing an item of a plan that is off offer: %v", err)
	}
	// Another clinic cannot take the item over by naming its id.
	other := r.create(t, "other")
	open := r.plan(t, "Open fee", domain.PlanPlatform, domain.Monthly, 100, 0)
	if _, err := r.bill.SaveItem(ctx, other, domain.SubscriptionInput{ID: item.ID, PlanID: open.ID, StartsOn: "2026-12-01"}, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an item of another clinic: %v", err)
	}
}

func TestTheBatchDraftsEachClinicOnceAndOneClinicFailingDoesNotStopTheRest(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	a, _ := r.billed(t, "alpha")
	b := r.create(t, "bravo")
	r.subscribe(t, b, r.plan(t, "Bravo fee", domain.PlanPlatform, domain.Monthly, 1_000_00, 0), nil)

	// A second run changes nothing.
	again, err := r.bill.Generate(ctx, time.Time{})
	if err != nil || len(again.Drafted) != 1 || again.Drafted[0].Clinic != b || len(again.Failed) != 0 {
		t.Fatalf("a run after the first: %+v, %v", again, err)
	}
	third, err := r.bill.Generate(ctx, time.Time{})
	if err != nil || len(third.Drafted) != 0 || len(third.Failed) != 0 {
		t.Fatalf("a run with nothing due: %+v, %v", third, err)
	}
	if list, _ := r.bill.Invoices(ctx, domain.InvoiceFilter{Clinic: a}); len(list) != 1 {
		t.Errorf("%d invoices for the clinic", len(list))
	}

	// A clinic whose draft fails is reported and the others are done.
	r.clock.Set(time.Date(2027, 1, 12, 9, 0, 0, 0, time.UTC))
	r.store.Break("Draft", errors.New("disk full"))
	rep, err := r.bill.Generate(ctx, time.Time{})
	if err != nil || len(rep.Failed) != 2 || len(rep.Drafted) != 0 {
		t.Fatalf("a failing store: %+v, %v", rep, err)
	}
	r.store.Break("Draft", nil)
	rep, err = r.bill.Generate(ctx, time.Time{})
	if err != nil || len(rep.Drafted) != 2 || len(rep.Failed) != 0 || !rep.On.Equal(time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("after it is mended: %+v, %v", rep, err)
	}
	// A day given is the cycle drafted: February's invoice on the 12th of January's run is a different period.
	feb, err := r.bill.Generate(ctx, time.Date(2027, 2, 20, 0, 0, 0, 0, time.UTC))
	if err != nil || len(feb.Drafted) != 2 || !feb.Drafted[0].PeriodStart.Equal(time.Date(2027, 2, 10, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a named day: %+v, %v", feb, err)
	}
	r.store.Break("BillableClinics", errors.New("down"))
	if _, err := r.bill.Generate(ctx, time.Time{}); err == nil {
		t.Error("a store that cannot list the clinics was not an error")
	}
}

func TestADraftIsChangedWithItsEntryAndOnlyWhileItIsADraft(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	_, draft := r.billed(t, "edit")
	rec := &recorder{}
	lines := []domain.LineInput{{Kind: "PLATFORM", Description: "Platform fee", Quantity: 1, UnitMinor: 4_000_00}, {Kind: "ADJUSTMENT", Description: "Goodwill", Quantity: 2, UnitMinor: 100}}
	inv, err := r.bill.EditDraft(ctx, draft.ID, lines, func(context.Context, db.DBTX, ids.ID) error { rec.calls++; return nil })
	if err != nil || inv.TotalMinor != 4_000_00+200 || len(inv.Lines) != 2 || rec.calls != 1 {
		t.Fatalf("EditDraft: %+v, %v", inv, err)
	}
	if _, err := r.bill.EditDraft(ctx, draft.ID, []domain.LineInput{{Kind: "X"}}, noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("bad lines: %v", err)
	}
	if _, err := r.bill.EditDraft(ctx, ids.New(), lines, noInvoice); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown draft: %v", err)
	}
	r.issue(t, draft.ID)
	if _, err := r.bill.EditDraft(ctx, draft.ID, lines, noInvoice); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("editing an issued invoice: %v", err)
	}
	if err := r.bill.VoidDraft(ctx, draft.ID, noInvoice); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("voiding an issued invoice: %v", err)
	}
	if err := r.bill.VoidDraft(ctx, ids.New(), noInvoice); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("voiding nothing: %v", err)
	}
}

func TestIssuingNeedsDraftsAndANumberTheOperatorSawAndDueDatesAreAWeekAway(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	_, a := r.billed(t, "alpha")
	_, b := r.billed(t, "bravo")

	if _, err := r.bill.Issue(ctx, nil, "", noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("an empty batch: %v", err)
	}
	over := make([]ids.ID, app.MaxIssueBatch+1)
	for i := range over {
		over[i] = ids.New() // all different, so only the size is wrong
	}
	if _, err := r.bill.Issue(ctx, over, "", noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a batch over the limit: %v", err)
	}
	if _, err := r.bill.Issue(ctx, over[:app.MaxIssueBatch], "", noInvoice); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a batch at the limit is looked at, not refused for its size: %v", err)
	}
	if _, err := r.bill.Issue(ctx, []ids.ID{a.ID, a.ID}, "", noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a draft listed twice: %v", err)
	}
	if _, err := r.bill.Issue(ctx, []ids.ID{ids.New()}, "", noInvoice); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown draft: %v", err)
	}
	next, err := r.bill.NextNumber(ctx)
	if err != nil || next != "AP-INV-2026-000001" {
		t.Fatalf("NextNumber %q, %v", next, err)
	}
	if _, err := r.bill.Issue(ctx, []ids.ID{a.ID}, "AP-INV-2026-000007", noInvoice); !errors.Is(err, app.ErrNumberStale) {
		t.Errorf("a number the operator did not see: %v", err)
	}
	out, err := r.bill.Issue(ctx, []ids.ID{b.ID, a.ID}, next, noInvoice)
	if err != nil || len(out) != 2 || out[0].ID != b.ID || out[0].Number != "AP-INV-2026-000001" || out[1].Number != "AP-INV-2026-000002" {
		t.Fatalf("Issue: %+v, %v", out, err)
	}
	if out[0].DueDate == nil || !out[0].DueDate.Equal(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)) || !out[0].IssueDate.Equal(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("dates %v %v", out[0].IssueDate, out[0].DueDate)
	}
	if n, _ := r.bill.NextNumber(ctx); n != "AP-INV-2026-000003" {
		t.Errorf("next %s", n)
	}
	if _, err := r.bill.Issue(ctx, []ids.ID{a.ID}, "", noInvoice); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("issuing twice: %v", err)
	}
	// An invoice with nothing to bill is not issued.
	clinic := r.create(t, "free")
	zero := int64(0)
	r.subscribe(t, clinic, r.plan(t, "Free", domain.PlanPlatform, domain.Monthly, 100, 0), &zero)
	rep, _ := r.bill.Generate(ctx, time.Time{})
	if _, err := r.bill.Issue(ctx, []ids.ID{rep.Drafted[0].ID}, "", noInvoice); !errors.Is(err, domain.ErrNothingToBill) {
		t.Errorf("a zero invoice: %v", err)
	}
	// The year turns the numbers over.
	r.clock.Set(time.Date(2027, 1, 12, 9, 0, 0, 0, time.UTC))
	if n, _ := r.bill.NextNumber(ctx); n != "AP-INV-2027-000001" {
		t.Errorf("next in the new year %s", n)
	}
}

func TestAPaymentIsCheckedAndAnOverpaymentOrARepeatedReferenceIsRefused(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	_, draft := r.billed(t, "pay")
	if _, err := r.bill.RecordPayment(ctx, draft.ID, domain.PaymentInput{AmountMinor: 100, Method: "MPESA", Reference: "SLK3J7H2QX", ReceivedOn: "2026-12-10"}, noInvoice); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("paying a draft: %v", err)
	}
	inv := r.issue(t, draft.ID)[0]
	pay := func(amount int64, ref string) (app.Settled, error) {
		return r.bill.RecordPayment(ctx, inv.ID, domain.PaymentInput{AmountMinor: amount, Method: "MPESA", Reference: ref, ReceivedOn: "2026-12-10"}, noInvoice)
	}
	if _, err := r.bill.RecordPayment(ctx, inv.ID, domain.PaymentInput{AmountMinor: 100, Method: "CASH", Reference: "x", ReceivedOn: "tomorrow"}, noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a bad form: %v", err)
	}
	if _, err := r.bill.RecordPayment(ctx, ids.New(), domain.PaymentInput{AmountMinor: 100, Method: "BANK", Reference: "ABC123", ReceivedOn: "2026-12-10"}, noInvoice); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown invoice: %v", err)
	}
	if _, err := pay(inv.TotalMinor+1, "SLK3J7H2QX"); !errors.Is(err, app.ErrOverBalance) {
		t.Errorf("overpaying: %v", err)
	}
	res, err := pay(2_000_00, "SLK3J7H2QX")
	if err != nil || res.Invoice.Status != domain.InvoiceIssued || res.Invoice.Balance() != 4_500_00 || res.Invoice.Payments[0].By != r.op.ID {
		t.Fatalf("a part payment: %+v, %v", res, err)
	}
	if _, err := pay(4_500_01, "SLK0OVER01"); !errors.Is(err, app.ErrOverBalance) {
		t.Errorf("more than what is left after a part payment: %v", err)
	}
	if _, err := pay(100, "SLK3J7H2QX"); !errors.Is(err, app.ErrDuplicateReference) {
		t.Errorf("the same reference: %v", err)
	}
	res, err = pay(4_500_00, "SLK9ZZZZ99")
	if err != nil || res.Invoice.Status != domain.InvoicePaid {
		t.Fatalf("the rest: %+v, %v", res, err)
	}
	if _, err := pay(1, "NEWREF001"); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("paying a paid invoice: %v", err)
	}
	// Messaging is told once which lines add SMS credits.
	var paid []fake.BillingEvent
	for _, ev := range r.store.BillingEvents() {
		if ev.Type == domain.EventInvoicePaid {
			paid = append(paid, ev)
		}
	}
	if len(paid) != 1 || len(paid[0].Payload.(domain.InvoicePaidEvent).SMSLines) != 1 || paid[0].Payload.(domain.InvoicePaidEvent).SMSLines[0].Credits != 1000 {
		t.Errorf("invoice.paid %+v", paid)
	}
}

func TestACreditNoteCorrectsAnInvoiceAndReversesAMistakenPayment(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	_, draft := r.billed(t, "credit")
	inv := r.issue(t, draft.ID)[0]
	if _, err := r.bill.IssueCredit(ctx, inv.ID, 0, "x", noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("no amount: %v", err)
	}
	if _, err := r.bill.IssueCredit(ctx, inv.ID, 100, "  ", noInvoice); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("no reason: %v", err)
	}
	if _, err := r.bill.IssueCredit(ctx, ids.New(), 100, "x", noInvoice); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown invoice: %v", err)
	}
	if _, err := r.bill.IssueCredit(ctx, inv.ID, inv.TotalMinor+1, "too much", noInvoice); !errors.Is(err, app.ErrCreditTooLarge) {
		t.Errorf("too much: %v", err)
	}
	res, err := r.bill.IssueCredit(ctx, inv.ID, 1_000_00, " goodwill ", noInvoice)
	if err != nil || res.Credit == nil || res.Credit.Number != "AP-CN-2026-000001" || res.Credit.Reason != "goodwill" || res.Invoice.Balance() != 5_500_00 ||
		res.Credit.By != r.op.ID || !res.Credit.IssuedOn.Equal(time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v, %v", res, err)
	}
	// Credit for what is left cancels an invoice nobody paid.
	res, err = r.bill.IssueCredit(ctx, inv.ID, 5_500_00, "never started", noInvoice)
	if err != nil || res.Invoice.Status != domain.InvoiceVoid {
		t.Errorf("%+v, %v", res, err)
	}
	if _, err := r.bill.IssueCredit(ctx, draft.ID, 1, "x", noInvoice); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("a credit note on a cancelled invoice: %v", err)
	}
}

func TestTheClockTurnsAnUnpaidInvoiceIntoPastDueThenSuspendedAndAPaymentBringsTheClinicBack(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic, draft := r.billed(t, "late")
	r.store.SetStatus(clinic, domain.Active, "")
	inv := r.issue(t, draft.ID)[0] // issued 10 December, due 17 December

	run := func(on time.Time) app.JobReport {
		t.Helper()
		r.clock.Set(on)
		rep, err := r.bill.RunJobs(context.Background()) // no operator: the ticker is not a person
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	at := func(day int) time.Time { return time.Date(2026, 12, day, 9, 0, 0, 0, time.UTC) }

	if rep := run(at(17)); len(rep.Changed) != 0 || rep.Reminders != 0 || r.status(clinic) != domain.Active {
		t.Errorf("on the due day: %+v", rep)
	}
	rep := run(at(18))
	if len(rep.Changed) != 1 || rep.Changed[0].To != domain.PastDue || rep.Reminders != 1 || r.status(clinic) != domain.PastDue {
		t.Fatalf("a day late: %+v", rep)
	}
	if rep := run(at(18)); len(rep.Changed) != 0 || rep.Reminders != 0 {
		t.Errorf("the clock run again: %+v", rep)
	}
	if rep := run(at(20)); rep.Reminders != 1 {
		t.Errorf("three days late: %+v", rep)
	}
	if rep := run(at(24)); rep.Reminders != 1 {
		t.Errorf("seven days late: %+v", rep)
	}
	rep = run(at(31))
	if len(rep.Changed) != 1 || rep.Changed[0].To != domain.Suspended || r.status(clinic) != domain.Suspended {
		t.Fatalf("fourteen days late: %+v", rep)
	}
	if c, _, _ := r.store.Find(context.Background(), clinic); c.Reason != domain.Nonpayment {
		t.Errorf("suspended for %s", c.Reason)
	}

	// The operator records the payment: the clinic is back in the same step, and the history says who.
	res, err := r.bill.RecordPayment(ctx, inv.ID, domain.PaymentInput{AmountMinor: inv.TotalMinor, Method: "BANK", Reference: "RTGS-0042", ReceivedOn: "2026-12-31"}, noInvoice)
	if err != nil || res.Invoice.Status != domain.InvoicePaid || !res.Clinic.Changed() || r.status(clinic) != domain.Active {
		t.Fatalf("payment: %+v, %v", res, err)
	}
	var who []string
	for _, h := range r.store.BillingHistory() {
		who = append(who, string(h.To)+" by "+h.Actor)
	}
	want := []string{"PAST_DUE by " + app.ClockActor, "SUSPENDED by " + app.ClockActor, "ACTIVE by platform:" + r.op.ID.String()}
	if !slices.Equal(who, want) {
		t.Errorf("history %v, want %v", who, want)
	}
	if view, _ := r.bill.Clinic(ctx, clinic); view.OwingMinor != 0 || view.LateDays != 0 || view.Status != domain.Active {
		t.Errorf("the clinic's billing after paying: %+v", view)
	}
}

func TestTheJobsDraftTheDaysInvoicesAndKeepGoingPastAClinicThatFails(t *testing.T) {
	r := newRig(t)
	a := r.create(t, "one")
	b := r.create(t, "two")
	fee := r.plan(t, "Fee", domain.PlanPlatform, domain.Monthly, 1_000_00, 0)
	r.subscribe(t, a, fee, nil)
	r.subscribe(t, b, fee, nil)

	rep, err := r.bill.RunJobs(context.Background())
	if err != nil || rep.Drafted != 2 || rep.Failures != 0 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if rep, _ := r.bill.RunJobs(context.Background()); rep.Drafted != 0 {
		t.Errorf("the second run of the day drafted %d", rep.Drafted)
	}

	// Two late clinics; the clock failing for them is counted and logged, not fatal.
	list, _ := r.bill.Invoices(r.operator(), domain.InvoiceFilter{})
	for _, s := range list {
		r.issue(t, s.ID)
		r.store.SetStatus(s.Clinic, domain.Active, "")
	}
	r.clock.Set(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	r.store.Break("Reconcile", errors.New("deadlock"))
	rep, err = r.bill.RunJobs(context.Background())
	if err != nil || rep.Failures != 2 || len(rep.Changed) != 0 {
		t.Fatalf("a clock that fails: %+v, %v", rep, err)
	}
	r.store.Break("Reconcile", nil)
	rep, err = r.bill.RunJobs(context.Background())
	if err != nil || len(rep.Changed) != 2 || rep.Reminders != 2 || r.status(a) != domain.PastDue || r.status(b) != domain.PastDue {
		t.Fatalf("after it is mended: %+v, %v", rep, err)
	}
	// A store that cannot say which clinics to look at stops the run with an error.
	r.store.Break("ClockClinics", errors.New("down"))
	if _, err := r.bill.RunJobs(context.Background()); err == nil {
		t.Error("an error listing the clinics was swallowed")
	}
	r.store.Break("ClockClinics", nil)
	r.store.Break("BillableClinics", errors.New("down"))
	if _, err := r.bill.RunJobs(context.Background()); err == nil {
		t.Error("an error drafting was swallowed")
	}
}

func TestAClinicsBillingShowsWhatItOwesAndHowLateItIs(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic, draft := r.billed(t, "view")
	if cb, err := r.bill.Clinic(ctx, ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %+v, %v", cb, err)
	}
	cb, err := r.bill.Clinic(ctx, clinic)
	if err != nil || cb.Slug != "view" || cb.Kind != domain.Real || cb.OwingMinor != 0 || len(cb.Invoices) != 1 || len(cb.Account.Items) != 2 || cb.Account.BillingDay != 10 {
		t.Fatalf("with a draft: %+v, %v", cb, err)
	}
	inv := r.issue(t, draft.ID)[0]
	if _, err := r.bill.RecordPayment(ctx, inv.ID, domain.PaymentInput{AmountMinor: 1_000_00, Method: "BANK", Reference: "BANK-001", ReceivedOn: "2026-12-10"}, noInvoice); err != nil {
		t.Fatal(err)
	}
	r.clock.Set(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC))
	cb, _ = r.bill.Clinic(ctx, clinic)
	if cb.OwingMinor != 5_500_00 || cb.LateDays != 3 {
		t.Errorf("owing %d, late %d", cb.OwingMinor, cb.LateDays)
	}
	if got, _, err := r.bill.Invoice(ctx, inv.ID); err != nil || got.Number != inv.Number {
		t.Errorf("Invoice: %+v, %v", got, err)
	}
	if _, _, err := r.bill.Invoice(ctx, ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown invoice: %v", err)
	}
	if _, err := r.bill.Invoices(ctx, domain.InvoiceFilter{Status: "OPEN"}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a status that does not exist: %v", err)
	}
	if late, _ := r.bill.Invoices(ctx, domain.InvoiceFilter{Overdue: true}); len(late) != 1 {
		t.Errorf("overdue: %+v", late)
	}
}

func TestNewBillingRefusesMissingDependencies(t *testing.T) {
	r := newRig(t)
	if _, err := app.NewBilling(&app.Billing{Store: r.store}); err == nil {
		t.Error("built without the clinics")
	}
	if _, err := app.NewBilling(&app.Billing{Clinics: r.store}); err == nil {
		t.Error("built without the store")
	}
	b, err := app.NewBilling(&app.Billing{Clinics: r.store, Store: r.store})
	if err != nil || b.Clock == nil || b.Log == nil {
		t.Errorf("defaults: %+v, %v", b, err)
	}
	var _ ports.BillingStore = r.store
}

// --- Through the console ----------------------------------------------------------------------

func TestTheConsoleNeedsASessionForEveryBillingActionAndAFreshSecondFactorForTheThreeThatMoveMoney(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	someID := ids.New()
	call := func(ctx context.Context) map[string]error {
		return map[string]error{
			"Plans":         errOf(r.c.Plans(ctx)),
			"SavePlan":      errOf(r.c.SavePlan(ctx, domain.PlanInput{})),
			"ClinicBilling": errOf(r.c.ClinicBilling(ctx, someID)),
			"SetBillingDay": r.c.SetBillingDay(ctx, someID, 5),
			"SaveItem":      errOf(r.c.SaveItem(ctx, someID, domain.SubscriptionInput{})),
			"Invoices":      errOf(r.c.Invoices(ctx, domain.InvoiceFilter{})),
			"Invoice":       func() error { _, _, err := r.c.Invoice(ctx, someID); return err }(),
			"Generate":      errOf(r.c.GenerateInvoices(ctx, time.Time{})),
			"EditDraft":     errOf(r.c.EditDraft(ctx, someID, nil)),
			"VoidDraft":     r.c.VoidDraft(ctx, someID),
			"NextNumber":    errOf(r.c.NextInvoiceNumber(ctx)),
			"Issue":         errOf(r.c.IssueInvoices(ctx, []ids.ID{someID}, "")),
			"Payment":       errOf(r.c.RecordPayment(ctx, someID, domain.PaymentInput{})),
			"CreditNote":    errOf(r.c.IssueCreditNote(ctx, someID, 1, "x")),
		}
	}
	for what, err := range call(context.Background()) {
		if !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s without a session: %v", what, err)
		}
	}
	// With a stale second factor the three that move money are refused, and the rest are not (they reach
	// the use case, which says the thing they name is not there).
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	ctx := r.session(t, cookie)
	for what, err := range call(ctx) {
		isMoney := what == "Issue" || what == "Payment" || what == "CreditNote"
		if isMoney != errors.Is(err, app.ErrStepUp) {
			t.Errorf("%s with a stale second factor: %v", what, err)
		}
	}
}

func errOf[T any](_ T, err error) error { return err }

func TestEveryBillingChangeIsOnTheTrailWithItsSubjectAndNeverWithoutItsEntry(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	clinic := r.create(t, "trail")
	before := len(r.facts.Recorded())
	last := func() fake.Fact { l := r.facts.Recorded(); return l[len(l)-1] }
	expect := func(what string, fact ports.Fact, kind string, subject ids.ID) {
		t.Helper()
		got := r.facts.Recorded()
		if len(got) != before+1 || last().Fact != fact || last().Subject.Kind != kind || last().Subject.ID != subject || last().Principal.ID != r.op.ID {
			t.Errorf("%s: trail %+v", what, got[before:])
		}
		before = len(got)
	}

	planID := ids.New()
	if _, err := r.c.SavePlan(ctx, domain.PlanInput{ID: planID, Name: "Fee", Kind: "PLATFORM", Period: "MONTHLY", PriceMinor: 5_000_00, Active: true}); err != nil {
		t.Fatal(err)
	}
	expect("plan", ports.FactPlanChanged, "plan", planID)
	if err := r.c.SetBillingDay(ctx, clinic, 7); err != nil {
		t.Fatal(err)
	}
	expect("billing day", ports.FactBillingDaySet, "clinic", clinic)
	if _, err := r.c.SaveItem(ctx, clinic, domain.SubscriptionInput{ID: ids.New(), PlanID: planID, StartsOn: "2026-11-01"}); err != nil {
		t.Fatal(err)
	}
	expect("subscription", ports.FactSubscriptionChanged, "clinic", clinic)
	rep, err := r.c.GenerateInvoices(ctx, time.Time{})
	if err != nil || len(rep.Drafted) != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got := len(r.facts.Recorded()); got != before {
		t.Errorf("drafting by the batch is not an operator's decision about an invoice, but %d entries were written", got-before)
	}
	draft := rep.Drafted[0]
	if _, err := r.c.EditDraft(ctx, draft.ID, []domain.LineInput{{Kind: "PLATFORM", Description: "Fee", Quantity: 1, UnitMinor: 4_000_00}}); err != nil {
		t.Fatal(err)
	}
	expect("edit", ports.FactInvoiceEdited, "invoice", draft.ID)

	// With the trail down, nothing is issued.
	boom := errors.New("audit is down")
	r.facts.Err = boom
	if _, err := r.c.IssueInvoices(ctx, []ids.ID{draft.ID}, ""); !errors.Is(err, boom) {
		t.Errorf("issuing with the trail down: %v", err)
	}
	r.facts.Err = nil
	if got, _, _ := r.c.Invoice(ctx, draft.ID); got.Status != domain.InvoiceDraft {
		t.Errorf("issued without its entry: %s", got.Status)
	}
	if n, _ := r.c.NextInvoiceNumber(ctx); n != "AP-INV-2026-000001" {
		t.Errorf("a number was used: %s", n)
	}
	out, err := r.c.IssueInvoices(ctx, []ids.ID{draft.ID}, "AP-INV-2026-000001")
	if err != nil || len(out) != 1 {
		t.Fatal(out, err)
	}
	expect("issue", ports.FactInvoiceIssued, "invoice", draft.ID)

	r.facts.Err = boom
	if _, err := r.c.RecordPayment(ctx, draft.ID, domain.PaymentInput{AmountMinor: 100, Method: "BANK", Reference: "BANK-777", ReceivedOn: "2026-12-10"}); !errors.Is(err, boom) {
		t.Errorf("a payment with the trail down: %v", err)
	}
	if _, err := r.c.IssueCreditNote(ctx, draft.ID, 100, "x"); !errors.Is(err, boom) {
		t.Errorf("a credit note with the trail down: %v", err)
	}
	r.facts.Err = nil
	if got, _, _ := r.c.Invoice(ctx, draft.ID); len(got.Payments) != 0 || len(got.Credits) != 0 {
		t.Errorf("money kept without its entry: %+v", got)
	}
	if _, err := r.c.RecordPayment(ctx, draft.ID, domain.PaymentInput{AmountMinor: 100, Method: "BANK", Reference: "BANK-777", ReceivedOn: "2026-12-10"}); err != nil {
		t.Fatal(err)
	}
	expect("payment", ports.FactInvoicePaymentRecorded, "invoice", draft.ID)
	if _, err := r.c.IssueCreditNote(ctx, draft.ID, 100, "goodwill"); err != nil {
		t.Fatal(err)
	}
	expect("credit note", ports.FactInvoiceCreditNoted, "invoice", draft.ID)

	// A draft that is thrown away is on the trail too.
	r.clock.Set(time.Date(2027, 1, 20, 9, 0, 0, 0, time.UTC))
	rep, _ = r.c.GenerateInvoices(ctx, time.Time{})
	if len(rep.Drafted) != 1 {
		t.Fatalf("%+v", rep)
	}
	ctx = r.session(t, r.signIn(t))
	before = len(r.facts.Recorded())
	if err := r.c.VoidDraft(ctx, rep.Drafted[0].ID); err != nil {
		t.Fatal(err)
	}
	expect("void", ports.FactInvoiceVoided, "invoice", rep.Drafted[0].ID)
	if list, err := r.c.Invoices(ctx, domain.InvoiceFilter{Clinic: clinic}); err != nil || len(list) != 2 {
		t.Errorf("%+v, %v", list, err)
	}
	if cb, err := r.c.ClinicBilling(ctx, clinic); err != nil || cb.Account.BillingDay != 7 {
		t.Errorf("%+v, %v", cb, err)
	}
	if plans, err := r.c.Plans(ctx); err != nil || len(plans) != 1 {
		t.Errorf("%+v, %v", plans, err)
	}
}
