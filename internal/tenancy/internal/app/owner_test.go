package app_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ownerAuthz answers as Identity would: who the caller is, and an error for anything that is not allowed.
type ownerAuthz struct {
	caller ports.OwnerCaller
	deny   map[ports.OwnerAction]error
	asked  []ports.OwnerAction
}

func (a *ownerAuthz) Authorize(_ context.Context, act ports.OwnerAction) (ports.OwnerCaller, error) {
	a.asked = append(a.asked, act)
	if err := a.deny[act]; err != nil {
		return ports.OwnerCaller{}, err
	}
	return a.caller, nil
}

type fact struct {
	f      ports.OwnerFact
	clinic ids.ID
}

type ownerFacts struct {
	got  []fact
	fail error
}

func (o *ownerFacts) Record(_ context.Context, _ db.DBTX, f ports.OwnerFact, clinic ids.ID) error {
	if o.fail != nil {
		return o.fail
	}
	o.got = append(o.got, fact{f, clinic})
	return nil
}

type ownerRig struct {
	*rig
	owner  *app.Owner
	authz  *ownerAuthz
	facts  *ownerFacts
	clinic ids.ID
	user   ids.ID
}

func newOwnerRig(t *testing.T, slug string) *ownerRig {
	t.Helper()
	r := newRig(t)
	o := &ownerRig{rig: r, authz: &ownerAuthz{deny: map[ports.OwnerAction]error{}}, facts: &ownerFacts{}, user: ids.New()}
	o.clinic = r.leaving(t, slug)
	o.authz.caller = ports.OwnerCaller{Clinic: o.clinic, User: o.user}
	var err error
	if o.owner, err = app.NewOwner(&app.Owner{Exit: r.exit, Authz: o.authz, Facts: o.facts}); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestTheOwnerNeedsAnExitAnAuthzAndFacts(t *testing.T) {
	r := newRig(t)
	for name, o := range map[string]*app.Owner{
		"no exit":  {Authz: &ownerAuthz{}, Facts: &ownerFacts{}},
		"no authz": {Exit: r.exit, Facts: &ownerFacts{}},
		"no facts": {Exit: r.exit, Authz: &ownerAuthz{}},
	} {
		if _, err := app.NewOwner(o); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestEveryOwnerActionAsksFirstAndAnythingRefusedChangesNothing(t *testing.T) {
	for i, why := range []error{ports.ErrUnauthenticated, ports.ErrForbidden, ports.ErrStepUp} {
		o := newOwnerRig(t, "refused-"+string(rune('a'+i))+"-clinic")
		o.authz.deny[ports.OwnerLook], o.authz.deny[ports.OwnerManage] = why, why
		ctx := context.Background()
		b := ids.New()
		calls := map[string]func() error{
			"view":    func() error { _, err := o.owner.View(ctx); return err },
			"close":   func() error { _, err := o.owner.RequestClosure(ctx); return err },
			"export":  func() error { _, err := o.owner.StartExport(ctx); return err },
			"bundle":  func() error { _, err := o.owner.Bundle(ctx, b); return err },
			"confirm": func() error { _, err := o.owner.ConfirmExport(ctx, b, "Mercy Clinic"); return err },
			"zip":     func() error { return o.owner.Download(ctx, b, &bytes.Buffer{}) },
		}
		for name, call := range calls {
			if err := call(); !errors.Is(err, why) {
				t.Errorf("%s with %v: %v", name, why, err)
			}
		}
		c, _, _ := o.store.Find(ctx, o.clinic)
		if c.Status != domain.Active || len(o.facts.got) != 0 || len(o.store.BillingHistory()) != 0 {
			t.Errorf("%v changed something: %s, %d entries", why, c.Status, len(o.facts.got))
		}
		bs, _ := o.store.Bundles(ctx, o.clinic)
		if len(bs) != 0 {
			t.Errorf("%v: %d bundles were made", why, len(bs))
		}
	}
}

func TestLookingNeedsNoFreshSecondFactorAndChangingOrDownloadingDoes(t *testing.T) {
	o := newOwnerRig(t, "which-action")
	ctx := context.Background()
	o.authz.deny[ports.OwnerManage] = ports.ErrStepUp // an old second factor
	if _, err := o.owner.View(ctx); err != nil {
		t.Fatalf("looking: %v", err)
	}
	o.store.SetStatus(o.clinic, domain.Suspended, domain.Closure)
	b := o.exported(t, o.clinic)
	if _, err := o.owner.Bundle(ctx, b.ID); err != nil {
		t.Fatalf("looking at a bundle: %v", err)
	}
	if err := o.owner.Download(ctx, b.ID, &bytes.Buffer{}); !errors.Is(err, ports.ErrStepUp) {
		t.Errorf("downloading with an old second factor: %v", err)
	}
	for _, a := range o.authz.asked {
		if a != ports.OwnerLook && a != ports.OwnerManage {
			t.Errorf("asked about %d", a)
		}
	}
}

func TestTheOwnerClosesTheirOwnClinicAndItIsOnTheClinicsOwnChain(t *testing.T) {
	o := newOwnerRig(t, "owner-closes")
	ctx := context.Background()
	v, err := o.owner.View(ctx)
	if err != nil || v.Status != domain.Active || !v.CanClose || v.Mode == domain.WindDown || len(v.Bundles) != 0 || v.Erasure != nil {
		t.Fatalf("before closing: %+v, %v", v, err)
	}
	t1, err := o.owner.RequestClosure(ctx)
	if err != nil || t1.To != domain.Suspended || t1.Reason != domain.Closure || t1.Mode != domain.WindDown {
		t.Fatalf("closing: %+v, %v", t1, err)
	}
	if len(o.facts.got) != 1 || o.facts.got[0] != (fact{ports.OwnerClosureRequested, o.clinic}) {
		t.Errorf("entries %+v", o.facts.got)
	}
	h := o.store.BillingHistory()
	if len(h) == 0 || h[len(h)-1].Actor != app.OwnerActor(o.user) {
		t.Errorf("history %+v", h)
	}
	if v, _ = o.owner.View(ctx); v.CanClose || v.Status != domain.Suspended || v.Mode != domain.WindDown {
		t.Errorf("after closing: %+v", v)
	}
	if _, err := o.owner.RequestClosure(ctx); !errors.Is(err, app.ErrWrongState) || len(o.facts.got) != 1 {
		t.Errorf("closing twice: %v, %d entries", err, len(o.facts.got))
	}
}

func TestAClosureWhoseEntryCannotBeWrittenDoesNotHappen(t *testing.T) {
	o := newOwnerRig(t, "entry-fails")
	o.facts.fail = errors.New("the trail is down")
	if _, err := o.owner.RequestClosure(context.Background()); err == nil {
		t.Fatal("closed with no entry")
	}
	if c, _, _ := o.store.Find(context.Background(), o.clinic); c.Status != domain.Active {
		t.Errorf("the clinic is %s", c.Status)
	}
}

func TestTheOwnerBuildsConfirmsAndDownloadsTheirExportAndOnlyTheirs(t *testing.T) {
	o := newOwnerRig(t, "owner-exports")
	other := o.leaving(t, "someone-else")
	ctx := context.Background()
	if _, err := o.owner.RequestClosure(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := o.owner.StartExport(ctx)
	if err != nil || b.Status != domain.BundleReady || len(b.Progress) != 2 || b.Clinic != o.clinic || b.RequestedBy != app.OwnerActor(o.user) {
		t.Fatalf("export: %+v, %v", b, err)
	}
	if again, err := o.owner.StartExport(ctx); err != nil || again.ID == b.ID {
		t.Fatalf("a second press after a ready bundle makes another: %+v, %v", again, err)
	}
	created := 0
	for _, f := range o.facts.got {
		if f.f == ports.OwnerExportCreated && f.clinic == o.clinic {
			created++
		}
	}
	if created != 2 {
		t.Errorf("%d export entries, want one for each bundle made", created)
	}
	got, err := o.owner.Bundle(ctx, b.ID)
	if err != nil || got.ID != b.ID {
		t.Fatalf("bundle: %+v, %v", got, err)
	}

	var zipped bytes.Buffer
	if err := o.owner.Download(ctx, b.ID, &zipped); err != nil {
		t.Fatalf("download: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
	if err != nil || len(zr.File) < 3 {
		t.Fatalf("zip: %v, %d files", err, len(zr.File))
	}

	// A wrong name is refused and writes nothing; the right one archives the clinic and starts the cooling-off.
	before := len(o.facts.got)
	if _, err := o.owner.ConfirmExport(ctx, b.ID, "Another Clinic"); !errors.Is(err, domain.ErrNameMismatch) || len(o.facts.got) != before {
		t.Fatalf("a wrong name: %v, %d entries", err, len(o.facts.got)-before)
	}
	er, err := o.owner.ConfirmExport(ctx, b.ID, "  mercy   CLINIC ")
	if err != nil || er.Status != domain.ErasureCooling || er.ConfirmedBy != app.OwnerActor(o.user) || !er.CoolingUntil.Equal(er.ConfirmedAt.Add(domain.CoolingOff)) {
		t.Fatalf("confirm: %+v, %v", er, err)
	}
	if c, _, _ := o.store.Find(ctx, o.clinic); c.Status != domain.Archived {
		t.Errorf("the clinic is %s", c.Status)
	}
	last := o.facts.got[len(o.facts.got)-1]
	if last != (fact{ports.OwnerExportConfirmed, o.clinic}) {
		t.Errorf("last entry %+v", last)
	}
	v, _ := o.owner.View(ctx)
	if v.Erasure == nil || v.Erasure.Status != domain.ErasureCooling || v.Status != domain.Archived {
		t.Errorf("after confirming: %+v", v)
	}

	// Another clinic's bundle is not this owner's, by id or by name: the clinic comes from the caller.
	o.store.SetStatus(other, domain.Suspended, domain.Closure)
	ob := o.exported(t, other)
	if _, err := o.owner.Bundle(ctx, ob.ID); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another clinic's bundle: %v", err)
	}
	if err := o.owner.Download(ctx, ob.ID, &bytes.Buffer{}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("downloading another clinic's bundle: %v", err)
	}
	if _, err := o.owner.ConfirmExport(ctx, ob.ID, "Mercy Clinic"); !errors.Is(err, app.ErrNotFound) && !errors.Is(err, app.ErrWrongState) {
		t.Errorf("confirming another clinic's bundle: %v", err)
	}
	if c, _, _ := o.store.Find(ctx, other); c.Status != domain.Suspended {
		t.Errorf("the other clinic is %s", c.Status)
	}
}

func TestAnOwnersExportThatFailsInOneModuleAnswersWithTheBundleAndRetriesThatPart(t *testing.T) {
	o := newOwnerRig(t, "owner-retry")
	ctx := context.Background()
	if _, err := o.owner.RequestClosure(ctx); err != nil {
		t.Fatal(err)
	}
	o.notes.FailExport(errors.New("records module down"))
	b, err := o.owner.StartExport(ctx)
	if !errors.Is(err, domain.ErrExportIncomplete) || b.Status != domain.BundleBuilding {
		t.Fatalf("first press: %+v, %v", b, err)
	}
	o.notes.FailExport(nil)
	again, err := o.owner.StartExport(ctx)
	if err != nil || again.ID != b.ID || again.Status != domain.BundleReady {
		t.Fatalf("second press: %+v, %v", again, err)
	}
	created := 0
	for _, f := range o.facts.got {
		if f.f == ports.OwnerExportCreated {
			created++
		}
	}
	if created != 1 {
		t.Errorf("%d export entries for one bundle", created)
	}
}

func TestTheOwnersViewSaysWhetherAnExportCanBeBuiltAndNeverShowsWhy(t *testing.T) {
	o := newOwnerRig(t, "owner-view")
	ctx := context.Background()
	if v, _ := o.owner.View(ctx); !v.Ready {
		t.Error("the exit is not ready though every module is registered")
	}
	r := *o.exit
	r.Blobs = nil
	if v, err := (&app.Owner{Exit: &r, Authz: o.authz, Facts: o.facts}).View(ctx); err != nil || v.Ready {
		t.Errorf("with no store to put a bundle in the exit is ready: %+v, %v", v, err)
	}
	m := *o.exit
	m.Required = append(append([]string{}, m.Required...), "payments") // a module the platform requires and nobody registered
	if v, err := (&app.Owner{Exit: &m, Authz: o.authz, Facts: o.facts}).View(ctx); err != nil || v.Ready {
		t.Errorf("with a required module missing the exit is ready: %+v, %v", v, err)
	}
	if _, err := o.owner.RequestClosure(ctx); err != nil {
		t.Fatal(err)
	}
	o.notes.FailExport(errors.New("10.0.0.5: password=hunter2"))
	if _, err := o.owner.StartExport(ctx); !errors.Is(err, domain.ErrExportIncomplete) {
		t.Fatal(err)
	}
	v, _ := o.owner.View(ctx)
	if len(v.Bundles) != 1 || v.Bundles[0].Status != domain.BundleBuilding {
		t.Fatalf("bundles %+v", v.Bundles)
	}
	// The use case hands over the bundle as the store holds it; what the owner is shown is the HTTP layer's to choose
	// (it never prints LastError), and what is stored of a failure is a fixed sentence.
	for _, p := range v.Bundles[0].Progress {
		if bytes.Contains([]byte(p.LastError), []byte("hunter2")) || bytes.Contains([]byte(p.LastError), []byte("10.0.0.5")) {
			t.Errorf("a module's own words were kept: %q", p.LastError)
		}
	}
	o.clock.Advance(time.Hour)
}

// Each call asks for its own kind of permission: looking asks to look; closing, building, confirming and
// downloading ask to manage, which is what carries the fresh second factor.
func TestEachOwnerCallAsksForTheRightPermission(t *testing.T) {
	o := newOwnerRig(t, "right-permission")
	ctx := context.Background()
	b := ids.New()
	for _, c := range []struct {
		name string
		want ports.OwnerAction
		call func()
	}{
		{"view", ports.OwnerLook, func() { _, _ = o.owner.View(ctx) }},
		{"bundle", ports.OwnerLook, func() { _, _ = o.owner.Bundle(ctx, b) }},
		{"close", ports.OwnerManage, func() { _, _ = o.owner.RequestClosure(ctx) }},
		{"export", ports.OwnerManage, func() { _, _ = o.owner.StartExport(ctx) }},
		{"confirm", ports.OwnerManage, func() { _, _ = o.owner.ConfirmExport(ctx, b, "x") }},
		{"zip", ports.OwnerManage, func() { _ = o.owner.Download(ctx, b, &bytes.Buffer{}) }},
	} {
		o.authz.asked = nil
		c.call()
		if len(o.authz.asked) != 1 || o.authz.asked[0] != c.want {
			t.Errorf("%s asked %v, want only %v", c.name, o.authz.asked, c.want)
		}
	}
}
