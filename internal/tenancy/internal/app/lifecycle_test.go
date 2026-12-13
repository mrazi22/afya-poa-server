package app_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

func (r *rig) active(t *testing.T, slug string) ids.ID {
	t.Helper()
	id := r.create(t, slug)
	r.store.SetStatus(id, domain.Active, "")
	return id
}

func (r *rig) reason(clinic ids.ID) domain.Reason {
	c, _, _ := r.store.Find(context.Background(), clinic)
	return c.Reason
}

func TestSuspendingAndReinstatingAreForTheOperatorAlone(t *testing.T) {
	r := newRig(t)
	clinic := r.active(t, "guarded")
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "staff": staff} {
		if _, err := r.bill.Suspend(ctx, clinic, domain.Cause, "x", noEntry); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("Suspend as %s: %v", name, err)
		}
		if _, err := r.bill.Reinstate(ctx, clinic, "x", noEntry); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("Reinstate as %s: %v", name, err)
		}
	}
	if r.status(clinic) != domain.Active {
		t.Error("a refused call changed the clinic")
	}
}

func TestOnlyCauseOrIncidentWithANoteSuspendsAndEveryProblemIsSaidAtOnce(t *testing.T) {
	r := newRig(t)
	clinic := r.active(t, "form")
	_, err := r.bill.Suspend(r.operator(), clinic, domain.Nonpayment, "  ", noEntry)
	var v *domain.ValidationError
	if !errors.As(err, &v) || len(v.Fields) != 2 {
		t.Fatalf("both problems at once: %v", err)
	}
	for _, reason := range []domain.Reason{"", domain.Closure, "OTHER"} {
		if _, err := r.bill.Suspend(r.operator(), clinic, reason, "a note", noEntry); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("reason %q: %v", reason, err)
		}
	}
	if _, err := r.bill.Reinstate(r.operator(), clinic, "", noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("reinstating with no note: %v", err)
	}
	if _, err := r.bill.Suspend(r.operator(), clinic, domain.Cause, strings.Repeat("a", 501), noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a note that is too long: %v", err)
	}
	if r.status(clinic) != domain.Active {
		t.Error("a form that was wrong changed the clinic")
	}
}

func TestSuspendingForCauseMakesTheClinicReadOnlyAndSaysSoOnceWithItsReason(t *testing.T) {
	r := newRig(t)
	clinic := r.active(t, "cause")
	rec := &recorder{}
	got, err := r.bill.Suspend(r.operator(), clinic, domain.Cause, " a patient complained ", rec.record)
	if err != nil || got.From != domain.Active || got.To != domain.Suspended || got.Reason != domain.Cause || got.Mode != domain.ReadOnly || rec.calls != 1 {
		t.Fatalf("%+v, %v, entries %d", got, err, rec.calls)
	}
	if r.status(clinic) != domain.Suspended || r.reason(clinic) != domain.Cause {
		t.Error("the clinic is not suspended for cause")
	}
	var events []fake.BillingEvent
	for _, e := range r.store.BillingEvents() {
		if e.Type == domain.EventSuspended {
			events = append(events, e)
		}
	}
	if len(events) != 1 {
		t.Fatalf("%d clinic.suspended events", len(events))
	}
	if p := events[0].Payload.(domain.StatusChangedEvent); p.Reason != domain.Cause || p.Mode != domain.ReadOnly || p.To != domain.Suspended || p.From != domain.Active {
		t.Errorf("payload %+v", p)
	}
	h := r.store.BillingHistory()
	if last := h[len(h)-1]; last.To != domain.Suspended || last.Reason != "CAUSE" || last.Note != "a patient complained" || last.Actor != "platform:"+r.op.ID.String() {
		t.Errorf("history %+v", last)
	}
	// Doing it again is not a second suspension.
	if _, err := r.bill.Suspend(r.operator(), clinic, domain.Cause, "again", rec.record); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("suspending twice: %v", err)
	}
	if rec.calls != 1 {
		t.Errorf("%d entries", rec.calls)
	}
}

func TestOnlyARealClinicInAStateThatCanBeSuspendedIsSuspended(t *testing.T) {
	r := newRig(t)
	if _, err := r.bill.Suspend(r.operator(), ids.New(), domain.Cause, "x", noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
	setup := r.create(t, "still-setting-up")
	if _, err := r.bill.Suspend(r.operator(), setup, domain.Cause, "x", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("a clinic in setup: %v", err)
	}
	in := form("showcase")
	in.Kind = domain.Demo
	if res, err := r.prov.CreateClinic(r.operator(), in); err != nil || !res.Done {
		t.Fatal(res, err)
	}
	r.store.SetStatus(in.ID, domain.Active, "")
	if _, err := r.bill.Suspend(r.operator(), in.ID, domain.Cause, "x", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("a demo clinic: %v", err)
	}
	for _, st := range []domain.Status{domain.Archived, domain.Deleted} {
		c := r.active(t, "gone-"+strings.ToLower(string(st)))
		r.store.SetStatus(c, st, "")
		if _, err := r.bill.Suspend(r.operator(), c, domain.Cause, "x", noEntry); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("%s: %v", st, err)
		}
	}
	late := r.active(t, "late")
	r.store.SetStatus(late, domain.PastDue, "")
	if _, err := r.bill.Suspend(r.operator(), late, domain.Incident, "x", noEntry); err != nil || r.reason(late) != domain.Incident {
		t.Errorf("a past-due clinic: %v", err)
	}
}

func TestACauseSuspensionIsNeverLiftedByTheClockOrByPayingAndTheOperatorLiftsIt(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic, draft := r.billed(t, "stuck")
	r.store.SetStatus(clinic, domain.Active, "")
	inv := r.issue(t, draft.ID)[0]

	// Late for payment first, then suspended for cause on top: the stricter mode applies.
	r.clock.Set(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC))
	if rep, err := r.bill.RunJobs(context.Background()); err != nil || len(rep.Changed) != 1 || r.status(clinic) != domain.Suspended || r.reason(clinic) != domain.Nonpayment {
		t.Fatalf("the clock: %+v, %v", rep, err)
	}
	if _, err := r.bill.Suspend(ctx, clinic, domain.Cause, "fraud suspected", noEntry); err != nil || r.reason(clinic) != domain.Cause {
		t.Fatalf("on top of non-payment: %v", err)
	}

	// Paying everything does not bring it back, and neither does the clock running again.
	res, err := r.bill.RecordPayment(ctx, inv.ID, domain.PaymentInput{AmountMinor: inv.TotalMinor, Method: "BANK", Reference: "RTGS-9001", ReceivedOn: "2026-12-31"}, noInvoice)
	if err != nil || res.Clinic.Changed() || r.status(clinic) != domain.Suspended || r.reason(clinic) != domain.Cause {
		t.Fatalf("paying: %+v, %v", res, err)
	}
	if rep, _ := r.bill.RunJobs(context.Background()); len(rep.Changed) != 0 || r.reason(clinic) != domain.Cause {
		t.Errorf("the clock lifted it: %+v", rep)
	}

	// Only the operator can, and says why.
	got, err := r.bill.Reinstate(ctx, clinic, "cleared by review", noEntry)
	if err != nil || got.To != domain.Active || got.Mode != domain.Normal || r.status(clinic) != domain.Active || r.reason(clinic) != "" {
		t.Fatalf("reinstate: %+v, %v", got, err)
	}
	if _, err := r.bill.Reinstate(ctx, clinic, "again", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("reinstating twice: %v", err)
	}
	var kinds []string
	for _, e := range r.store.BillingEvents() {
		kinds = append(kinds, e.Type)
	}
	if !slices.Contains(kinds, domain.EventReinstated) {
		t.Errorf("no clinic.reinstated event in %v", kinds)
	}
}

func TestANonpaymentOrClosureSuspensionCannotBeReinstatedByHand(t *testing.T) {
	r := newRig(t)
	for _, reason := range []domain.Reason{domain.Nonpayment, domain.Closure} {
		c := r.active(t, "keeps-"+strings.ToLower(string(reason)))
		r.store.SetStatus(c, domain.Suspended, reason)
		if _, err := r.bill.Reinstate(r.operator(), c, "mistake", noEntry); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("%s: %v", reason, err)
		}
		if r.status(c) != domain.Suspended {
			t.Errorf("%s: the clinic moved", reason)
		}
	}
	if _, err := r.bill.Reinstate(r.operator(), ids.New(), "x", noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
}

func TestAFailingEntryOrStoreLeavesTheClinicAsItWas(t *testing.T) {
	r := newRig(t)
	clinic := r.active(t, "atomic")
	boom := errors.New("audit is down")
	if _, err := r.bill.Suspend(r.operator(), clinic, domain.Cause, "x", (&recorder{err: boom}).record); !errors.Is(err, boom) {
		t.Errorf("a failing entry: %v", err)
	}
	if r.status(clinic) != domain.Active || len(r.store.BillingEvents()) != 0 {
		t.Error("the suspension happened without its entry")
	}
	r.store.Break("Suspend", errors.New("db down"))
	if _, err := r.bill.Suspend(r.operator(), clinic, domain.Cause, "x", noEntry); err == nil || errors.Is(err, app.ErrWrongState) {
		t.Errorf("a store that fails: %v", err)
	}
}

func TestTheConsoleNeedsAFreshSecondFactorToSuspendOrReinstateAndWritesTheTrail(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	clinic := r.create(t, "on-the-console")
	r.store.SetStatus(clinic, domain.Active, "")
	someone := ids.New()

	r.clock.Advance(domain.StepUpWindow + time.Minute)
	stale := r.session(t, cookie)
	if _, err := r.c.SuspendClinic(stale, clinic, domain.Cause, "x"); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("suspend with a stale factor: %v", err)
	}
	if _, err := r.c.ReinstateClinic(stale, clinic, "x"); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("reinstate with a stale factor: %v", err)
	}
	for _, f := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := r.c.SuspendClinic(ctx, someone, domain.Cause, "x")
			return err
		},
		func(ctx context.Context) error { _, err := r.c.ReinstateClinic(ctx, someone, "x"); return err },
	} {
		if err := f(context.Background()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("no session: %v", err)
		}
	}

	cookie = r.signIn(t)
	ctx := r.session(t, cookie)
	before := len(r.facts.Recorded())
	if _, err := r.c.SuspendClinic(ctx, clinic, domain.Incident, "breach under review"); err != nil {
		t.Fatal(err)
	}
	rec := r.facts.Recorded()
	if len(rec) != before+1 || rec[before].Fact != ports.FactClinicSuspended || rec[before].Subject.Kind != "clinic" || rec[before].Subject.ID != clinic || rec[before].Principal.ID != r.op.ID {
		t.Errorf("the trail: %+v", rec[before:])
	}
	if _, err := r.c.ReinstateClinic(ctx, clinic, "reviewed"); err != nil {
		t.Fatal(err)
	}
	rec = r.facts.Recorded()
	if len(rec) != before+2 || rec[before+1].Fact != ports.FactClinicReinstated || rec[before+1].Subject.ID != clinic {
		t.Errorf("the trail after reinstating: %+v", rec[before:])
	}
	// With the trail down nothing changes.
	r.facts.Err = errors.New("audit is down")
	if _, err := r.c.SuspendClinic(ctx, clinic, domain.Cause, "x"); err == nil {
		t.Error("suspended with the trail down")
	}
	r.facts.Err = nil
	c, _, _ := r.store.Find(context.Background(), clinic)
	if c.Status != domain.Active {
		t.Errorf("status %s", c.Status)
	}
}
