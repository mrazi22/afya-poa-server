package app_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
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

// leaving makes an ACTIVE REAL clinic whose two modules hold some data.
func (r *rig) leaving(t *testing.T, slug string) ids.ID {
	t.Helper()
	id := r.active(t, slug)
	r.intake.Hold(id, "patients.ndjson", `{"name":"Wanjiru Kamau","phone":"+254700111222"}`)
	r.intake.Hold(id, "forms/base.json", `{"questions":3}`)
	r.notes.Hold(id, "notes.ndjson", `{"note":"chest pain, referred"}`)
	return id
}

func (r *rig) events(typ string, clinic ids.ID) int {
	n := 0
	for _, e := range r.store.BillingEvents() {
		if e.Type == typ && e.Clinic == clinic {
			n++
		}
	}
	return n
}

// archived brings a clinic to ARCHIVED through the operator's own path.
func (r *rig) archived(t *testing.T, clinic ids.ID) {
	t.Helper()
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	if _, err := r.exit.Archive(r.operator(), clinic, "closing", noEntry); err != nil {
		t.Fatal(err)
	}
}

// exported builds a READY bundle for the clinic.
func (r *rig) exported(t *testing.T, clinic ids.ID) domain.ExportBundle {
	t.Helper()
	b, err := r.exit.PrepareExport(r.operator(), clinic, noEntry)
	if err != nil || b.Status != domain.BundleReady || len(b.Progress) != 2 || !b.Progress[0].Done || !b.Progress[1].Done {
		t.Fatalf("export: %+v, %v", b, err)
	}
	return b
}

// coolingOff takes a clinic from ACTIVE to the end of its cooling-off, with the owner's confirmation.
func (r *rig) coolingOff(t *testing.T, clinic ids.ID) domain.Erasure {
	t.Helper()
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	b := r.exported(t, clinic)
	er, err := r.exit.ConfirmExport(context.Background(), clinic, b.ID, "mercy clinic", app.OwnerActor(ids.New()), noEntry)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	r.clock.Advance(domain.CoolingOff + time.Minute)
	return er
}

func TestTheOwnerClosesAWorkingRealClinicOnceAndItWindsDown(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "closing")
	owner := ids.New()
	entries := 0
	if _, err := r.exit.RequestClosure(context.Background(), clinic, owner, func(context.Context, db.DBTX) error { entries++; return nil }); err != nil {
		t.Fatal(err)
	}
	c, _, _ := r.store.Find(context.Background(), clinic)
	if c.Status != domain.Suspended || c.Reason != domain.Closure || entries != 1 || r.events("clinic.suspended", clinic) != 1 {
		t.Fatalf("after closing: %s %s, %d entries, %d events", c.Status, c.Reason, entries, r.events("clinic.suspended", clinic))
	}
	if m, _ := domain.ModeOf(c.Status, c.Reason); m != domain.WindDown {
		t.Errorf("mode %s", m)
	}
	h := r.store.BillingHistory()
	if last := h[len(h)-1]; last.Actor != app.OwnerActor(owner) || last.To != domain.Suspended || last.Reason != "CLOSURE" {
		t.Errorf("history %+v", last)
	}
	if _, err := r.exit.RequestClosure(context.Background(), clinic, owner, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("closing twice: %v", err)
	}
	if _, err := r.exit.RequestClosure(context.Background(), ids.New(), owner, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
	for i, s := range []domain.Status{domain.PendingSetup, domain.Archived, domain.Deleted} {
		other := r.create(t, "other-"+string(rune('a'+i))+"-clinic")
		r.store.SetStatus(other, s, "")
		if _, err := r.exit.RequestClosure(context.Background(), other, owner, noEntry); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("closing a %s clinic: %v", s, err)
		}
	}
	// A failed entry changes nothing.
	again := r.leaving(t, "closing-two")
	if _, err := r.exit.RequestClosure(context.Background(), again, owner, func(context.Context, db.DBTX) error { return errors.New("trail down") }); err == nil {
		t.Fatal("an entry that cannot be written must stop the closure")
	}
	if c, _, _ := r.store.Find(context.Background(), again); c.Status != domain.Active || r.events("clinic.suspended", again) != 0 {
		t.Error("a failed closure changed the clinic")
	}
}

func TestAnExportIsEveryModulesPartSealedAndListedWithChecksums(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "exporting")
	b := r.exported(t, clinic)
	if b.Manifest == nil || len(b.Checksum) != 32 || b.ExpiresAt.Sub(b.ReadyAt) != domain.BundleLifetime || b.RequestedBy != "platform:"+r.op.ID.String() {
		t.Fatalf("bundle %+v", b)
	}
	var names []string
	for _, m := range b.Manifest.Modules {
		for _, f := range m.Files {
			names = append(names, m.Module+"/"+f.Name)
			if f.SHA256 == "" || f.Bytes == 0 || !strings.HasPrefix(f.Object, b.Prefix) {
				t.Errorf("file %+v", f)
			}
		}
	}
	if strings.Join(names, ",") != "intake/forms/base.json,intake/patients.ndjson,records/notes.ndjson" {
		t.Errorf("manifest holds %v", names)
	}
	// What is in the store is sealed: no object holds a word of the clinic's data.
	if len(r.blobs.Keys()) != 3 {
		t.Fatalf("objects %v", r.blobs.Keys())
	}
	for _, k := range r.blobs.Keys() {
		rc, _ := r.blobs.Get(context.Background(), k)
		raw, _ := io.ReadAll(rc)
		if bytes.Contains(raw, []byte("Wanjiru")) || bytes.Contains(raw, []byte("chest pain")) || bytes.Contains(raw, []byte("questions")) {
			t.Errorf("%s is not sealed", k)
		}
	}
	// The owner gets the plain records in a zip, manifest first.
	var buf bytes.Buffer
	if err := r.exit.WriteBundle(context.Background(), clinic, b.ID, &buf); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var order []string
	for _, f := range zr.File {
		rc, _ := f.Open()
		raw, _ := io.ReadAll(rc)
		rc.Close()
		got[f.Name], order = string(raw), append(order, f.Name)
	}
	if order[0] != "manifest.json" || got["intake/patients.ndjson"] != `{"name":"Wanjiru Kamau","phone":"+254700111222"}` || got["records/notes.ndjson"] != `{"note":"chest pain, referred"}` || len(got) != 4 {
		t.Errorf("zip %v", order)
	}
	if !bytes.Equal(b.Manifest.Text(), []byte(got["manifest.json"])) {
		t.Error("the manifest in the zip is not the one that was checksummed")
	}
}

func TestAModuleThatFailsLeavesTheBundleBuildingAndOnlyItsPartIsTried(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "failing")
	r.notes.FailExport(errors.New("the records database is down: password=hunter2"))
	b, err := r.exit.PrepareExport(r.operator(), clinic, noEntry)
	if !errors.Is(err, app.ErrExportIncomplete) || b.Status != domain.BundleBuilding {
		t.Fatalf("a failed part: %+v, %v", b, err)
	}
	done := map[string]bool{}
	for _, p := range b.Progress {
		done[p.Module] = p.Done
	}
	if !done["intake"] || done["records"] || len(b.Progress) != 2 {
		t.Errorf("progress %+v", b.Progress)
	}
	if e := b.Progress[1].LastError; e == "" || strings.Contains(e, "hunter2") {
		t.Errorf("what is kept about the failure: %q (a module's own words must not be stored or shown)", e)
	}
	if err := r.exit.WriteBundle(context.Background(), clinic, b.ID, io.Discard); !errors.Is(err, app.ErrBundleNotReady) {
		t.Errorf("a partial bundle was offered: %v", err)
	}
	r.notes.FailExport(nil)
	again, err := r.exit.PrepareExport(r.operator(), clinic, noEntry)
	if err != nil || again.ID != b.ID || again.Status != domain.BundleReady {
		t.Fatalf("retry: %+v, %v", again, err)
	}
	if r.intake.Exports() != 1 || r.notes.Exports() != 2 {
		t.Errorf("modules asked %d and %d times: a part that was done must not be asked again", r.intake.Exports(), r.notes.Exports())
	}
	if bs, _ := r.store.Bundles(context.Background(), clinic); len(bs) != 1 {
		t.Errorf("%d bundles: pressing the button again must carry on the first", len(bs))
	}
}

func TestAModuleThatWritesAnUnsafeOrHugePartOrHidesAFailureFailsItsPartNotTheServer(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "badparts")
	r.notes.Hold(clinic, "../escape.txt", "x")
	b, err := r.exit.PrepareExport(r.operator(), clinic, noEntry)
	if !errors.Is(err, app.ErrExportIncomplete) {
		t.Fatalf("an unsafe part name: %v", err)
	}
	for _, p := range b.Progress {
		if p.Module == "records" && (p.Done || p.LastError == "") {
			t.Errorf("records %+v", p)
		}
	}
	if k := r.blobs.Keys(); slices.ContainsFunc(k, func(s string) bool { return strings.Contains(s, "escape") }) {
		t.Errorf("an unsafe part reached the store: %v", k)
	}

	r2 := newRig(t)
	clinic = r2.leaving(t, "hugepart")
	r2.notes.Hold(clinic, "huge.bin", strings.Repeat("x", domain.MaxPartBytes+1))
	if _, err := r2.exit.PrepareExport(r2.operator(), clinic, noEntry); !errors.Is(err, app.ErrExportIncomplete) {
		t.Errorf("a part past the limit: %v", err)
	}
	// A module that hides the writer's error still fails: the exit remembers what the writer refused.
	r3 := newRig(t)
	clinic = r3.leaving(t, "swallowed")
	hide := hidingExporter{inner: r3.notes}
	exit, _ := app.NewExit(&app.Exit{Clinics: r3.store, Store: r3.store, Vault: r3.vault, Blobs: r3.blobs,
		Participants: []ports.Participant{{Name: "records", Exporter: hide, Eraser: r3.notes}}, Required: []string{"records"}, Clock: r3.clock})
	r3.blobs.Fail("Put", errors.New("disk full"))
	if _, err := exit.PrepareExport(r3.operator(), clinic, noEntry); !errors.Is(err, app.ErrExportIncomplete) {
		t.Errorf("a swallowed write error: %v", err)
	}
}

// hidingExporter calls the module and then says it succeeded whatever the writer answered.
type hidingExporter struct{ inner *fake.Module }

func (h hidingExporter) ExportClinic(ctx context.Context, c ids.ID, w ports.BundleWriter) error {
	_ = h.inner.ExportClinic(ctx, c, w)
	return nil
}

func TestAnExportRefusesWhenNoStoreIsSetOrAModuleIsNotRegisteredOrThePrincipalIsNotTheOperator(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "refusals")
	build := func(blobs ports.BundleStore, required ...string) *app.Exit {
		e, err := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: blobs,
			Participants: []ports.Participant{r.intake.Participant(), r.notes.Participant()}, Required: required, Clock: r.clock})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	if _, err := build(nil, "intake", "records").PrepareExport(r.operator(), clinic, noEntry); !errors.Is(err, app.ErrNoBundleStore) {
		t.Errorf("no store: %v", err)
	}
	if _, err := build(r.blobs, "intake", "records", "payments").PrepareExport(r.operator(), clinic, noEntry); !errors.Is(err, app.ErrParticipantMissing) || !strings.Contains(err.Error(), "payments") {
		t.Errorf("a module missing: %v", err)
	}
	if bs, _ := r.store.Bundles(context.Background(), clinic); len(bs) != 0 {
		t.Error("a refused export left a bundle")
	}
	empty, _ := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: r.blobs, Clock: r.clock})
	if _, err := empty.PrepareExport(r.operator(), clinic, noEntry); !errors.Is(err, app.ErrParticipantMissing) {
		t.Errorf("no module at all: %v", err)
	}
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "staff": staff} {
		if _, err := r.exit.PrepareExport(ctx, clinic, noEntry); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("PrepareExport as %s: %v", name, err)
		}
	}
	// Only a clinic that has data can be exported.
	for i, s := range []domain.Status{domain.PendingSetup, domain.Deleted} {
		x := r.create(t, "x-clinic-"+string(rune('a'+i)))
		r.store.SetStatus(x, s, "")
		if _, err := r.exit.PrepareExport(r.operator(), x, noEntry); !errors.Is(err, app.ErrWrongState) {
			t.Errorf("exporting a %s clinic: %v", s, err)
		}
	}
	if _, err := r.exit.PrepareExport(r.operator(), ids.New(), noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
}

func TestADownloadRefusesAPartThatChangedAManifestThatChangedAndAnythingNotReady(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "tamper")
	b := r.exported(t, clinic)
	other := r.leaving(t, "tamper-other")
	ctx := context.Background()

	// Another clinic cannot fetch it by its id.
	if err := r.exit.WriteBundle(ctx, other, b.ID, io.Discard); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another clinic's bundle: %v", err)
	}
	if err := r.exit.WriteBundle(ctx, clinic, ids.New(), io.Discard); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown bundle: %v", err)
	}
	noStore, _ := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Participants: []ports.Participant{r.intake.Participant()}, Clock: r.clock})
	if err := noStore.WriteBundle(ctx, clinic, b.ID, io.Discard); !errors.Is(err, app.ErrNoBundleStore) {
		t.Errorf("a download with no store: %v", err)
	}
	// A flipped byte in a stored part: nothing is sent.
	r.blobs.Corrupt(b.Manifest.Modules[0].Files[0].Object)
	var buf bytes.Buffer
	if err := r.exit.WriteBundle(ctx, clinic, b.ID, &buf); !errors.Is(err, app.ErrTampered) || buf.Len() != 0 {
		t.Errorf("a corrupted part: %v, %d bytes sent", err, buf.Len())
	}
	// A part that is gone.
	if err := r.blobs.DeletePrefix(ctx, b.Prefix); err != nil {
		t.Fatal(err)
	}
	if err := r.exit.WriteBundle(ctx, clinic, b.ID, &buf); !errors.Is(err, app.ErrTampered) || buf.Len() != 0 {
		t.Errorf("a missing part: %v", err)
	}
	// A manifest edited in the database no longer matches its checksum.
	good := newRig(t)
	gc := good.leaving(t, "tamper-manifest")
	gb := good.exported(t, gc)
	good.store.TamperBundle(gb.ID, func(x *domain.ExportBundle) {
		m := *x.Manifest
		m.Modules = m.Modules[:1]
		x.Manifest = &m
	})
	if err := good.exit.WriteBundle(ctx, gc, gb.ID, &buf); !errors.Is(err, app.ErrTampered) {
		t.Errorf("an edited manifest: %v", err)
	}
	// A part swapped for another clinic's sealed part does not open (the clinic is part of what is sealed).
	sw := newRig(t)
	a, c := sw.leaving(t, "swap-a"), sw.leaving(t, "swap-c")
	ba, bc := sw.exported(t, a), sw.exported(t, c)
	fa, fc := ba.Manifest.Modules[0].Files[0], bc.Manifest.Modules[0].Files[0]
	rc, _ := sw.blobs.Get(ctx, fc.Object)
	_ = sw.blobs.Put(ctx, fa.Object, rc)
	if err := sw.exit.WriteBundle(ctx, a, ba.ID, io.Discard); !errors.Is(err, app.ErrTampered) {
		t.Errorf("another clinic's part: %v", err)
	}
	// Expired.
	exp := newRig(t)
	ec := exp.leaving(t, "expiring")
	eb := exp.exported(t, ec)
	exp.clock.Advance(domain.BundleLifetime)
	if err := exp.exit.WriteBundle(ctx, ec, eb.ID, io.Discard); !errors.Is(err, app.ErrBundleNotReady) {
		t.Errorf("an expired bundle: %v", err)
	}
}

func TestConfirmingTheExportNeedsTheClinicsNameAndAReadyBundleAndStartsTheCoolingOff(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "confirming")
	owner := app.OwnerActor(ids.New())
	ctx := context.Background()
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	b := r.exported(t, clinic)

	for _, typed := range []string{"", "Mercy", "Mercy Clinic Ltd"} {
		if _, err := r.exit.ConfirmExport(ctx, clinic, b.ID, typed, owner, noEntry); !errors.Is(err, app.ErrNameMismatch) {
			t.Errorf("typed %q: %v", typed, err)
		}
	}
	if _, ok, _ := r.store.Erasure(ctx, clinic); ok {
		t.Fatal("a wrong name started an erasure")
	}
	entries := 0
	er, err := r.exit.ConfirmExport(ctx, clinic, b.ID, "  MERCY  clinic ", owner, func(context.Context, db.DBTX) error { entries++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if er.Status != domain.ErasureCooling || er.CoolingUntil.Sub(er.ConfirmedAt) != domain.CoolingOff || er.ConfirmedBy != owner || er.Bundle != b.ID || entries != 1 {
		t.Errorf("erasure %+v, %d entries", er, entries)
	}
	if c, _, _ := r.store.Find(ctx, clinic); c.Status != domain.Archived || r.events("clinic.archived", clinic) != 1 {
		t.Errorf("a confirmed export archives the clinic: %s", c.Status)
	}
	// The same bundle again changes nothing: no second entry, no second event.
	again, err := r.exit.ConfirmExport(ctx, clinic, b.ID, "Mercy Clinic", owner, func(context.Context, db.DBTX) error { entries++; return nil })
	if err != nil || again.CoolingUntil != er.CoolingUntil || entries != 1 || r.events("clinic.archived", clinic) != 1 {
		t.Errorf("confirming twice: %+v, %v, %d entries", again, err, entries)
	}
	// Another bundle cannot take its place.
	b2, err := r.exit.StartExport(ctx, clinic, owner, noEntry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.exit.ConfirmExport(ctx, clinic, b2.ID, "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("a second bundle: %v", err)
	}
}

func TestAnExportCannotBeConfirmedWhileBuildingOrExpiredOrForAClinicStillWorkingOrForAnotherClinic(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	owner := app.OwnerActor(ids.New())
	working := r.leaving(t, "working")
	wb := r.exported(t, working)
	if _, err := r.exit.ConfirmExport(ctx, working, wb.ID, "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("a clinic still working: %v", err)
	}
	r.notes.FailExport(errors.New("down"))
	building := r.leaving(t, "building")
	r.store.SetStatus(building, domain.Suspended, domain.Closure)
	bb, _ := r.exit.PrepareExport(r.operator(), building, noEntry)
	if _, err := r.exit.ConfirmExport(ctx, building, bb.ID, "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("a bundle still building: %v", err)
	}
	r.notes.FailExport(nil)
	stale := r.leaving(t, "stale")
	r.store.SetStatus(stale, domain.Suspended, domain.Closure)
	sb := r.exported(t, stale)
	r.clock.Advance(domain.BundleLifetime + time.Hour)
	if _, err := r.exit.ConfirmExport(ctx, stale, sb.ID, "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("an expired bundle: %v", err)
	}
	if _, err := r.exit.ConfirmExport(ctx, stale, ids.New(), "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown bundle: %v", err)
	}
	if _, err := r.exit.ConfirmExport(ctx, building, sb.ID, "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("another clinic's bundle: %v", err)
	}
	if _, err := r.exit.ConfirmExport(ctx, ids.New(), sb.ID, "Mercy Clinic", owner, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
}

func TestAnErasureWaitsForTheOwnersConfirmationAndTheCoolingOffAndTheNameBeforeAnyModuleIsTouched(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "waiting")
	ctx := r.operator()
	r.archived(t, clinic) // archived by the operator, nobody confirmed anything
	erase := func(name string) error { return r.exit.Erase(ctx, clinic, name, noEntry, noEntry) }
	touched := func() bool { return r.intake.Erases() > 0 || r.notes.Erases() > 0 || r.vault.Destroyed() > 0 }

	if err := erase("Mercy Clinic"); !errors.Is(err, app.ErrNotReadyToErase) || touched() {
		t.Fatalf("with no confirmation: %v", err)
	}
	b := r.exported(t, clinic)
	if _, err := r.exit.ConfirmExport(context.Background(), clinic, b.ID, "Mercy Clinic", app.OwnerActor(ids.New()), noEntry); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(domain.CoolingOff - time.Hour)
	if err := erase("Mercy Clinic"); !errors.Is(err, app.ErrNotReadyToErase) || touched() {
		t.Fatalf("inside the cooling-off: %v", err)
	}
	r.clock.Advance(2 * time.Hour)
	if err := erase("Mercy"); !errors.Is(err, app.ErrNameMismatch) || touched() {
		t.Fatalf("a wrong name: %v", err)
	}
	if err := erase(""); !errors.Is(err, app.ErrNameMismatch) || touched() {
		t.Fatalf("no name: %v", err)
	}
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	for name, c := range map[string]context.Context{"nobody": context.Background(), "staff": staff} {
		if err := r.exit.Erase(c, clinic, "Mercy Clinic", noEntry, noEntry); !errors.Is(err, app.ErrNotAllowed) || touched() {
			t.Errorf("erase as %s: %v", name, err)
		}
	}
	if err := r.exit.Erase(ctx, ids.New(), "x", noEntry, noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
	if er, _, _ := r.store.Erasure(context.Background(), clinic); er.Status != domain.ErasureCooling {
		t.Errorf("a refusal moved the erasure to %s", er.Status)
	}
}

type eraserFunc func(context.Context, ids.ID, ports.ErasureProof) error

func (f eraserFunc) EraseClinic(ctx context.Context, c ids.ID, p ports.ErasureProof) error {
	return f(ctx, c, p)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func TestErasingEmptiesEveryModuleAndTheStoreAndDestroysTheKeyLastThenLeavesATombstone(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "erasing")
	other := r.leaving(t, "bystander")
	r.exported(t, other)
	er := r.coolingOff(t, clinic)
	ctx := r.operator()

	// The key must still exist when each module is asked, and the objects when the first one is.
	var order []string
	wrap := func(name string, m *fake.Module) ports.Participant {
		return ports.Participant{Name: name, Exporter: m, Eraser: eraserFunc(func(c context.Context, id ids.ID, p ports.ErasureProof) error {
			order = append(order, name+" key:"+yesNo(r.vault.Has(id, 1))+" objects:"+yesNo(len(r.blobs.Keys()) > 0))
			return m.EraseClinic(c, id, p)
		})}
	}
	exit, err := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: r.blobs,
		Participants: []ports.Participant{wrap("intake", r.intake), wrap("records", r.notes)}, Required: []string{"intake", "records"}, Clock: r.clock})
	if err != nil {
		t.Fatal(err)
	}
	begun, finished := 0, 0
	if err := exit.Erase(ctx, clinic, "mercy clinic", func(context.Context, db.DBTX) error { begun++; return nil }, func(context.Context, db.DBTX) error { finished++; return nil }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, "|") != "intake key:yes objects:yes|records key:yes objects:yes" {
		t.Errorf("order %v", order)
	}
	if begun != 1 || finished != 1 {
		t.Errorf("entries: began %d, finished %d", begun, finished)
	}
	if len(r.intake.Data(clinic)) != 0 || len(r.notes.Data(clinic)) != 0 {
		t.Error("a module still holds the clinic's data")
	}
	if len(r.intake.Data(other)) == 0 || len(r.notes.Data(other)) == 0 {
		t.Error("another clinic's data was erased")
	}
	for _, k := range r.blobs.Keys() {
		if strings.HasPrefix(k, domain.ClinicPrefix(clinic)) {
			t.Errorf("the object %s is still stored", k)
		}
	}
	if len(r.blobs.Keys()) == 0 {
		t.Error("another clinic's bundle was deleted with it")
	}
	if r.vault.Has(clinic, 1) || !r.vault.Has(other, 1) {
		t.Error("the clinic's key must be gone and another's not")
	}
	keys, _ := r.store.Keys(context.Background(), clinic)
	for _, k := range keys {
		if k.Status != "DESTROYED" {
			t.Errorf("key %+v", k)
		}
	}
	c, _, _ := r.store.Find(context.Background(), clinic)
	if c.Status != domain.Deleted || c.Reason != "" || c.LegalName != "" || c.DisplayName != "" || c.OwnerEmail != "" || c.PublicPhone != "" || c.Slug == "" || c.Kind != domain.Real {
		t.Errorf("the tombstone is %+v", c)
	}
	done, _, _ := r.store.Erasure(context.Background(), clinic)
	if done.Status != domain.ErasureDone || strings.Join(done.StepsDone, ",") != "intake,records,storage,keys" || done.StartedBy != "platform:"+r.op.ID.String() || done.ConfirmedBy != er.ConfirmedBy {
		t.Errorf("erasure %+v", done)
	}
	if r.events("clinic.erased", clinic) != 1 {
		t.Errorf("%d clinic.erased events", r.events("clinic.erased", clinic))
	}
	for _, p := range append(r.intake.Proofs(), r.notes.Proofs()...) {
		if p.Kind != ports.EraseClinic || p.Clinic != clinic || p.Bundle != er.Bundle || p.By == "" || p.CoolingUntil.IsZero() {
			t.Errorf("proof %+v", p)
		}
	}
	// A deleted clinic cannot be erased again or reopened, and has no mode.
	if err := exit.Erase(ctx, clinic, "mercy clinic", noEntry, noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("erasing twice: %v", err)
	}
	if _, err := r.exit.Reopen(ctx, clinic, "x", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("reopening a deleted clinic: %v", err)
	}
	if _, err := domain.ModeOf(c.Status, c.Reason); !errors.Is(err, domain.ErrNoMode) {
		t.Errorf("a deleted clinic has a mode: %v", err)
	}
}

func TestAnErasureThatStopsHalfWayKeepsTheKeyAndResumesWithoutRepeatingFinishedSteps(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "resuming")
	r.coolingOff(t, clinic)
	ctx := r.operator()
	begun := 0
	begin := func(context.Context, db.DBTX) error { begun++; return nil }

	r.notes.FailErase(errors.New("the records database is down"))
	if err := r.exit.Erase(ctx, clinic, "Mercy Clinic", begin, noEntry); !errors.Is(err, app.ErrEraseIncomplete) || !strings.Contains(err.Error(), "records") {
		t.Fatalf("a module that fails: %v", err)
	}
	er, _, _ := r.store.Erasure(context.Background(), clinic)
	if er.Status != domain.ErasureErasing || strings.Join(er.StepsDone, ",") != "intake" || !r.vault.Has(clinic, 1) || len(r.blobs.Keys()) == 0 {
		t.Fatalf("after the failure: %+v, key %v, objects %d", er, r.vault.Has(clinic, 1), len(r.blobs.Keys()))
	}
	if c, _, _ := r.store.Find(context.Background(), clinic); c.Status != domain.Archived {
		t.Errorf("the clinic is %s before the erasure is done", c.Status)
	}

	r.notes.FailErase(nil)
	r.blobs.Fail("DeletePrefix", errors.New("the store is down"))
	if err := r.exit.Erase(ctx, clinic, "Mercy Clinic", begin, noEntry); !errors.Is(err, app.ErrEraseIncomplete) || !r.vault.Has(clinic, 1) {
		t.Fatalf("the store fails: %v, key %v", err, r.vault.Has(clinic, 1))
	}
	r.blobs.Fail("DeletePrefix", nil)
	r.vault.Fail(errors.New("infisical is down"))
	if err := r.exit.Erase(ctx, clinic, "Mercy Clinic", begin, noEntry); !errors.Is(err, app.ErrEraseIncomplete) {
		t.Fatalf("the secrets store fails: %v", err)
	}
	if c, _, _ := r.store.Find(context.Background(), clinic); c.Status != domain.Archived {
		t.Errorf("the clinic became %s while its key was not destroyed", c.Status)
	}
	r.vault.Fail(nil)
	r.store.Break("FinishErasure", errors.New("the database is down"))
	if err := r.exit.Erase(ctx, clinic, "Mercy Clinic", begin, noEntry); !errors.Is(err, app.ErrEraseIncomplete) {
		t.Fatalf("the last transaction fails: %v", err)
	}
	r.store.Break("FinishErasure", nil)
	if err := r.exit.Erase(ctx, clinic, "Mercy Clinic", begin, noEntry); err != nil {
		t.Fatalf("the last resume: %v", err)
	}
	if r.intake.Erases() != 1 {
		t.Errorf("intake was asked to erase %d times: a finished step must not be repeated", r.intake.Erases())
	}
	if begun != 1 {
		t.Errorf("the start was recorded %d times", begun)
	}
	if c, _, _ := r.store.Find(context.Background(), clinic); c.Status != domain.Deleted || r.vault.Has(clinic, 1) || r.events("clinic.erased", clinic) != 1 {
		t.Errorf("after resuming: %s", c.Status)
	}
}

func TestAModuleThatPanicsInsideAnErasureStopsItWithTheKeyIntact(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "panic")
	r.coolingOff(t, clinic)
	r.notes.PanicErase(true)
	if err := r.exit.Erase(r.operator(), clinic, "Mercy Clinic", noEntry, noEntry); !errors.Is(err, app.ErrEraseIncomplete) || !r.vault.Has(clinic, 1) {
		t.Errorf("a panicking module: %v", err)
	}
}

func TestNothingIsErasedWhileAModuleThatHoldsDataIsNotRegisteredOrNoStoreIsSet(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "unregistered")
	r.coolingOff(t, clinic)
	both := []ports.Participant{r.intake.Participant(), r.notes.Participant()}
	for name, e := range map[string]*app.Exit{
		"a missing module": {Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: r.blobs, Participants: both, Required: []string{"intake", "records", "payments"}, Clock: r.clock},
		"no module at all": {Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: r.blobs, Clock: r.clock},
		"no store":         {Clinics: r.store, Store: r.store, Vault: r.vault, Participants: both, Required: []string{"intake", "records"}, Clock: r.clock},
	} {
		exit, err := app.NewExit(e)
		if err != nil {
			t.Fatal(err)
		}
		err = exit.Erase(r.operator(), clinic, "Mercy Clinic", noEntry, noEntry)
		if !(errors.Is(err, app.ErrParticipantMissing) || errors.Is(err, app.ErrNoBundleStore)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	er, _, _ := r.store.Erasure(context.Background(), clinic)
	if er.Status != domain.ErasureCooling || r.intake.Erases() != 0 || r.vault.Destroyed() != 0 || !r.vault.Has(clinic, 1) {
		t.Errorf("a refused erasure touched something: %s, %d erasures, %d destroyed", er.Status, r.intake.Erases(), r.vault.Destroyed())
	}
	if _, err := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Participants: []ports.Participant{{Name: "Bad Name"}}}); err == nil {
		t.Error("a participant with a bad name and no functions was accepted")
	}
	if _, err := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Required: []string{"intake", "intake"}}); err == nil {
		t.Error("a required module listed twice was accepted")
	}
	if _, err := app.NewExit(&app.Exit{Store: r.store, Vault: r.vault}); err == nil {
		t.Error("an Exit with no clinics was accepted")
	}
}

func TestReopeningBringsAnArchivedClinicBackOnlyBeforeItsErasureBegins(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic := r.leaving(t, "reopening")
	r.archived(t, clinic)
	if _, err := r.exit.Reopen(ctx, clinic, "  ", noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a reopening with no note: %v", err)
	}
	entries := 0
	tr, err := r.exit.Reopen(ctx, clinic, "the owner changed their mind", func(context.Context, db.DBTX) error { entries++; return nil })
	if err != nil || tr.To != domain.Active || entries != 1 {
		t.Fatalf("reopen: %+v, %v", tr, err)
	}
	if _, ok, _ := r.store.Erasure(context.Background(), clinic); ok {
		t.Error("the erasure of a reopened clinic was kept")
	}
	if h := r.store.BillingHistory(); h[len(h)-1].Reason != "REOPENED" || h[len(h)-1].Note != "the owner changed their mind" {
		t.Errorf("history %+v", h[len(h)-1])
	}
	if _, err := r.exit.Reopen(ctx, clinic, "again", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("reopening a working clinic: %v", err)
	}
	// Once the erasure has begun there is no way back.
	late := r.leaving(t, "too-late")
	r.coolingOff(t, late)
	r.notes.FailErase(errors.New("down"))
	_ = r.exit.Erase(ctx, late, "Mercy Clinic", noEntry, noEntry)
	if _, err := r.exit.Reopen(ctx, late, "please", noEntry); !errors.Is(err, app.ErrErasureStarted) {
		t.Errorf("reopening an erasure that began: %v", err)
	}
	if c, _, _ := r.store.Find(context.Background(), late); c.Status != domain.Archived {
		t.Errorf("the clinic is %s", c.Status)
	}
	// A cooling-off clinic can still be reopened, and a failed entry changes nothing.
	cool := r.leaving(t, "cooling")
	r.coolingOff(t, cool)
	if _, err := r.exit.Reopen(ctx, cool, "x", func(context.Context, db.DBTX) error { return errors.New("trail down") }); err == nil {
		t.Fatal("an entry that cannot be written must stop the reopening")
	}
	if er, ok, _ := r.store.Erasure(context.Background(), cool); !ok || er.Status != domain.ErasureCooling {
		t.Error("a failed reopening dropped the erasure")
	}
	if _, err := r.exit.Reopen(ctx, cool, "ok", noEntry); err != nil {
		t.Errorf("reopening during the cooling-off: %v", err)
	}
}

func TestArchivingIsForASuspendedRealClinicWithANoteAndMakesAnErasureThatAwaitsConfirmation(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	clinic := r.leaving(t, "archiving")
	if _, err := r.exit.Archive(ctx, clinic, "closing", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("archiving a working clinic: %v", err)
	}
	r.store.SetStatus(clinic, domain.Suspended, domain.Cause)
	if _, err := r.exit.Archive(ctx, clinic, "", noEntry); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("no note: %v", err)
	}
	tr, err := r.exit.Archive(ctx, clinic, "ended for cause", noEntry)
	if err != nil || tr.To != domain.Archived || tr.Mode != domain.Sealed {
		t.Fatalf("archive: %+v, %v", tr, err)
	}
	er, ok, _ := r.store.Erasure(context.Background(), clinic)
	if !ok || er.Status != domain.ErasureAwaiting || !er.ConfirmedAt.IsZero() || r.events("clinic.archived", clinic) != 1 {
		t.Errorf("erasure %+v", er)
	}
	if _, err := r.exit.Archive(ctx, clinic, "again", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("archiving twice: %v", err)
	}
}

func TestAClinicThatIsNotRealCannotBeArchivedOrClosed(t *testing.T) {
	r := newRig(t)
	in := form("a-demo")
	in.Kind = domain.Demo
	if res, err := r.prov.CreateClinic(r.operator(), in); err != nil || !res.Done {
		t.Fatal(res, err)
	}
	r.store.SetStatus(in.ID, domain.Suspended, domain.Cause)
	if _, err := r.exit.Archive(r.operator(), in.ID, "x", noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("archiving a demo: %v", err)
	}
	r.store.SetStatus(in.ID, domain.Active, "")
	if _, err := r.exit.RequestClosure(context.Background(), in.ID, ids.New(), noEntry); !errors.Is(err, app.ErrWrongState) {
		t.Errorf("closing a demo: %v", err)
	}
}

func TestADemoResetErasesEveryModulesDataWithADemoProofAndKeepsTheClinicAndItsKey(t *testing.T) {
	r := newRig(t)
	in := form("demo-reset")
	in.Kind = domain.Demo
	if res, err := r.prov.CreateClinic(r.operator(), in); err != nil || !res.Done {
		t.Fatal(res, err)
	}
	demo := in.ID
	r.store.SetStatus(demo, domain.Active, "")
	r.intake.Hold(demo, "patients.ndjson", "synthetic")
	r.notes.Hold(demo, "notes.ndjson", "synthetic")
	_ = r.blobs.Put(context.Background(), domain.BundlePrefix(demo, ids.New())+"intake/x", strings.NewReader("old"))
	entries := 0
	if err := r.exit.ResetDemo(r.operator(), demo, func(context.Context, db.DBTX) error { entries++; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(r.intake.Data(demo)) != 0 || len(r.notes.Data(demo)) != 0 || len(r.blobs.Keys()) != 0 || entries != 1 || r.events("clinic.demo_reset", demo) != 1 {
		t.Errorf("after the reset: %v %v %v, %d entries", r.intake.Data(demo), r.notes.Data(demo), r.blobs.Keys(), entries)
	}
	if !r.vault.Has(demo, 1) || r.vault.Destroyed() != 0 {
		t.Error("a reset must keep the clinic's key")
	}
	if c, _, _ := r.store.Find(context.Background(), demo); c.Status != domain.Active {
		t.Errorf("the demo is %s", c.Status)
	}
	for _, p := range append(r.intake.Proofs(), r.notes.Proofs()...) {
		if p.Kind != ports.EraseDemo || p.Clinic != demo || p.By == "" {
			t.Errorf("proof %+v", p)
		}
	}
	// It may be done again: nothing is left and nothing breaks.
	if err := r.exit.ResetDemo(r.operator(), demo, noEntry); err != nil {
		t.Errorf("a second reset: %v", err)
	}
	// A module that fails stops the reset before it is recorded.
	r.notes.FailErase(errors.New("down"))
	before := r.events("clinic.demo_reset", demo)
	if err := r.exit.ResetDemo(r.operator(), demo, noEntry); !errors.Is(err, app.ErrEraseIncomplete) || r.events("clinic.demo_reset", demo) != before {
		t.Errorf("a failing module: %v", err)
	}
}

func TestARealClinicCanNeverBeResetAndNothingOfItIsTouched(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "real-no-reset")
	for _, s := range []domain.Status{domain.Active, domain.Suspended, domain.Archived} {
		reason := domain.Reason("")
		if s == domain.Suspended {
			reason = domain.Cause
		}
		r.store.SetStatus(clinic, s, reason)
		if err := r.exit.ResetDemo(r.operator(), clinic, noEntry); !errors.Is(err, app.ErrRealClinic) {
			t.Errorf("resetting a %s real clinic: %v", s, err)
		}
	}
	if r.intake.Erases() != 0 || r.notes.Erases() != 0 || len(r.intake.Data(clinic)) == 0 || r.events("clinic.demo_reset", clinic) != 0 {
		t.Error("a refused reset touched the clinic")
	}
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	if err := r.exit.ResetDemo(staff, clinic, noEntry); !errors.Is(err, app.ErrNotAllowed) {
		t.Errorf("reset as staff: %v", err)
	}
	if err := r.exit.ResetDemo(r.operator(), ids.New(), noEntry); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
}

func TestEveryOperatorActionOfTheExitIsForTheOperatorAlone(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "guarded-exit")
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "staff": staff} {
		if _, err := r.exit.Archive(ctx, clinic, "x", noEntry); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("Archive as %s: %v", name, err)
		}
		if _, err := r.exit.Reopen(ctx, clinic, "x", noEntry); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("Reopen as %s: %v", name, err)
		}
		if _, err := r.exit.Overview(ctx, clinic); !errors.Is(err, app.ErrNotAllowed) {
			t.Errorf("Overview as %s: %v", name, err)
		}
	}
	if c, _, _ := r.store.Find(context.Background(), clinic); c.Status != domain.Suspended {
		t.Errorf("a refused call changed the clinic to %s", c.Status)
	}
}

func TestTheClockArchivesAtNinetyDaysAndNeverForCauseOrAClinicThatPaid(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	start := r.clock.Now()
	nonpay, closed, cause, young := r.leaving(t, "nonpayer"), r.leaving(t, "closer"), r.leaving(t, "cause"), r.leaving(t, "young")
	r.store.SetStatus(nonpay, domain.Suspended, domain.Nonpayment)
	r.store.SetStatus(closed, domain.Suspended, domain.Closure)
	r.store.SetStatus(cause, domain.Suspended, domain.Cause)
	r.store.SetStatus(young, domain.Suspended, domain.Nonpayment)
	r.store.SetSuspendedAt(nonpay, start)
	r.store.SetSuspendedAt(closed, start.Add(time.Hour))
	r.store.SetSuspendedAt(cause, start)
	r.store.SetSuspendedAt(young, start.Add(24*time.Hour))

	r.clock.Advance(domain.ArchiveAfter - time.Second)
	if rep, err := r.exit.RunJobs(ctx); err != nil || rep.Archived != 0 {
		t.Fatalf("one second early: %+v, %v", rep, err)
	}
	r.clock.Advance(time.Second) // exactly 90 days after the first
	rep, err := r.exit.RunJobs(ctx)
	if err != nil || rep.Archived != 1 {
		t.Fatalf("at 90 days: %+v, %v", rep, err)
	}
	status := func(id ids.ID) domain.Status { c, _, _ := r.store.Find(ctx, id); return c.Status }
	if status(nonpay) != domain.Archived || status(closed) != domain.Suspended || status(young) != domain.Suspended {
		t.Errorf("statuses %s %s %s", status(nonpay), status(closed), status(young))
	}
	r.clock.Advance(2 * 24 * time.Hour)
	rep, _ = r.exit.RunJobs(ctx)
	if rep.Archived != 2 || status(closed) != domain.Archived || status(young) != domain.Archived {
		t.Errorf("later: %+v", rep)
	}
	if status(cause) != domain.Suspended {
		t.Error("a suspension for cause was archived by the clock")
	}
	if rep, _ := r.exit.RunJobs(ctx); rep.Archived != 0 {
		t.Errorf("a second run archived %d", rep.Archived)
	}
	if er, ok, _ := r.store.Erasure(ctx, nonpay); !ok || er.Status != domain.ErasureAwaiting || r.events("clinic.archived", nonpay) != 1 {
		t.Errorf("the archived clinic's erasure %+v", er)
	}
	if h := r.store.BillingHistory(); !slices.ContainsFunc(h, func(x fake.HistoryRow) bool {
		return x.Clinic == nonpay && x.To == domain.Archived && x.Actor == app.ClockActor
	}) {
		t.Error("the clock's archive is not in the history under the clock's name")
	}
	// A clinic that paid up is ACTIVE again and is left alone.
	paid := r.leaving(t, "paid-in-time")
	r.store.SetStatus(paid, domain.Suspended, domain.Nonpayment)
	r.store.SetSuspendedAt(paid, r.clock.Now().Add(-domain.ArchiveAfter))
	r.store.SetStatus(paid, domain.Active, "")
	if rep, _ := r.exit.RunJobs(ctx); rep.Archived != 0 || status(paid) != domain.Active {
		t.Errorf("a clinic that paid was archived")
	}
}

func TestBundlesNobodyConfirmedExpireAfterThirtyDaysAndTheirObjectsGo(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	keep, drop := r.leaving(t, "confirmed-bundle"), r.leaving(t, "unconfirmed-bundle")
	r.coolingOff(t, keep) // confirmed; the clock moved past the cooling-off
	r.clock.Advance(-domain.CoolingOff - time.Minute)
	dropped := r.exported(t, drop)
	r.clock.Advance(domain.BundleLifetime)
	rep, err := r.exit.RunJobs(ctx)
	if err != nil || rep.Expired != 1 {
		t.Fatalf("%+v, %v", rep, err)
	}
	if got, _, _ := r.store.Bundle(ctx, dropped.ID); got.Status != domain.BundleExpired {
		t.Errorf("status %s", got.Status)
	}
	for _, k := range r.blobs.Keys() {
		if strings.HasPrefix(k, dropped.Prefix) {
			t.Errorf("%s was kept", k)
		}
	}
	if len(r.blobs.Keys()) == 0 {
		t.Error("the confirmed bundle's objects were removed with the expired one's")
	}
	// A new bundle can be made after one expired.
	next, err := r.exit.PrepareExport(r.operator(), drop, noEntry)
	if err != nil || next.ID == dropped.ID {
		t.Errorf("after expiry: %+v, %v", next, err)
	}
	r.blobs.Fail("DeletePrefix", errors.New("down"))
	r.clock.Advance(domain.BundleLifetime)
	if rep, _ := r.exit.RunJobs(ctx); rep.Failures != 1 {
		t.Errorf("a store that cannot delete: %+v", rep)
	}
}

func TestTheExitOverviewSaysWhatIsMissingAndWhetherErasingIsPossible(t *testing.T) {
	r := newRig(t)
	clinic := r.leaving(t, "overview")
	v, err := r.exit.Overview(r.operator(), clinic)
	if err != nil || v.CanErase || v.Erasure != nil || len(v.Bundles) != 0 || len(v.Missing) != 0 {
		t.Fatalf("a working clinic: %+v, %v", v, err)
	}
	r.coolingOff(t, clinic)
	if v, _ := r.exit.Overview(r.operator(), clinic); !v.CanErase || v.Erasure == nil || len(v.Bundles) != 1 || v.Status != domain.Archived {
		t.Errorf("ready: %+v", v)
	}
	// An erasure whose clinic is no longer archived cannot be pressed.
	r.store.SetStatus(clinic, domain.Active, "")
	if v, _ := r.exit.Overview(r.operator(), clinic); v.CanErase {
		t.Error("CanErase for a clinic that is not archived")
	}
	r.store.SetStatus(clinic, domain.Archived, "")
	r.clock.Advance(-2 * domain.CoolingOff)
	if v, _ := r.exit.Overview(r.operator(), clinic); v.CanErase {
		t.Errorf("CanErase inside the cooling-off")
	}
	r.clock.Advance(2 * domain.CoolingOff)
	partial, _ := app.NewExit(&app.Exit{Clinics: r.store, Store: r.store, Vault: r.vault, Blobs: r.blobs, Participants: []ports.Participant{r.intake.Participant()}, Required: []string{"intake", "records", "payments"}, Clock: r.clock})
	if v, _ := partial.Overview(r.operator(), clinic); v.CanErase || strings.Join(v.Missing, ",") != "records,payments" {
		t.Errorf("with modules missing: %+v", v)
	}
	if _, err := r.exit.Overview(r.operator(), ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("an unknown clinic: %v", err)
	}
}
