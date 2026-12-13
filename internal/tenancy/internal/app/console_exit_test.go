package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// factsSince returns what was written to the platform trail after the first n entries.
func (r *consoleRig) factsSince(n int) []ports.Fact {
	var out []ports.Fact
	for _, f := range r.facts.Recorded()[n:] {
		out = append(out, f.Fact)
	}
	return out
}

func TestEveryExitActionOfTheConsoleNeedsAFreshSecondFactorExceptReading(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	clinic := r.leaving(t, "stale-exit")
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	ctx := r.session(t, cookie)
	before := len(r.facts.Recorded())

	if _, err := r.c.PrepareExport(ctx, clinic); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("PrepareExport: %v", err)
	}
	if _, err := r.c.ArchiveClinic(ctx, clinic, "x"); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("ArchiveClinic: %v", err)
	}
	if _, err := r.c.ReopenClinic(ctx, clinic, "x"); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("ReopenClinic: %v", err)
	}
	if err := r.c.EraseClinic(ctx, clinic, "Mercy Clinic"); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("EraseClinic: %v", err)
	}
	if err := r.c.ResetDemo(ctx, clinic); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("ResetDemo: %v", err)
	}
	if n := len(r.facts.Recorded()); n != before {
		t.Errorf("%d entries for refused calls", n-before)
	}
	if len(r.blobs.Keys()) != 0 || r.intake.Erases() != 0 {
		t.Error("a refused call did something")
	}
	if _, err := r.c.ExitOverview(ctx, clinic); err != nil {
		t.Errorf("reading the overview with a stale second factor: %v", err)
	}
	// None of them works without a session at all.
	if _, err := r.c.ExitOverview(context.Background(), clinic); err == nil {
		t.Error("the overview is open to anybody")
	}
	if _, err := r.c.PrepareExport(context.Background(), clinic); err == nil {
		t.Error("PrepareExport is open to anybody")
	}
}

func TestTheWholeWayOutIsOnThePlatformTrailWithTheClinicAsItsSubject(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	clinic := r.leaving(t, "trail-exit")
	subject := ports.Subject{Kind: "clinic", ID: clinic}
	start := len(r.facts.Recorded())

	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	b, err := r.c.PrepareExport(ctx, clinic)
	if err != nil || b.Status != domain.BundleReady {
		t.Fatal(b, err)
	}
	if _, err := r.exit.ConfirmExport(context.Background(), clinic, b.ID, "mercy clinic", app.OwnerActor(ids.New()), noEntry); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(domain.CoolingOff + time.Minute)
	ctx = r.session(t, r.signIn(t))
	if err := r.c.EraseClinic(ctx, clinic, "Mercy Clinic"); err != nil {
		t.Fatal(err)
	}
	want := []ports.Fact{ports.FactExportPrepared, ports.FactErasureStarted, ports.FactClinicErased, ports.FactKeyDestroyed}
	got := r.factsSince(start)
	// A sign-in came between the two parts.
	var kept []ports.Fact
	for _, f := range got {
		if f != ports.FactConsoleLogin {
			kept = append(kept, f)
		}
	}
	if len(kept) != len(want) {
		t.Fatalf("the trail %v, want %v", got, want)
	}
	for i := range want {
		if kept[i] != want[i] {
			t.Errorf("entry %d is %s, want %s", i, kept[i], want[i])
		}
	}
	for _, f := range r.facts.Recorded()[start:] {
		if f.Fact != ports.FactConsoleLogin && f.Subject != subject {
			t.Errorf("%s has subject %+v", f.Fact, f.Subject)
		}
		if f.Fact != ports.FactConsoleLogin && f.Principal.ID != r.op.ID {
			t.Errorf("%s by %+v", f.Fact, f.Principal)
		}
	}
}

func TestArchivingReopeningAndResettingAreOnTheTrailAndNothingHappensWhenTheEntryFails(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	clinic := r.leaving(t, "trail-small")
	r.store.SetStatus(clinic, domain.Suspended, domain.Cause)
	start := len(r.facts.Recorded())

	r.facts.Err = errors.New("audit is down")
	if _, err := r.c.ArchiveClinic(ctx, clinic, "ended"); err == nil {
		t.Fatal("archived with no entry")
	}
	if c, _, _ := r.store.Find(ctx, clinic); c.Status != domain.Suspended || r.events("clinic.archived", clinic) != 0 {
		t.Error("a failed entry archived the clinic")
	}
	if _, err := r.c.PrepareExport(ctx, clinic); err == nil {
		t.Fatal("exported with no entry")
	}
	r.facts.Err = nil
	if _, err := r.c.ArchiveClinic(ctx, clinic, "ended"); err != nil {
		t.Fatal(err)
	}
	r.facts.Err = errors.New("audit is down")
	if _, err := r.c.ReopenClinic(ctx, clinic, "back"); err == nil {
		t.Fatal("reopened with no entry")
	}
	if c, _, _ := r.store.Find(ctx, clinic); c.Status != domain.Archived {
		t.Errorf("a failed entry reopened the clinic: %s", c.Status)
	}
	r.facts.Err = nil
	if _, err := r.c.ReopenClinic(ctx, clinic, "back"); err != nil {
		t.Fatal(err)
	}
	if got := r.factsSince(start); len(got) != 2 || got[0] != ports.FactClinicArchived || got[1] != ports.FactClinicReopened {
		t.Errorf("the trail %v", got)
	}
}

func TestErasingFromTheConsoleRefusesTheWrongNameBeforeAnyEntryOrChange(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	clinic := r.leaving(t, "wrong-name")
	r.coolingOff(t, clinic)
	ctx = r.session(t, r.signIn(t))
	start := len(r.facts.Recorded())
	if err := r.c.EraseClinic(ctx, clinic, "Mercy"); !errors.Is(err, app.ErrNameMismatch) {
		t.Fatalf("a wrong name: %v", err)
	}
	if n := len(r.facts.Recorded()); n != start || !r.vault.Has(clinic, 1) {
		t.Errorf("%d entries and key %v after a refused erase", n-start, r.vault.Has(clinic, 1))
	}
	// If the entry that closes the erasure fails, the clinic stays archived and the erasure can be pressed again.
	r.facts.Err = errors.New("audit is down")
	if err := r.c.EraseClinic(ctx, clinic, "Mercy Clinic"); err == nil {
		t.Fatal("erased with no entry")
	}
	if c, _, _ := r.store.Find(ctx, clinic); c.Status == domain.Deleted {
		t.Error("the clinic was deleted although its entries failed")
	}
	r.facts.Err = nil
	if err := r.c.EraseClinic(ctx, clinic, "Mercy Clinic"); err != nil {
		t.Fatalf("pressing again: %v", err)
	}
	if c, _, _ := r.store.Find(ctx, clinic); c.Status != domain.Deleted {
		t.Errorf("the clinic is %s", c.Status)
	}
}
