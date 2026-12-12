package app_test

import (
	"context"
	"errors"
	"slices"
	"strings"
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

// A recorder stands in for the audit entry written in the action's own transaction.
type recorder struct {
	calls int
	err   error
}

func (r *recorder) record(context.Context, db.DBTX) error { r.calls++; return r.err }

// recordAll records every manual item of a REAL clinic as done.
func (r *rig) recordAll(t *testing.T, clinic ids.ID) {
	t.Helper()
	for _, item := range domain.ManualItems {
		in := domain.ManualInput{Done: true, Note: "checked by the operator", Evidence: "ref " + item.Key}
		if _, err := r.live.RecordManual(r.operator(), clinic, item.Key, in, (&recorder{}).record); err != nil {
			t.Fatalf("record %s: %v", item.Key, err)
		}
	}
}

// openGate opens the real-data gate the way the operator does.
func (r *rig) openGate(t *testing.T) {
	t.Helper()
	view, err := r.live.Gate(r.operator(), domain.SettingRealDataAllowed)
	if err != nil {
		t.Fatal(err)
	}
	so := domain.SignoffInput{Signer: "Wanjiru Kamau", Role: "Advocate", Reference: "Opinion letter", SignedOn: "2026-12-01"}
	if _, err := r.live.SetGate(r.operator(), app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Confirm: view.Phrase, Hosting: so, Consent: so}, (&recorder{}).record); err != nil {
		t.Fatalf("open the gate: %v", err)
	}
}

func blockerKeys(bs []domain.Blocker) []string {
	var out []string
	for _, b := range bs {
		out = append(out, string(b.Source)+":"+b.Key)
	}
	slices.Sort(out)
	return out
}

func TestEveryGoLiveCallRefusesAnyoneButThePlatformOperator(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "doors")
	so := domain.SignoffInput{}
	for who, ctx := range map[string]context.Context{
		"nobody":                 context.Background(),
		"a staff user":           principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: id}),
		"an operator with no id": principal.With(context.Background(), principal.Principal{Kind: principal.Platform}),
	} {
		rec := &recorder{}
		calls := map[string]error{
			"Checklist": func() error { _, err := r.live.Checklist(ctx, id); return err }(),
			"RecordManual": func() error {
				_, err := r.live.RecordManual(ctx, id, "public_phone", domain.ManualInput{Done: true, Note: "n", Evidence: "e"}, rec.record)
				return err
			}(),
			"GoLive": r.live.GoLive(ctx, id, "doors", rec.record),
			"Gate":   func() error { _, err := r.live.Gate(ctx, domain.SettingRealDataAllowed); return err }(),
			"SetGate": func() error {
				_, err := r.live.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Hosting: so, Consent: so}, rec.record)
				return err
			}(),
		}
		for name, err := range calls {
			if !errors.Is(err, app.ErrNotAllowed) {
				t.Errorf("%s: %s = %v, want ErrNotAllowed", who, name, err)
			}
		}
		if rec.calls != 0 {
			t.Errorf("%s: %d entries were written", who, rec.calls)
		}
	}
	if len(r.ready.Asked()) != 0 {
		t.Error("a module was asked on behalf of someone who is not the operator")
	}
	if len(r.store.ManualLog()) != 0 || len(r.store.GateLog()) != 0 || len(r.store.Activated()) != 0 {
		t.Error("something was changed")
	}
}

func TestTheChecklistIsComputedWhenAskedAndNeverKeptAsAPass(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "fresh")
	ctx := r.operator()

	list, err := r.live.Checklist(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(list.Checks); got != 2 || list.Checks[0].Module != "tenancy" || list.Checks[0].Key != "setup_complete" || list.Checks[1].Module != "identity" {
		t.Fatalf("checks: %+v", list.Checks)
	}
	if list.Checks[0].Status != domain.CheckPass || list.Checks[1].Status != domain.CheckPass {
		t.Errorf("both checks should pass: %+v", list.Checks)
	}
	// 2 required checks and the 7 manual items of a real clinic.
	if list.Total != 9 || list.Passed != 2 || len(list.Manual) != 7 || list.CanGoLive() {
		t.Errorf("total %d, passed %d, manual %d, can go live %v", list.Total, list.Passed, len(list.Manual), list.CanGoLive())
	}

	// The module changes its mind: the next look shows it. Nothing was stored as a pass.
	r.ready.Answer(domain.Check{Key: "owner_joined", Title: "The owner has joined", Required: true, Status: domain.CheckFail, Detail: "Waiting for the owner"})
	list, err = r.live.Checklist(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if list.Checks[1].Status != domain.CheckFail || list.Passed != 1 {
		t.Errorf("the module's new answer was not used: %+v, passed %d", list.Checks[1], list.Passed)
	}
	if !slices.Contains(blockerKeys(list.Blockers), "check:owner_joined") {
		t.Errorf("blockers %v", blockerKeys(list.Blockers))
	}
	if n := len(r.ready.Asked()); n != 2 {
		t.Errorf("the module was asked %d times for 2 looks", n)
	}
}

func TestAnErrorAPanicOrASlowModuleIsUnknownAndBlocks(t *testing.T) {
	for name, tc := range map[string]func(r *rig) (release func()){
		"an error": func(r *rig) func() {
			r.ready.Fail(errors.New("the database is down: password=hunter2"))
			return func() {}
		},
		"a panic":   func(r *rig) func() { r.ready.Panic(); return func() {} },
		"no answer": func(r *rig) func() { return r.ready.Hold() },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.live.CheckTimeout = 50 * time.Millisecond
			if name == "a panic" {
				r.live.CheckTimeout = time.Minute // it must be answered at once, not by running out of time
			}
			id := r.create(t, "unwell")
			release := tc(r)
			defer release()

			began := time.Now()
			list, err := r.live.Checklist(r.operator(), id)
			if err != nil {
				t.Fatal(err)
			}
			if name == "a panic" && time.Since(began) > 10*time.Second {
				t.Errorf("a panic took %v to be noticed", time.Since(began))
			}
			var got domain.Check
			for _, ck := range list.Checks {
				if ck.Module == "identity" {
					got = ck
				}
			}
			if got.Status != domain.CheckUnknown || !got.Required || !got.Blocks() {
				t.Fatalf("the module's check is %+v, want UNKNOWN, required and blocking", got)
			}
			// The reason shown is ours, never the module's error text.
			if strings.Contains(got.Detail+got.Title, "hunter2") || strings.Contains(got.Detail+got.Title, "database") {
				t.Errorf("an internal error reached the page: %+v", got)
			}
			if !slices.Contains(blockerKeys(list.Blockers), "check:readiness") {
				t.Errorf("blockers %v", blockerKeys(list.Blockers))
			}
		})
	}
}

func TestAModuleCannotAnswerForAnotherOrFloodThePage(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "chatty")
	many := make([]domain.Check, 60)
	for i := range many {
		many[i] = domain.Check{Key: "c_" + string(rune('a'+i%26)), Title: "x", Status: domain.CheckPass}
	}
	r.ready.Answer(many...)
	list, err := r.live.Checklist(r.operator(), id)
	if err != nil {
		t.Fatal(err)
	}
	// Tenancy's own check, 50 of the module's and the one that says it said too much.
	if len(list.Checks) != 1+50+1 {
		t.Fatalf("%d checks on the page", len(list.Checks))
	}
	last := list.Checks[len(list.Checks)-1]
	if last.Status != domain.CheckUnknown || !last.Required || list.CanGoLive() {
		t.Errorf("a module that said too much must block: %+v", last)
	}

	// A module cannot take Tenancy's name, and two cannot share one.
	if _, err := app.NewGoLive(&app.GoLive{Clinics: r.store, Store: r.store, Sources: []ports.ReadinessSource{{Module: "tenancy", Readiness: r.ready}}}); err == nil {
		t.Error("a module took Tenancy's name")
	}
	if _, err := app.NewGoLive(&app.GoLive{Clinics: r.store, Store: r.store, Sources: []ports.ReadinessSource{{Module: "a", Readiness: r.ready}, {Module: "a", Readiness: r.ready}}}); err == nil {
		t.Error("two modules shared a name")
	}
	if _, err := app.NewGoLive(&app.GoLive{Clinics: r.store, Store: r.store, Sources: []ports.ReadinessSource{{Module: "a"}}}); err == nil {
		t.Error("a source with no readiness was accepted")
	}
	if _, err := app.NewGoLive(&app.GoLive{Store: r.store}); err == nil {
		t.Error("a GoLive with no clinic store was accepted")
	}
}

func TestAnAdvisoryCheckIsShownAndBlocksNothing(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "advice")
	r.ready.Answer(passing("owner_joined"), domain.Check{Key: "reviews_link", Title: "A Google reviews link", Required: false, Status: domain.CheckFail})
	list, err := r.live.Checklist(r.operator(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Checks) != 3 || list.Total != 9 {
		t.Errorf("%d checks, total %d: the advisory one is shown and not counted", len(list.Checks), list.Total)
	}
	for _, b := range list.Blockers {
		if b.Key == "reviews_link" {
			t.Errorf("an advisory check blocks: %+v", b)
		}
	}
}

func TestEverythingThatIsMissingIsListedAtOnce(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "lots")
	r.ready.Answer(domain.Check{Key: "owner_joined", Title: "Owner", Required: true, Status: domain.CheckFail})
	r.store.SetStatus(id, domain.PendingSetup, "")
	list, err := r.live.Checklist(r.operator(), id)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"check:owner_joined", "gate:real_data_allowed"}
	for _, item := range domain.ManualItems {
		want = append(want, "manual:"+item.Key)
	}
	slices.Sort(want)
	if got := blockerKeys(list.Blockers); !slices.Equal(got, want) {
		t.Errorf("blockers\n got %v\nwant %v", got, want)
	}
	if !list.GateRequired || list.GateOpen {
		t.Errorf("gate required %v, open %v", list.GateRequired, list.GateOpen)
	}
	if _, err := r.live.Checklist(r.operator(), ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
}

func TestAClinicWhoseSetupIsNotDoneIsNotReady(t *testing.T) {
	r := newRig(t)
	r.ident.Fail(errors.New("keycloak is down"))
	in := form("halfway")
	res, err := r.prov.CreateClinic(r.operator(), in)
	if err != nil || res.Done {
		t.Fatalf("create: %+v, %v", res, err)
	}
	list, err := r.live.Checklist(r.operator(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if list.Checks[0].Status != domain.CheckFail || !strings.Contains(list.Checks[0].Detail, "identity") {
		t.Errorf("Tenancy's own check: %+v", list.Checks[0])
	}
	if !slices.Contains(blockerKeys(list.Blockers), "setup:setup_complete") {
		t.Errorf("blockers %v", blockerKeys(list.Blockers))
	}
}

func demoForm(slug string) domain.NewClinic {
	f := form(slug)
	f.Kind = domain.Demo
	return f
}

func TestADemoClinicSkipsTheLegalItemsAndTheGateButNotThePhone(t *testing.T) {
	r := newRig(t)
	in := demoForm("pretend")
	if res, err := r.prov.CreateClinic(r.operator(), in); err != nil || !res.Done {
		t.Fatalf("create: %+v, %v", res, err)
	}
	ctx := r.operator()
	list, err := r.live.Checklist(ctx, in.ID)
	if err != nil {
		t.Fatal(err)
	}
	if list.GateRequired || list.Total != 3 {
		t.Errorf("gate required %v, total %d (two checks and the phone)", list.GateRequired, list.Total)
	}
	if got := blockerKeys(list.Blockers); !slices.Equal(got, []string{"manual:public_phone"}) {
		t.Fatalf("blockers %v", got)
	}
	// A legal item is not recorded for a demo clinic: it would suggest something that is not so.
	_, err = r.live.RecordManual(ctx, in.ID, "processor_agreement", domain.ManualInput{Done: true, Note: "n", Evidence: "e"}, (&recorder{}).record)
	if !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a legal item on a demo clinic: %v", err)
	}
	if _, err := r.live.RecordManual(ctx, in.ID, "public_phone", domain.ManualInput{Done: true, Note: "rang it", Evidence: "call on 12 Dec"}, (&recorder{}).record); err != nil {
		t.Fatal(err)
	}
	// With the gate closed, a demo clinic goes live all the same.
	rec := &recorder{}
	if err := r.live.GoLive(ctx, in.ID, "pretend", rec.record); err != nil || rec.calls != 1 {
		t.Fatalf("GoLive = %v, entries %d", err, rec.calls)
	}
	if c, _, _ := r.store.Find(ctx, in.ID); c.Status != domain.Active {
		t.Errorf("status %s", c.Status)
	}
}

func TestARealClinicGoesLiveOnlyWhenEverythingPassesAndOnlyOnce(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-live")
	ctx := r.operator()
	rec := &recorder{}

	// Nothing recorded and the gate closed.
	var nr *app.NotReady
	err := r.live.GoLive(ctx, id, "mercy-live", rec.record)
	if !errors.As(err, &nr) || len(nr.Blockers) != 8 { // 7 manual items and the gate
		t.Fatalf("GoLive = %v (%+v)", err, nr)
	}
	r.recordAll(t, id)
	err = r.live.GoLive(ctx, id, "mercy-live", rec.record)
	if !errors.As(err, &nr) || len(nr.Blockers) != 1 || nr.Blockers[0].Source != domain.BlockGate {
		t.Fatalf("with the gate closed: %v (%+v)", err, nr)
	}
	r.openGate(t)
	// One module check fails.
	r.ready.Answer(domain.Check{Key: "owner_joined", Title: "Owner", Required: true, Status: domain.CheckFail})
	if err := r.live.GoLive(ctx, id, "mercy-live", rec.record); !errors.As(err, &nr) || len(nr.Blockers) != 1 || nr.Blockers[0].Key != "owner_joined" {
		t.Fatalf("with a failing check: %v (%+v)", err, nr)
	}
	if rec.calls != 0 || len(r.store.Activated()) != 0 {
		t.Fatal("something happened although the clinic was not ready")
	}

	r.ready.Answer(passing("owner_joined"))
	if err := r.live.GoLive(ctx, id, "mercy-live", rec.record); err != nil {
		t.Fatalf("GoLive = %v", err)
	}
	if rec.calls != 1 {
		t.Errorf("%d audit entries, want 1", rec.calls)
	}
	c, _, _ := r.store.Find(ctx, id)
	if c.Status != domain.Active {
		t.Errorf("status %s", c.Status)
	}
	hist := r.store.History()
	if last := hist[len(hist)-1]; last.Clinic != id || last.From != domain.PendingSetup || last.To != domain.Active || last.Actor != "platform:"+r.op.ID.String() {
		t.Errorf("history %+v", last)
	}
	if at := r.store.ActivatedAt(id); !at.Equal(r.clock.Now()) {
		t.Errorf("activated at %v, want %v", at, r.clock.Now())
	}
	if ev := r.store.Activated(); len(ev) != 1 || ev[0].ClinicID != id || ev[0].Slug != "mercy-live" || ev[0].Kind != domain.Real {
		t.Errorf("events %+v", ev)
	}
	// The public page now says it is open.
	if page, err := r.reg.Entry(context.Background(), "mercy-live"); err != nil || page.State != domain.EntryOpen {
		t.Errorf("entry page: %+v, %v", page, err)
	}
	// A second press (a double click, a retry) is refused and writes nothing.
	if err := r.live.GoLive(ctx, id, "mercy-live", rec.record); !errors.Is(err, app.ErrWrongState) || rec.calls != 1 || len(r.store.Activated()) != 1 {
		t.Errorf("second press: %v, entries %d, events %d", err, rec.calls, len(r.store.Activated()))
	}
}

func TestGoLiveNeedsTheClinicsOwnAddressTypedBeforeAnythingIsRead(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "typed-right")
	r.recordAll(t, id)
	r.openGate(t)
	rec := &recorder{}
	for _, typed := range []string{"", "typed-wrong", "Typed-Right", "typed-right-two", "typed", "other"} {
		if err := r.live.GoLive(r.operator(), id, typed, rec.record); !errors.Is(err, domain.ErrConfirmation) {
			t.Errorf("typed %q: %v", typed, err)
		}
	}
	if rec.calls != 0 || len(r.ready.Asked()) != 0 {
		t.Errorf("entries %d, modules asked %d: a wrong confirmation must stop everything", rec.calls, len(r.ready.Asked()))
	}
	// Spaces around the right one are not a different address.
	if err := r.live.GoLive(r.operator(), id, "  typed-right \n", rec.record); err != nil {
		t.Errorf("typed with spaces: %v", err)
	}
}

func TestOnlyAClinicInSetupCanGoLiveAndAnUnknownOneIsNotFound(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "gone-already")
	rec := &recorder{}
	for _, st := range []domain.Status{domain.Active, domain.PastDue, domain.Suspended, domain.Archived, domain.Deleted} {
		r.store.SetStatus(id, st, map[bool]domain.Reason{true: domain.Closure}[st == domain.Suspended])
		if err := r.live.GoLive(r.operator(), id, "gone-already", rec.record); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("%s: %v", st, err)
		}
		list, err := r.live.Checklist(r.operator(), id)
		if err != nil || list.CanGoLive() || !slices.Contains(blockerKeys(list.Blockers), "state:status") {
			t.Errorf("%s: checklist can go live %v (%v), blockers %v", st, list.CanGoLive(), err, blockerKeys(list.Blockers))
		}
	}
	if err := r.live.GoLive(r.operator(), ids.New(), "x", rec.record); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown clinic: %v", err)
	}
	if rec.calls != 0 {
		t.Error("an entry was written for a clinic that could not go live")
	}
}

// closingModule is a module whose check, as a side effect, closes the real-data gate: the operator
// closing it in another window while the checks run.
type closingModule struct{ store *fake.Store }

func (m closingModule) Checks(context.Context, ids.ID) ([]domain.Check, error) {
	m.store.SetGateOpen(false)
	return []domain.Check{passing("owner_joined")}, nil
}

func TestAGateClosedWhileTheChecksRunStillStopsTheOpening(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "race")
	r.recordAll(t, id)
	r.openGate(t)
	live, err := app.NewGoLive(&app.GoLive{Clinics: r.store, Store: r.store, Clock: r.clock,
		Sources: []ports.ReadinessSource{{Module: "identity", Readiness: closingModule{r.store}}}})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	var nr *app.NotReady
	if err := live.GoLive(r.operator(), id, "race", rec.record); !errors.As(err, &nr) || len(nr.Blockers) != 1 || nr.Blockers[0].Source != domain.BlockGate {
		t.Fatalf("GoLive = %v (%+v)", err, nr)
	}
	if c, _, _ := r.store.Find(r.operator(), id); c.Status != domain.PendingSetup || rec.calls != 0 || len(r.store.Activated()) != 0 {
		t.Errorf("status %s, entries %d, events %d", c.Status, rec.calls, len(r.store.Activated()))
	}
}

// pressingModule is a module whose check, as a side effect, takes the clinic out of setup: another
// press (or an archive) getting there first while the checks run.
type pressingModule struct {
	store  *fake.Store
	clinic ids.ID
}

func (m pressingModule) Checks(context.Context, ids.ID) ([]domain.Check, error) {
	m.store.SetStatus(m.clinic, domain.Archived, "")
	return []domain.Check{passing("owner_joined")}, nil
}

func TestAClinicTakenOutOfSetupWhileTheChecksRunIsAWrongStateAndNothingIsWritten(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "beaten")
	r.recordAll(t, id)
	r.openGate(t)
	live, err := app.NewGoLive(&app.GoLive{Clinics: r.store, Store: r.store, Clock: r.clock,
		Sources: []ports.ReadinessSource{{Module: "identity", Readiness: pressingModule{r.store, id}}}})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	if err := live.GoLive(r.operator(), id, "beaten", rec.record); !errors.Is(err, app.ErrWrongState) {
		t.Fatalf("GoLive = %v, want ErrWrongState", err)
	}
	if rec.calls != 0 || len(r.store.Activated()) != 0 {
		t.Errorf("entries %d, events %d", rec.calls, len(r.store.Activated()))
	}
}

func TestAnEntryThatCannotBeWrittenMeansTheClinicDoesNotOpen(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "no-entry")
	r.recordAll(t, id)
	r.openGate(t)
	rec := &recorder{err: errors.New("audit is down")}
	if err := r.live.GoLive(r.operator(), id, "no-entry", rec.record); err == nil {
		t.Fatal("the clinic opened with no entry")
	}
	if c, _, _ := r.store.Find(r.operator(), id); c.Status != domain.PendingSetup || len(r.store.Activated()) != 0 {
		t.Errorf("status %s, events %d", c.Status, len(r.store.Activated()))
	}
}

func TestManualItemsAreKeptWithTheirHistoryAndTheLatestOneCounts(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "papers")
	ctx := r.operator()
	rec := &recorder{}

	m, err := r.live.RecordManual(ctx, id, "processor_agreement", domain.ManualInput{Done: true, Note: " Signed on 3 December ", Evidence: "Agreement PA-004"}, rec.record)
	if err != nil || !m.Done || m.Note != "Signed on 3 December" || m.By != r.op.ID || !m.At.Equal(r.clock.Now()) {
		t.Fatalf("RecordManual = %+v, %v", m, err)
	}
	r.clock.Advance(time.Hour)
	// Taken back, with the reason: it blocks again.
	if _, err := r.live.RecordManual(ctx, id, "processor_agreement", domain.ManualInput{Note: "It was for the wrong legal entity"}, rec.record); err != nil {
		t.Fatal(err)
	}
	list, _ := r.live.Checklist(ctx, id)
	var row app.ManualRow
	for _, m := range list.Manual {
		if m.Item.Key == "processor_agreement" {
			row = m
		}
	}
	if row.Done() || row.Record == nil || row.Record.Note != "It was for the wrong legal entity" {
		t.Errorf("row %+v", row)
	}
	for _, b := range list.Blockers {
		if b.Key == "processor_agreement" && !strings.HasPrefix(b.Reason, "Taken back: ") {
			t.Errorf("blocker %+v", b)
		}
	}
	// Recorded again.
	if _, err := r.live.RecordManual(ctx, id, "processor_agreement", domain.ManualInput{Done: true, Note: "Right entity", Evidence: "Agreement PA-005"}, rec.record); err != nil {
		t.Fatal(err)
	}
	list, _ = r.live.Checklist(ctx, id)
	if done := slices.IndexFunc(list.Manual, func(m app.ManualRow) bool { return m.Item.Key == "processor_agreement" && m.Done() }); done < 0 {
		t.Error("the latest record, done, does not count")
	}
	log := r.store.ManualLog()
	if len(log) != 3 || log[0].Evidence != "Agreement PA-004" || log[1].Done || log[2].Evidence != "Agreement PA-005" || rec.calls != 3 {
		t.Errorf("history %+v, entries %d", log, rec.calls)
	}
}

func TestAManualRecordIsRefusedForWhatItShouldBe(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "strict")
	ctx := r.operator()
	rec := &recorder{}
	good := domain.ManualInput{Done: true, Note: "n", Evidence: "e"}

	if _, err := r.live.RecordManual(ctx, id, "no_such_item", good, rec.record); !errors.Is(err, app.ErrUnknownItem) {
		t.Errorf("an unknown item: %v", err)
	}
	if _, err := r.live.RecordManual(ctx, id, "public_phone", domain.ManualInput{Done: true}, rec.record); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("no note or evidence: %v", err)
	}
	if _, err := r.live.RecordManual(ctx, ids.New(), "public_phone", good, rec.record); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
	for _, st := range []domain.Status{domain.Archived, domain.Deleted} {
		r.store.SetStatus(id, st, "")
		if _, err := r.live.RecordManual(ctx, id, "public_phone", good, rec.record); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("%s: %v", st, err)
		}
	}
	r.store.SetStatus(id, domain.PendingSetup, "")
	rec.err = errors.New("audit is down")
	if _, err := r.live.RecordManual(ctx, id, "public_phone", good, rec.record); err == nil {
		t.Error("recorded with no entry")
	}
	if len(r.store.ManualLog()) != 0 {
		t.Errorf("%d records were kept", len(r.store.ManualLog()))
	}
}

func TestTheRealDataGateOpensOnlyOnTwoSignoffsAndThePhraseForTheClinicsWaiting(t *testing.T) {
	r := newRig(t)
	r.create(t, "waiting-one")
	r.create(t, "waiting-two")
	r.store.SetStatus(r.create(t, "already-open"), domain.Active, "")
	if _, err := r.prov.CreateClinic(r.operator(), demoForm("a-demo")); err != nil {
		t.Fatal(err)
	}
	ctx := r.operator()

	view, err := r.live.Gate(ctx, domain.SettingRealDataAllowed)
	if err != nil {
		t.Fatal(err)
	}
	// Only the REAL clinics still in setup are affected: not the open one, not the demo.
	if view.Gate.Open || view.Gate.Version != 0 || len(view.Affected) != 2 || view.Phrase != "open real data for 2 clinics" {
		t.Fatalf("view %+v", view)
	}
	so := domain.SignoffInput{Signer: "Wanjiru Kamau", Role: "Advocate", Reference: "Opinion letter 2026-11-30", SignedOn: "2026-12-01"}
	open := func(mod func(*app.GateRequest)) (app.GateView, error) {
		req := app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Confirm: view.Phrase, Hosting: so, Consent: so}
		mod(&req)
		return r.live.SetGate(ctx, req, (&recorder{}).record)
	}
	for name, mod := range map[string]func(*app.GateRequest){
		"no phrase":       func(q *app.GateRequest) { q.Confirm = "" },
		"the wrong count": func(q *app.GateRequest) { q.Confirm = domain.OpenPhrase(3) },
		"yes":             func(q *app.GateRequest) { q.Confirm = "yes" },
	} {
		if _, err := open(mod); !errors.Is(err, domain.ErrConfirmation) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, mod := range map[string]func(*app.GateRequest){
		"no hosting sign-off":  func(q *app.GateRequest) { q.Hosting = domain.SignoffInput{} },
		"no consent sign-off":  func(q *app.GateRequest) { q.Consent = domain.SignoffInput{} },
		"a sign-off to come":   func(q *app.GateRequest) { q.Consent.SignedOn = "2027-01-01" },
		"a sign-off no person": func(q *app.GateRequest) { q.Hosting.Signer = "" },
	} {
		_, err := open(mod)
		var v *domain.ValidationError
		if !errors.As(err, &v) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if g, _ := r.store.Gate(ctx); g.Open || len(r.store.GateLog()) != 0 {
		t.Fatal("the gate changed on a refused request")
	}

	rec := &recorder{}
	got, err := r.live.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Confirm: view.Phrase, Hosting: so,
		Consent: domain.SignoffInput{Signer: "Peter Otieno", Role: "Data protection counsel", Reference: "Consent text v3 approval", SignedOn: "2026-12-05"}}, rec.record)
	if err != nil || !got.Gate.Open || got.Gate.Version != 1 || got.Gate.ChangedBy != r.op.ID || rec.calls != 1 {
		t.Fatalf("SetGate = %+v, %v, entries %d", got, err, rec.calls)
	}
	log := r.store.GateLog()
	if len(log) != 1 || log[0].Hosting.Signer != "Wanjiru Kamau" || log[0].Consent.Signer != "Peter Otieno" || log[0].Consent.Reference != "Consent text v3 approval" {
		t.Errorf("the gate's history: %+v", log)
	}

	// Opening an open gate changes nothing and writes no entry.
	if _, err := open(func(q *app.GateRequest) {}); err != nil || rec.calls != 1 || len(r.store.GateLog()) != 1 {
		t.Errorf("opening an open gate: %v, entries %d, history %d", err, rec.calls, len(r.store.GateLog()))
	}
	// Closing needs no sign-off and no phrase; it suspends no one.
	got, err = r.live.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: false}, rec.record)
	if err != nil || got.Gate.Open || got.Gate.Version != 2 || rec.calls != 2 {
		t.Fatalf("close = %+v, %v, entries %d", got, err, rec.calls)
	}
	if c, _, _ := r.store.Find(ctx, mustFind(t, r, "already-open")); c.Status != domain.Active {
		t.Error("closing the gate changed a clinic that was already open")
	}
	if _, err := r.live.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed}, rec.record); err != nil || rec.calls != 2 {
		t.Errorf("closing a closed gate: %v, entries %d", err, rec.calls)
	}
}

func mustFind(t *testing.T, r *rig, slug string) ids.ID {
	t.Helper()
	got, ok, err := r.store.Resolve(context.Background(), domain.Slug(slug))
	if err != nil || !ok {
		t.Fatalf("resolve %s: %v, %v", slug, ok, err)
	}
	return got.ID
}

func TestAConfirmationForClinicsThatChangedIsRefusedAndAnUnknownSettingIsNotFound(t *testing.T) {
	r := newRig(t)
	r.create(t, "first-waiting")
	ctx := r.operator()
	view, _ := r.live.Gate(ctx, domain.SettingRealDataAllowed)
	// A second clinic is created after the page loaded: the phrase the operator typed no longer fits.
	r.create(t, "second-waiting")
	so := domain.SignoffInput{Signer: "S", Role: "R", Reference: "Ref", SignedOn: "2026-12-01"}
	_, err := r.live.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Confirm: view.Phrase, Hosting: so, Consent: so}, (&recorder{}).record)
	if !errors.Is(err, domain.ErrConfirmation) {
		t.Errorf("a stale phrase: %v", err)
	}
	// Between the check and the change a clinic appears: the store refuses it too.
	r.store.SetGateOpen(false)
	if _, err := r.store.SetGate(ctx, true, domain.Signoff{}, domain.Signoff{}, r.op.ID, 1, r.clock.Now(), (&recorder{}).record); !errors.Is(err, ports.ErrGateStale) {
		t.Errorf("a stale count at the store: %v", err)
	}
	if _, err := r.live.Gate(ctx, "reviews_allowed"); !errors.Is(err, app.ErrUnknownSetting) {
		t.Errorf("an unknown setting: %v", err)
	}
	if _, err := r.live.SetGate(ctx, app.GateRequest{Setting: "reviews_allowed", Open: true}, (&recorder{}).record); !errors.Is(err, app.ErrUnknownSetting) {
		t.Errorf("an unknown setting changed: %v", err)
	}
}
