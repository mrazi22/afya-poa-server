package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// exitSide is what one kind of store looks like to the exit's contract tests.
type exitSide struct {
	exit    ports.ExitStore
	console ports.Console
	op      ids.ID
	// setStatus changes a clinic behind the store's back; suspendedAt sets when it was suspended.
	setStatus   func(clinic ids.ID, st domain.Status, reason domain.Reason)
	suspendedAt func(clinic ids.ID, at time.Time)
	addKey      func(clinic ids.ID, version int)
	status      func(clinic ids.ID) domain.Status
	events      func(clinic ids.ID, typ string) int
	history     func(clinic ids.ID) []string
	clean       func(clinics ...ids.ID)
	pg          *env
}

func eachExitStore(t *testing.T, run func(t *testing.T, s exitSide)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) {
		f := fake.NewStore(func() time.Time { return bT0 })
		run(t, exitSide{exit: f, console: f, op: ids.New(), clean: func(...ids.ID) {},
			setStatus:   func(c ids.ID, st domain.Status, r domain.Reason) { f.SetStatus(c, st, r) },
			suspendedAt: func(c ids.ID, at time.Time) { f.SetSuspendedAt(c, at) },
			addKey: func(c ids.ID, v int) {
				st := "ACTIVE"
				if v > 1 {
					st = "ROTATED"
				}
				f.AddKey(c, v, st)
			},
			status: func(c ids.ID) domain.Status {
				cl, _, _ := f.Find(context.Background(), c)
				return cl.Status
			},
			events: func(c ids.ID, typ string) int {
				n := 0
				for _, ev := range f.BillingEvents() {
					if ev.Clinic == c && ev.Type == typ {
						n++
					}
				}
				return n
			},
			history: func(c ids.ID) []string {
				var out []string
				for _, h := range f.BillingHistory() {
					if h.Clinic == c {
						out = append(out, fmt.Sprintf("%s>%s %s by %s", h.From, h.To, h.Reason, h.Actor))
					}
				}
				return out
			}})
	})
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		// The clock's archive looks at every clinic there is, so two packages' tests that use it must not overlap.
		testkit.Exclusive(t, e.owner, "tenancy.exit")
		op := e.operator(t)
		w, err := outbox.NewWriter("tenancy", clock.System{})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		run(t, exitSide{exit: &postgres.Exit{Pool: e.console, Outbox: w}, console: e.consoleStore(t), op: op.ID, pg: &e,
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
			suspendedAt: func(c ids.ID, at time.Time) {
				if _, err := e.owner.Exec(ctx, `UPDATE tenancy.clinic SET suspended_at = $2 WHERE clinic_id = $1`, c, at); err != nil {
					t.Fatal(err)
				}
			},
			addKey: func(c ids.ID, v int) {
				if _, err := e.owner.Exec(ctx, `INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, $2, CASE WHEN $2 > 1 THEN 'ROTATED' ELSE 'ACTIVE' END)`, c, v); err != nil {
					t.Fatal(err)
				}
			},
			status: func(c ids.ID) domain.Status {
				var st string
				if err := e.owner.QueryRow(ctx, `SELECT status::text FROM tenancy.clinic WHERE clinic_id = $1`, c).Scan(&st); err != nil {
					t.Fatal(err)
				}
				return domain.Status(st)
			},
			events: func(c ids.ID, typ string) int {
				var n int
				if err := e.owner.QueryRow(ctx, `SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = $2`, c, typ).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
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
			}})
	})
}

func (s exitSide) newClinic(t *testing.T, name string, kind domain.Kind, st domain.Status, reason domain.Reason) domain.Clinic {
	t.Helper()
	c := clinic(t, name)
	c.Kind = kind
	s.clean(c.ID)
	if _, err := s.console.Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	s.addKey(c.ID, 1)
	s.setStatus(c.ID, st, reason)
	return c
}

func (s exitSide) manifest(c domain.Clinic, b domain.ExportBundle) domain.Manifest {
	return domain.Manifest{Version: domain.ManifestVersion, Clinic: c.ID, Bundle: b.ID, Built: bT0,
		Modules: []domain.ManifestModule{{Module: "intake", Files: []domain.ExportFile{{Name: "a", Bytes: 1, SHA256: "aa", Object: b.Prefix + "intake/a"}}}}}
}

// ready makes a READY bundle for the clinic.
func (s exitSide) ready(t *testing.T, c domain.Clinic, now time.Time) domain.ExportBundle {
	t.Helper()
	ctx := context.Background()
	b, err := s.exit.BeginBundle(ctx, ids.New(), c.ID, "platform:test", now, noEntry)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.exit.FinishModule(ctx, b.ID, "intake", []domain.ExportFile{{Name: "a", Bytes: 1, SHA256: "aa", Object: b.Prefix + "intake/a"}}, now); err != nil {
		t.Fatal(err)
	}
	b, err = s.exit.Ready(ctx, b.ID, s.manifest(c, b), now)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOnlyAWorkingRealClinicCanBeClosedAndAFailedEntryChangesNothing(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c := s.newClinic(t, "closing", domain.Real, domain.Active, "")
		if _, err := s.exit.RequestClosure(ctx, c.ID, "owner:1", bT0, func(context.Context, db.DBTX) error { return errors.New("trail down") }); err == nil {
			t.Fatal("closed with no entry")
		}
		if s.status(c.ID) != domain.Active || s.events(c.ID, domain.EventSuspended) != 0 {
			t.Error("a failed entry closed the clinic")
		}
		tr, err := s.exit.RequestClosure(ctx, c.ID, "owner:1", bT0, noEntry)
		if err != nil || tr.From != domain.Active || tr.To != domain.Suspended || tr.Reason != domain.Closure {
			t.Fatalf("close: %+v, %v", tr, err)
		}
		if s.status(c.ID) != domain.Suspended || s.events(c.ID, domain.EventSuspended) != 1 {
			t.Error("the clinic is not suspended once with its event")
		}
		if h := s.history(c.ID); len(h) != 1 || h[0] != "ACTIVE>SUSPENDED CLOSURE by owner:1" {
			t.Errorf("history %v", h)
		}
		if _, err := s.exit.RequestClosure(ctx, c.ID, "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("closing twice: %v", err)
		}
		if _, err := s.exit.RequestClosure(ctx, ids.New(), "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
		for _, st := range []domain.Status{domain.PendingSetup, domain.Archived, domain.Deleted} {
			o := s.newClinic(t, "closing-"+slug(st), domain.Real, st, "")
			if _, err := s.exit.RequestClosure(ctx, o.ID, "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
				t.Errorf("closing a %s clinic: %v", st, err)
			}
		}
		d := s.newClinic(t, "closing-demo", domain.Demo, domain.Active, "")
		if _, err := s.exit.RequestClosure(ctx, d.ID, "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("closing a demo: %v", err)
		}
	})
}

func TestArchivingAndReopeningKeepTheErasureInStepWithTheClinic(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c := s.newClinic(t, "archiving", domain.Real, domain.Suspended, domain.Cause)
		s.suspendedAt(c.ID, bT0)
		if _, err := s.exit.Archive(ctx, c.ID, "platform:op", "ended", false, bT0, func(context.Context, db.DBTX) error { return errors.New("down") }); err == nil {
			t.Fatal("archived with no entry")
		}
		if _, ok, _ := s.exit.Erasure(ctx, c.ID); ok || s.status(c.ID) != domain.Suspended || s.events(c.ID, domain.EventArchived) != 0 {
			t.Fatal("a failed entry left something behind")
		}
		tr, err := s.exit.Archive(ctx, c.ID, "platform:op", "ended", false, bT0, noEntry)
		if err != nil || tr.To != domain.Archived || tr.Mode != domain.Sealed {
			t.Fatalf("archive: %+v, %v", tr, err)
		}
		er, ok, _ := s.exit.Erasure(ctx, c.ID)
		if !ok || er.Status != domain.ErasureAwaiting || er.CreatedAt.IsZero() || !er.ConfirmedAt.IsZero() || len(er.StepsDone) != 0 {
			t.Errorf("erasure %+v", er)
		}
		if s.events(c.ID, domain.EventArchived) != 1 {
			t.Error("no clinic.archived event")
		}
		if _, err := s.exit.Archive(ctx, c.ID, "platform:op", "again", false, bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("archiving twice: %v", err)
		}
		// Reopening brings it back and drops the waiting erasure; a failed entry keeps both as they were.
		if _, err := s.exit.Reopen(ctx, c.ID, "platform:op", "back", bT0, func(context.Context, db.DBTX) error { return errors.New("down") }); err == nil {
			t.Fatal("reopened with no entry")
		}
		if _, ok, _ := s.exit.Erasure(ctx, c.ID); !ok || s.status(c.ID) != domain.Archived {
			t.Fatal("a failed entry changed the clinic or its erasure")
		}
		if tr, err := s.exit.Reopen(ctx, c.ID, "platform:op", "back", bT0, noEntry); err != nil || tr.To != domain.Active {
			t.Fatalf("reopen: %+v, %v", tr, err)
		}
		if _, ok, _ := s.exit.Erasure(ctx, c.ID); ok {
			t.Error("the erasure of a reopened clinic is kept")
		}
		if h := s.history(c.ID); h[len(h)-1] != "ARCHIVED>ACTIVE REOPENED by platform:op" {
			t.Errorf("history %v", h)
		}
		if _, err := s.exit.Reopen(ctx, c.ID, "platform:op", "again", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("reopening a working clinic: %v", err)
		}
		// A demo is never archived.
		d := s.newClinic(t, "archiving-demo", domain.Demo, domain.Suspended, domain.Cause)
		if _, err := s.exit.Archive(ctx, d.ID, "platform:op", "x", false, bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("archiving a demo: %v", err)
		}
	})
}

func TestTheClockArchivesExactlyAtNinetyDaysAndOnlyForNonpaymentOrClosure(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		make := func(name string, reason domain.Reason, at time.Time) domain.Clinic {
			c := s.newClinic(t, name, domain.Real, domain.Suspended, reason)
			s.suspendedAt(c.ID, at)
			return c
		}
		nonpay := make("nonpay", domain.Nonpayment, bT0)
		closure := make("closure", domain.Closure, bT0.Add(time.Hour))
		cause := make("cause", domain.Cause, bT0)
		incident := make("incident", domain.Incident, bT0)
		due := func(now time.Time) map[ids.ID]bool {
			list, err := s.exit.DueForArchive(ctx, now)
			if err != nil {
				t.Fatal(err)
			}
			m := map[ids.ID]bool{}
			for _, id := range list {
				m[id] = true
			}
			return m
		}
		at := bT0.Add(domain.ArchiveAfter)
		if d := due(at.Add(-time.Second)); d[nonpay.ID] || d[closure.ID] {
			t.Error("due one second early")
		}
		if d := due(at); !d[nonpay.ID] || d[closure.ID] {
			t.Errorf("due at exactly 90 days: %v", d)
		}
		d := due(at.Add(400 * 24 * time.Hour))
		if !d[nonpay.ID] || !d[closure.ID] || d[cause.ID] || d[incident.ID] {
			t.Errorf("due long after: nonpay %v closure %v cause %v incident %v", d[nonpay.ID], d[closure.ID], d[cause.ID], d[incident.ID])
		}
		// The store checks again when it archives: the clock cannot archive early, nor a suspension for cause.
		if _, err := s.exit.Archive(ctx, nonpay.ID, "system:billing-clock", "", true, at.Add(-time.Second), noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("an early automatic archive: %v", err)
		}
		if _, err := s.exit.Archive(ctx, cause.ID, "system:billing-clock", "", true, at.Add(400*24*time.Hour), noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("an automatic archive for cause: %v", err)
		}
		if tr, err := s.exit.Archive(ctx, nonpay.ID, "system:billing-clock", "", true, at, noEntry); err != nil || tr.To != domain.Archived {
			t.Errorf("the automatic archive: %+v, %v", tr, err)
		}
		if d := due(at.Add(time.Hour)); d[nonpay.ID] {
			t.Error("an archived clinic is still due")
		}
		// A clinic that paid in between is no longer suspended and is not due.
		paid := make("paid", domain.Nonpayment, bT0)
		s.setStatus(paid.ID, domain.Active, "")
		if d := due(at.Add(24 * time.Hour)); d[paid.ID] {
			t.Error("a clinic that paid is due")
		}
	})
}

func TestABundleIsBuiltPartByPartOnePerClinicAndIsReadyOnlyOnce(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c := s.newClinic(t, "bundling", domain.Real, domain.Suspended, domain.Closure)
		calls := 0
		first, err := s.exit.BeginBundle(ctx, ids.New(), c.ID, "platform:op", bT0, func(context.Context, db.DBTX) error { calls++; return nil })
		if err != nil || first.Status != domain.BundleBuilding || first.Prefix != domain.BundlePrefix(c.ID, first.ID) || first.RequestedBy != "platform:op" || calls != 1 {
			t.Fatalf("begin: %+v, %v", first, err)
		}
		// Pressing again carries on the same one and writes no second entry.
		again, err := s.exit.BeginBundle(ctx, ids.New(), c.ID, "platform:op", bT0.Add(time.Minute), func(context.Context, db.DBTX) error { calls++; return nil })
		if err != nil || again.ID != first.ID || calls != 1 {
			t.Fatalf("begin again: %+v, %v, %d entries", again, err, calls)
		}
		if bs, _ := s.exit.Bundles(ctx, c.ID); len(bs) != 1 {
			t.Errorf("%d bundles", len(bs))
		}
		file := domain.ExportFile{Name: "a", Bytes: 5, SHA256: "ab", Object: first.Prefix + "intake/a"}
		if err := s.exit.FailModule(ctx, first.ID, "records", "the database is down", bT0); err != nil {
			t.Fatal(err)
		}
		if err := s.exit.FinishModule(ctx, first.ID, "intake", []domain.ExportFile{file}, bT0); err != nil {
			t.Fatal(err)
		}
		got, ok, _ := s.exit.Bundle(ctx, first.ID)
		if !ok || len(got.Progress) != 2 || got.Progress[0].Module != "intake" || !got.Progress[0].Done || got.Progress[0].Files[0] != file ||
			got.Progress[1].Module != "records" || got.Progress[1].Done || got.Progress[1].LastError != "the database is down" || got.Progress[1].Attempts != 1 {
			t.Errorf("progress %+v", got.Progress)
		}
		if err := s.exit.FinishModule(ctx, first.ID, "records", nil, bT0); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := s.exit.Bundle(ctx, first.ID); got.Progress[1].Attempts != 2 || !got.Progress[1].Done || got.Progress[1].LastError != "" {
			t.Errorf("a retried part %+v", got.Progress[1])
		}
		m := s.manifest(c, first)
		ready, err := s.exit.Ready(ctx, first.ID, m, bT0.Add(time.Hour))
		if err != nil || ready.Status != domain.BundleReady || !ready.ReadyAt.Equal(bT0.Add(time.Hour)) || ready.ExpiresAt.Sub(ready.ReadyAt) != domain.BundleLifetime ||
			string(ready.Checksum) != string(m.Checksum()) || ready.Manifest == nil || string(ready.Manifest.Checksum()) != string(m.Checksum()) {
			t.Fatalf("ready: %+v, %v", ready, err)
		}
		if _, err := s.exit.Ready(ctx, first.ID, m, bT0); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a bundle made ready twice: %v", err)
		}
		if err := s.exit.FinishModule(ctx, first.ID, "intake", nil, bT0); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a part written to a finished bundle: %v", err)
		}
		if err := s.exit.FinishModule(ctx, ids.New(), "intake", nil, bT0); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a part written to an unknown bundle: %v", err)
		}
		if _, ok, _ := s.exit.Bundle(ctx, ids.New()); ok {
			t.Error("an unknown bundle was found")
		}
		// Once it is ready a new one can be started.
		next, err := s.exit.BeginBundle(ctx, ids.New(), c.ID, "platform:op", bT0.Add(2*time.Hour), noEntry)
		if err != nil || next.ID == first.ID {
			t.Errorf("a new bundle: %+v, %v", next, err)
		}
		// Only a clinic that has data can be exported.
		for _, st := range []domain.Status{domain.PendingSetup, domain.Deleted} {
			o := s.newClinic(t, "bundling-"+slug(st), domain.Real, st, "")
			if _, err := s.exit.BeginBundle(ctx, ids.New(), o.ID, "platform:op", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
				t.Errorf("a bundle for a %s clinic: %v", st, err)
			}
		}
		if _, err := s.exit.BeginBundle(ctx, ids.New(), ids.New(), "platform:op", bT0, noEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("a bundle for an unknown clinic: %v", err)
		}
	})
}

func TestOperatorsStartingAnExportAtOnceMakeOneBundle(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c := s.newClinic(t, "racing-bundle", domain.Real, domain.Suspended, domain.Closure)
		var wg sync.WaitGroup
		var entries atomic.Int32
		got := make([]ids.ID, 8)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b, err := s.exit.BeginBundle(ctx, ids.New(), c.ID, "platform:op", bT0, func(context.Context, db.DBTX) error { entries.Add(1); return slowEntry(ctx, nil) })
				if err != nil {
					t.Error(err)
				}
				got[i] = b.ID
			}()
		}
		wg.Wait()
		for _, id := range got {
			if id != got[0] {
				t.Fatalf("several bundles: %v", got)
			}
		}
		if bs, _ := s.exit.Bundles(ctx, c.ID); len(bs) != 1 || entries.Load() != 1 {
			t.Errorf("%d bundles, %d entries", len(bs), entries.Load())
		}
	})
}

func TestConfirmingStartsTheCoolingOffArchivesASuspendedClinicAndIsRepeatable(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c := s.newClinic(t, "confirming", domain.Real, domain.Suspended, domain.Closure)
		b := s.ready(t, c, bT0)
		calls := 0
		rec := func(context.Context, db.DBTX) error { calls++; return nil }

		if _, err := s.exit.Confirm(ctx, c.ID, b.ID, "owner:1", bT0, func(context.Context, db.DBTX) error { return errors.New("down") }); err == nil {
			t.Fatal("confirmed with no entry")
		}
		if _, ok, _ := s.exit.Erasure(ctx, c.ID); ok || s.status(c.ID) != domain.Suspended {
			t.Fatal("a failed entry left something behind")
		}
		er, err := s.exit.Confirm(ctx, c.ID, b.ID, "owner:1", bT0.Add(time.Hour), rec)
		if err != nil || er.Status != domain.ErasureCooling || er.Bundle != b.ID || er.ConfirmedBy != "owner:1" || !er.ConfirmedAt.Equal(bT0.Add(time.Hour)) || !er.CoolingUntil.Equal(bT0.Add(time.Hour+domain.CoolingOff)) || calls != 1 {
			t.Fatalf("confirm: %+v, %v", er, err)
		}
		if s.status(c.ID) != domain.Archived || s.events(c.ID, domain.EventArchived) != 1 {
			t.Error("a confirmed export archives the clinic with its event")
		}
		if h := s.history(c.ID); h[len(h)-1] != "SUSPENDED>ARCHIVED ARCHIVED by owner:1" {
			t.Errorf("history %v", h)
		}
		if got, _, _ := s.exit.Bundle(ctx, b.ID); got.ConfirmedBy != "owner:1" || !got.ConfirmedAt.Equal(bT0.Add(time.Hour)) {
			t.Errorf("the bundle %+v", got)
		}
		again, err := s.exit.Confirm(ctx, c.ID, b.ID, "owner:2", bT0.Add(5*time.Hour), rec)
		if err != nil || !again.CoolingUntil.Equal(er.CoolingUntil) || again.ConfirmedBy != "owner:1" || calls != 1 || s.events(c.ID, domain.EventArchived) != 1 {
			t.Errorf("confirming twice: %+v, %v, %d entries", again, err, calls)
		}
		other := s.ready(t, c, bT0.Add(2*time.Hour))
		if _, err := s.exit.Confirm(ctx, c.ID, other.ID, "owner:1", bT0.Add(3*time.Hour), rec); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a second bundle: %v", err)
		}
		if _, err := s.exit.Confirm(ctx, c.ID, ids.New(), "owner:1", bT0, rec); !errors.Is(err, ports.ErrNoBundle) {
			t.Errorf("an unknown bundle: %v", err)
		}
		// Another clinic's bundle is not found for this clinic.
		o := s.newClinic(t, "confirming-other", domain.Real, domain.Suspended, domain.Closure)
		if _, err := s.exit.Confirm(ctx, o.ID, b.ID, "owner:1", bT0, rec); !errors.Is(err, ports.ErrNoBundle) {
			t.Errorf("another clinic's bundle: %v", err)
		}
	})
}

func TestAnExportCannotBeConfirmedBuildingExpiredOrForAWorkingClinic(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		working := s.newClinic(t, "confirm-working", domain.Real, domain.Active, "")
		wb := s.ready(t, working, bT0)
		if _, err := s.exit.Confirm(ctx, working.ID, wb.ID, "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a working clinic: %v", err)
		}
		building := s.newClinic(t, "confirm-building", domain.Real, domain.Suspended, domain.Closure)
		bb, _ := s.exit.BeginBundle(ctx, ids.New(), building.ID, "platform:op", bT0, noEntry)
		if _, err := s.exit.Confirm(ctx, building.ID, bb.ID, "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a bundle still building: %v", err)
		}
		late := s.newClinic(t, "confirm-late", domain.Real, domain.Suspended, domain.Closure)
		lb := s.ready(t, late, bT0)
		if _, err := s.exit.Confirm(ctx, late.ID, lb.ID, "owner:1", lb.ExpiresAt, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a bundle at the moment it expires: %v", err)
		}
		if _, err := s.exit.Confirm(ctx, late.ID, lb.ID, "owner:1", lb.ExpiresAt.Add(-time.Second), noEntry); err != nil {
			t.Errorf("a bundle one second before it expires: %v", err)
		}
		demo := s.newClinic(t, "confirm-demo", domain.Demo, domain.Suspended, domain.Closure)
		db, err := s.exit.BeginBundle(ctx, ids.New(), demo.ID, "platform:op", bT0, noEntry)
		if err == nil {
			_ = s.exit.FinishModule(ctx, db.ID, "intake", nil, bT0)
			if db, err = s.exit.Ready(ctx, db.ID, s.manifest(demo, db), bT0); err == nil {
				if _, err := s.exit.Confirm(ctx, demo.ID, db.ID, "owner:1", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
					t.Errorf("a demo clinic: %v", err)
				}
			}
		}
	})
}

func TestOnlyReadyBundlesNobodyConfirmedExpireAndTheyAreReturned(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		stale := s.newClinic(t, "expiring", domain.Real, domain.Suspended, domain.Closure)
		sb := s.ready(t, stale, bT0)
		kept := s.newClinic(t, "expiring-confirmed", domain.Real, domain.Suspended, domain.Closure)
		kb := s.ready(t, kept, bT0)
		if _, err := s.exit.Confirm(ctx, kept.ID, kb.ID, "owner:1", bT0.Add(time.Hour), noEntry); err != nil {
			t.Fatal(err)
		}
		fresh := s.newClinic(t, "expiring-fresh", domain.Real, domain.Suspended, domain.Closure)
		fb := s.ready(t, fresh, bT0.Add(48*time.Hour))
		building := s.newClinic(t, "expiring-building", domain.Real, domain.Suspended, domain.Closure)
		bb, _ := s.exit.BeginBundle(ctx, ids.New(), building.ID, "platform:op", bT0, noEntry)

		if got, err := s.exit.ExpireBundles(ctx, sb.ExpiresAt.Add(-time.Second)); err != nil || contains(got, sb.ID) {
			t.Fatalf("one second early: %v, %v", got, err)
		}
		if got, err := s.exit.ExpireBundles(ctx, sb.ExpiresAt); err != nil || !contains(got, sb.ID) {
			t.Fatalf("at the moment it expires: %v, %v", got, err)
		}
		if _, err := s.exit.BeginBundle(ctx, ids.New(), stale.ID, "platform:op", sb.ExpiresAt, noEntry); err != nil {
			t.Fatal(err)
		}
		got, err := s.exit.ExpireBundles(ctx, sb.ExpiresAt.Add(time.Hour))
		if err != nil || contains(got, sb.ID) || contains(got, kb.ID) || contains(got, fb.ID) || contains(got, bb.ID) {
			t.Fatalf("expired %v, %v", got, err)
		}
		if x, _, _ := s.exit.Bundle(ctx, sb.ID); x.Status != domain.BundleExpired || x.Prefix != sb.Prefix {
			t.Errorf("the expired bundle %+v", x)
		}
		if x, _, _ := s.exit.Bundle(ctx, kb.ID); x.Status != domain.BundleReady {
			t.Errorf("a confirmed bundle is %s", x.Status)
		}
		// After it expired the clinic can start another.
		if n, err := s.exit.BeginBundle(ctx, ids.New(), stale.ID, "platform:op", sb.ExpiresAt.Add(time.Hour), noEntry); err != nil || n.ID == sb.ID {
			t.Errorf("a new bundle: %+v, %v", n, err)
		}
	})
}

// slug makes a status usable in a clinic's address.
func slug(st domain.Status) string { return strings.ToLower(strings.ReplaceAll(string(st), "_", "-")) }

func contains(bs []domain.ExportBundle, id ids.ID) bool {
	for _, b := range bs {
		if b.ID == id {
			return true
		}
	}
	return false
}

// coolingOff makes a REAL clinic whose owner confirmed an export at bT0.
func (s exitSide) coolingOff(t *testing.T, name string) (domain.Clinic, domain.Erasure) {
	t.Helper()
	c := s.newClinic(t, name, domain.Real, domain.Suspended, domain.Closure)
	b := s.ready(t, c, bT0)
	er, err := s.exit.Confirm(context.Background(), c.ID, b.ID, "owner:1", bT0, noEntry)
	if err != nil {
		t.Fatal(err)
	}
	return c, er
}

func TestAnErasureBeginsOnlyAfterTheCoolingOffAndResumesWhereItStopped(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c, er := s.coolingOff(t, "erasing")
		if _, err := s.exit.BeginErasure(ctx, c.ID, "platform:op", er.CoolingUntil.Add(-time.Second), noEntry); !errors.Is(err, domain.ErrNotReadyToErase) {
			t.Fatalf("inside the cooling-off: %v", err)
		}
		if _, err := s.exit.BeginErasure(ctx, c.ID, "platform:op", er.CoolingUntil, func(context.Context, db.DBTX) error { return errors.New("down") }); err == nil {
			t.Fatal("began with no entry")
		}
		if e, _, _ := s.exit.Erasure(ctx, c.ID); e.Status != domain.ErasureCooling {
			t.Fatalf("a failed entry started the erasure: %s", e.Status)
		}
		calls := 0
		rec := func(context.Context, db.DBTX) error { calls++; return nil }
		begun, err := s.exit.BeginErasure(ctx, c.ID, "platform:op", er.CoolingUntil, rec)
		if err != nil || begun.Status != domain.ErasureErasing || begun.StartedBy != "platform:op" || !begun.StartedAt.Equal(er.CoolingUntil) || calls != 1 {
			t.Fatalf("begin: %+v, %v", begun, err)
		}
		if err := s.exit.FinishStep(ctx, c.ID, "intake"); err != nil {
			t.Fatal(err)
		}
		if err := s.exit.FinishStep(ctx, c.ID, "intake"); err != nil {
			t.Fatal(err)
		}
		if err := s.exit.FinishStep(ctx, c.ID, "records"); err != nil {
			t.Fatal(err)
		}
		// Pressing again later resumes: no second entry, the steps are kept, the start time is not moved.
		resumed, err := s.exit.BeginErasure(ctx, c.ID, "platform:other", er.CoolingUntil.Add(time.Hour), rec)
		if err != nil || resumed.StartedBy != "platform:op" || !resumed.StartedAt.Equal(er.CoolingUntil) || len(resumed.StepsDone) != 2 || resumed.StepsDone[0] != "intake" || resumed.StepsDone[1] != "records" || calls != 1 {
			t.Errorf("resume: %+v, %v, %d entries", resumed, err, calls)
		}
		if err := s.exit.FinishStep(ctx, ids.New(), "intake"); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a step for a clinic that is not erasing: %v", err)
		}
		cc, _ := s.coolingOff(t, "erasing-step-early")
		if err := s.exit.FinishStep(ctx, cc.ID, "intake"); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a step recorded before the erasure began: %v", err)
		}
		if e, _, _ := s.exit.Erasure(ctx, cc.ID); len(e.StepsDone) != 0 {
			t.Errorf("steps %v", e.StepsDone)
		}
		// An erasure whose clinic is no longer archived cannot begin.
		s.setStatus(cc.ID, domain.Active, "")
		if _, err := s.exit.BeginErasure(ctx, cc.ID, "platform:op", er.CoolingUntil.Add(1000*time.Hour), noEntry); !errors.Is(err, domain.ErrNotReadyToErase) {
			t.Errorf("a clinic that is not archived: %v", err)
		}
		// It cannot be reopened any more.
		if _, err := s.exit.Reopen(ctx, c.ID, "platform:op", "no", er.CoolingUntil, noEntry); !errors.Is(err, domain.ErrErasureStarted) {
			t.Errorf("reopening an erasure under way: %v", err)
		}
		if s.status(c.ID) != domain.Archived {
			t.Error("the clinic changed")
		}
		// A clinic that is not archived, or that nobody confirmed, cannot be erased.
		w := s.newClinic(t, "erasing-working", domain.Real, domain.Active, "")
		if _, err := s.exit.BeginErasure(ctx, w.ID, "platform:op", bT0.Add(1000*24*time.Hour), noEntry); !errors.Is(err, domain.ErrNotReadyToErase) {
			t.Errorf("a working clinic: %v", err)
		}
		a := s.newClinic(t, "erasing-unconfirmed", domain.Real, domain.Suspended, domain.Cause)
		s.suspendedAt(a.ID, bT0)
		if _, err := s.exit.Archive(ctx, a.ID, "platform:op", "ended", false, bT0, noEntry); err != nil {
			t.Fatal(err)
		}
		if _, err := s.exit.BeginErasure(ctx, a.ID, "platform:op", bT0.Add(1000*24*time.Hour), noEntry); !errors.Is(err, domain.ErrNotReadyToErase) {
			t.Errorf("an erasure nobody confirmed: %v", err)
		}
	})
}

func TestFinishingAnErasureDestroysTheKeysBlanksTheClinicAndKeepsTheTombstone(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		c, er := s.coolingOff(t, "tombstone")
		s.addKey(c.ID, 2)
		now := er.CoolingUntil.Add(time.Hour)
		if err := s.exit.FinishErasure(ctx, c.ID, "platform:op", now, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Fatalf("finishing an erasure that has not begun: %v", err)
		}
		if _, err := s.exit.BeginErasure(ctx, c.ID, "platform:op", now, noEntry); err != nil {
			t.Fatal(err)
		}
		_ = s.exit.FinishStep(ctx, c.ID, "intake")
		if err := s.exit.FinishErasure(ctx, c.ID, "platform:op", now, func(context.Context, db.DBTX) error { return errors.New("down") }); err == nil {
			t.Fatal("finished with no entry")
		}
		if s.status(c.ID) != domain.Archived {
			t.Fatal("a failed entry deleted the clinic")
		}
		if keys, _ := s.exit.Keys(ctx, c.ID); len(keys) != 2 || keys[0].Status == "DESTROYED" || keys[1].Status == "DESTROYED" {
			t.Fatalf("a failed entry destroyed keys: %+v", keys)
		}
		calls := 0
		rec := func(context.Context, db.DBTX) error { calls++; return nil }
		if err := s.exit.FinishErasure(ctx, c.ID, "platform:op", now, rec); err != nil {
			t.Fatal(err)
		}
		if s.status(c.ID) != domain.Deleted || calls != 1 || s.events(c.ID, domain.EventErased) != 1 {
			t.Errorf("status %s, %d entries, %d events", s.status(c.ID), calls, s.events(c.ID, domain.EventErased))
		}
		keys, _ := s.exit.Keys(ctx, c.ID)
		for _, k := range keys {
			if k.Status != "DESTROYED" {
				t.Errorf("key %+v", k)
			}
		}
		e, _, _ := s.exit.Erasure(ctx, c.ID)
		if e.Status != domain.ErasureDone || !e.FinishedAt.Equal(now) || len(e.StepsDone) != 2 || e.StepsDone[1] != "keys" {
			t.Errorf("erasure %+v", e)
		}
		if h := s.history(c.ID); h[len(h)-1] != "ARCHIVED>DELETED ERASED by platform:op" {
			t.Errorf("history %v", h)
		}
		// Done is done: asking again changes nothing and writes no second entry.
		if err := s.exit.FinishErasure(ctx, c.ID, "platform:op", now.Add(time.Hour), rec); err != nil || calls != 1 || s.events(c.ID, domain.EventErased) != 1 {
			t.Errorf("finishing twice: %v, %d entries", err, calls)
		}
		if _, err := s.exit.BeginErasure(ctx, c.ID, "platform:op", now, noEntry); !errors.Is(err, domain.ErrNotReadyToErase) {
			t.Errorf("erasing a deleted clinic: %v", err)
		}
		if _, err := s.exit.Reopen(ctx, c.ID, "platform:op", "no", now, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("reopening a deleted clinic: %v", err)
		}
	})
}

func TestTheTombstoneKeepsTheSlugAndLosesEveryNameAndContactInTheDatabase(t *testing.T) {
	e := newEnv(t)
	testkit.Exclusive(t, e.owner, "tenancy.exit")
	op := e.operator(t)
	w, err := outbox.NewWriter("tenancy", clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	x := &postgres.Exit{Pool: e.console, Outbox: w}
	s := exitSide{exit: x, console: e.consoleStore(t), op: op.ID, pg: &e, clean: func(c ...ids.ID) { e.clean(t, c...) },
		setStatus: func(c ids.ID, st domain.Status, r domain.Reason) {
			var reason any
			if r != "" {
				reason = string(r)
			}
			if _, err := e.owner.Exec(context.Background(), `UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = $3 WHERE clinic_id = $1`, c, string(st), reason); err != nil {
				t.Fatal(err)
			}
		},
		addKey: func(c ids.ID, v int) {
			if _, err := e.owner.Exec(context.Background(), `INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, $2, CASE WHEN $2 > 1 THEN 'ROTATED' ELSE 'ACTIVE' END)`, c, v); err != nil {
				t.Fatal(err)
			}
		},
		suspendedAt: func(ids.ID, time.Time) {}}
	ctx := context.Background()
	c, er := s.coolingOff(t, "blanked")
	now := er.CoolingUntil.Add(time.Minute)
	if _, err := e.owner.Exec(ctx, `UPDATE tenancy.clinic SET contact_email = 'a@b.co', public_phone = '+254700000001', tax_pin = 'P051234567Z' WHERE clinic_id = $1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.BeginErasure(ctx, c.ID, "platform:op", now, noEntry); err != nil {
		t.Fatal(err)
	}
	if err := x.FinishErasure(ctx, c.ID, "platform:op", now, noEntry); err != nil {
		t.Fatal(err)
	}
	var slug, legal, display string
	var phone, contact, owner, pin *string
	var deleted *time.Time
	var status string
	if err := e.owner.QueryRow(ctx, `SELECT slug, status::text, legal_name, display_name, public_phone, contact_email, owner_email, tax_pin, deleted_at FROM tenancy.clinic WHERE clinic_id = $1`, c.ID).
		Scan(&slug, &status, &legal, &display, &phone, &contact, &owner, &pin, &deleted); err != nil {
		t.Fatal(err)
	}
	if slug != c.Slug.String() || status != "DELETED" || legal != "" || display != "" || phone != nil || contact != nil || owner != nil || pin != nil || deleted == nil || !deleted.Equal(now) {
		t.Errorf("tombstone: %q %s %q %q %v %v %v %v %v", slug, status, legal, display, phone, contact, owner, pin, deleted)
	}
}

func TestADemoResetIsRecordedOnlyForADemoClinic(t *testing.T) {
	eachExitStore(t, func(t *testing.T, s exitSide) {
		ctx := context.Background()
		demo := s.newClinic(t, "reset-demo", domain.Demo, domain.Active, "")
		calls := 0
		if err := s.exit.MarkReset(ctx, demo.ID, "platform:op", bT0, func(context.Context, db.DBTX) error { return errors.New("down") }); err == nil {
			t.Fatal("recorded with no entry")
		}
		if s.events(demo.ID, domain.EventDemoReset) != 0 {
			t.Fatal("a failed entry left an event")
		}
		if err := s.exit.MarkReset(ctx, demo.ID, "platform:op", bT0, func(context.Context, db.DBTX) error { calls++; return nil }); err != nil || calls != 1 || s.events(demo.ID, domain.EventDemoReset) != 1 {
			t.Errorf("reset: %v, %d entries, %d events", err, calls, s.events(demo.ID, domain.EventDemoReset))
		}
		if err := s.exit.MarkReset(ctx, demo.ID, "platform:op", bT0, noEntry); err != nil || s.events(demo.ID, domain.EventDemoReset) != 2 {
			t.Errorf("a second reset: %v", err)
		}
		for _, st := range []domain.Status{domain.Active, domain.Suspended, domain.Archived} {
			reason := domain.Reason("")
			if st == domain.Suspended {
				reason = domain.Cause
			}
			r := s.newClinic(t, "reset-real-"+slug(st), domain.Real, st, reason)
			if err := s.exit.MarkReset(ctx, r.ID, "platform:op", bT0, noEntry); !errors.Is(err, domain.ErrRealClinic) {
				t.Errorf("a %s real clinic: %v", st, err)
			}
			if s.events(r.ID, domain.EventDemoReset) != 0 {
				t.Errorf("a refused reset of a %s real clinic raised an event", st)
			}
		}
		if err := s.exit.MarkReset(ctx, ids.New(), "platform:op", bT0, noEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
		gone := s.newClinic(t, "reset-gone", domain.Demo, domain.Deleted, "")
		if err := s.exit.MarkReset(ctx, gone.ID, "platform:op", bT0, noEntry); !errors.Is(err, ports.ErrCannotChange) {
			t.Errorf("a deleted demo: %v", err)
		}
	})
}

func TestTheDatabaseItselfRefusesWhatTheUseCasesNeverDo(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := clinic(t, "rules")
	e.clean(t, c.ID)
	if _, err := e.consoleStore(t).Create(ctx, c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	b := ids.New()
	insert := `INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES ($1, $2, 'BUILDING', 'p/', 'x', now())`
	if _, err := e.owner.Exec(ctx, insert, b, c.ID); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"a second building bundle":                 `INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES (gen_random_uuid(), '` + c.ID.String() + `', 'BUILDING', 'q/', 'x', now())`,
		"a ready bundle with no manifest":          `UPDATE tenancy.export_bundle SET status = 'READY' WHERE bundle_id = '` + b.String() + `'`,
		"half a confirmation":                      `UPDATE tenancy.export_bundle SET confirmed_by = 'x' WHERE bundle_id = '` + b.String() + `'`,
		"a confirmed bundle that is only building": `UPDATE tenancy.export_bundle SET confirmed_by = 'x', confirmed_at = now() WHERE bundle_id = '` + b.String() + `'`,
		"an erasure cooling with no confirmation":  `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ('` + c.ID.String() + `', 'COOLING_OFF', now())`,
		"an erasure erasing with no start":         `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ('` + c.ID.String() + `', 'ERASING', now())`,
		"an erasure done with no end":              `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ('` + c.ID.String() + `', 'DONE', now())`,
	}
	for name, sql := range bad {
		if _, err := e.owner.Exec(ctx, sql); err == nil {
			t.Errorf("the database accepted %s", name)
		}
	}
	// The console's role can read and write the exit's tables but never delete a bundle or a part.
	if _, err := e.console.Exec(ctx, `DELETE FROM tenancy.export_bundle WHERE bundle_id = $1`, b); err == nil {
		t.Error("the console's role deleted a bundle")
	}
	if _, err := e.console.Exec(ctx, `DELETE FROM tenancy.export_part WHERE bundle_id = $1`, b); err == nil {
		t.Error("the console's role deleted a part")
	}
}
