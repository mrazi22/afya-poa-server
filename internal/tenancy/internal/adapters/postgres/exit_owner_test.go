package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ownerEnv is the owner's side of the exit on the API's own database role: a store that runs every call in the
// clinic's transaction, and two clinics so that what one may not do to the other is shown.
type ownerEnv struct {
	e    env
	x    *postgres.Exit
	mine domain.Clinic
	not  domain.Clinic
}

func newOwnerEnv(t *testing.T) *ownerEnv {
	t.Helper()
	e := newEnv(t)
	w, err := outbox.NewWriter("tenancy", clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	o := &ownerEnv{e: e, x: &postgres.Exit{Pool: e.app, Outbox: w, Scoped: true}, mine: clinic(t, "owner-mine"), not: clinic(t, "owner-not")}
	e.clean(t, o.mine.ID, o.not.ID)
	ctx := context.Background()
	for _, c := range []domain.Clinic{o.mine, o.not} {
		if _, err := e.consoleStore(t).Create(ctx, c, "platform:test"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.owner.Exec(ctx, `INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, 1, 'ACTIVE')`, c.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.owner.Exec(ctx, `UPDATE tenancy.clinic SET status = 'ACTIVE' WHERE clinic_id = $1`, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	return o
}

func (o *ownerEnv) as(c domain.Clinic) context.Context {
	return tenant.With(context.Background(), c.ID)
}

func (o *ownerEnv) status(t *testing.T, c domain.Clinic) string {
	t.Helper()
	var s string
	if err := o.e.owner.QueryRow(context.Background(), `SELECT status::text FROM tenancy.clinic WHERE clinic_id = $1`, c.ID).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

var owner1 = "owner:" + ids.New().String()

func TestTheOwnersWholeWayOutRunsOnTheAPIsRoleForTheirOwnClinicOnly(t *testing.T) {
	o := newOwnerEnv(t)
	ctx := o.as(o.mine)

	// The store is scoped: without a clinic in the context it does nothing.
	if _, err := o.x.RequestClosure(context.Background(), o.mine.ID, owner1, bT0, noEntry); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("closing with no clinic in the context: %v", err)
	}
	// The row of another clinic is not visible, so it is not there to close.
	if _, err := o.x.RequestClosure(ctx, o.not.ID, owner1, bT0, noEntry); !errors.Is(err, ports.ErrNoClinic) {
		t.Fatalf("closing another clinic: %v", err)
	}
	if o.status(t, o.not) != "ACTIVE" {
		t.Fatal("another clinic was closed")
	}

	tr, err := o.x.RequestClosure(ctx, o.mine.ID, owner1, bT0, noEntry)
	if err != nil || tr.To != domain.Suspended || tr.Reason != domain.Closure {
		t.Fatalf("closing: %+v, %v", tr, err)
	}
	b, err := o.x.BeginBundle(ctx, ids.New(), o.mine.ID, owner1, bT0, noEntry)
	if err != nil || b.Status != domain.BundleBuilding {
		t.Fatalf("begin: %+v, %v", b, err)
	}
	if err := o.x.FailModule(ctx, b.ID, "intake", "this module did not write its part", bT0); err != nil {
		t.Fatal(err)
	}
	file := domain.ExportFile{Name: "a", Bytes: 1, SHA256: "aa", Object: b.Prefix + "intake/a"}
	if err := o.x.FinishModule(ctx, b.ID, "intake", []domain.ExportFile{file}, bT0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	m := domain.Manifest{Version: domain.ManifestVersion, Clinic: o.mine.ID, Bundle: b.ID, Built: bT0, Modules: []domain.ManifestModule{{Module: "intake", Files: []domain.ExportFile{file}}}}
	ready, err := o.x.Ready(ctx, b.ID, m, bT0.Add(time.Minute))
	if err != nil || ready.Status != domain.BundleReady {
		t.Fatalf("ready: %+v, %v", ready, err)
	}
	got, ok, err := o.x.Bundle(ctx, b.ID)
	if err != nil || !ok || len(got.Progress) != 1 || !got.Progress[0].Done || len(got.Progress[0].Files) != 1 || got.Prefix != b.Prefix {
		t.Fatalf("read back: %+v, %v, %v", got, ok, err)
	}
	if list, err := o.x.Bundles(ctx, o.mine.ID); err != nil || len(list) != 1 {
		t.Fatalf("list: %v, %v", list, err)
	}
	if keys, err := o.x.Keys(ctx, o.mine.ID); err != nil || len(keys) != 1 || keys[0].Status != "ACTIVE" {
		t.Fatalf("keys: %v, %v", keys, err)
	}
	// Another clinic's bundle is not there to read from here.
	if _, ok, _ := o.x.Bundle(o.as(o.not), b.ID); ok {
		t.Error("another clinic read this clinic's bundle")
	}
	if list, _ := o.x.Bundles(o.as(o.not), o.mine.ID); len(list) != 0 {
		t.Error("another clinic listed this clinic's bundles")
	}

	er, err := o.x.Confirm(ctx, o.mine.ID, b.ID, owner1, bT0.Add(time.Hour), noEntry)
	if err != nil || er.Status != domain.ErasureCooling || !er.CoolingUntil.Equal(bT0.Add(time.Hour).Add(domain.CoolingOff)) {
		t.Fatalf("confirm: %+v, %v", er, err)
	}
	if o.status(t, o.mine) != "ARCHIVED" {
		t.Errorf("the clinic is %s", o.status(t, o.mine))
	}
	if got, ok, err := o.x.Erasure(ctx, o.mine.ID); err != nil || !ok || got.Status != domain.ErasureCooling {
		t.Errorf("erasure: %+v, %v, %v", got, ok, err)
	}
	// The same confirmation again changes nothing.
	if again, err := o.x.Confirm(ctx, o.mine.ID, b.ID, owner1, bT0.Add(2*time.Hour), noEntry); err != nil || !again.CoolingUntil.Equal(er.CoolingUntil) {
		t.Errorf("confirming again: %+v, %v", again, err)
	}
}

// The API's role may do the owner's steps and the database refuses anything else it is asked, even with the
// clinic's own context: the trigger and the column grants are what stand between a bug in the API and a clinic's
// status, history or erasure.
func TestTheAPIsRoleCannotDoWhatOnlyTheConsoleMayEvenForItsOwnClinic(t *testing.T) {
	o := newOwnerEnv(t)
	ctx := context.Background()
	exec := func(c domain.Clinic, sql string, args ...any) error {
		return tenant.InTx(o.as(c), o.e.app, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		})
	}
	denied := func(t *testing.T, name string, err error) {
		t.Helper()
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "42501" {
			t.Errorf("%s: %v, want permission denied (42501)", name, err)
		}
	}
	id := o.mine.ID

	// The clinic's status: only the two moves, and only for a REAL clinic.
	denied(t, "ACTIVE to DELETED", exec(o.mine, `UPDATE tenancy.clinic SET status = 'DELETED' WHERE clinic_id = $1`, id))
	denied(t, "ACTIVE to ARCHIVED", exec(o.mine, `UPDATE tenancy.clinic SET status = 'ARCHIVED' WHERE clinic_id = $1`, id))
	denied(t, "ACTIVE to SUSPENDED for cause", exec(o.mine, `UPDATE tenancy.clinic SET status = 'SUSPENDED', status_reason = 'CAUSE' WHERE clinic_id = $1`, id))
	denied(t, "ACTIVE to SUSPENDED for no reason", exec(o.mine, `UPDATE tenancy.clinic SET status = 'SUSPENDED' WHERE clinic_id = $1`, id))
	denied(t, "other columns of the clinic", exec(o.mine, `UPDATE tenancy.clinic SET display_name = 'Mine Now' WHERE clinic_id = $1`, id))
	denied(t, "the clinic's kind", exec(o.mine, `UPDATE tenancy.clinic SET kind = 'DEMO' WHERE clinic_id = $1`, id))
	if o.status(t, o.mine) != "ACTIVE" {
		t.Fatalf("a refused change went through: %s", o.status(t, o.mine))
	}
	if _, err := o.e.owner.Exec(ctx, `UPDATE tenancy.clinic SET kind = 'DEMO' WHERE clinic_id = $1`, o.not.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := o.e.owner.Exec(ctx, `UPDATE tenancy.clinic SET status = 'SUSPENDED', status_reason = 'CLOSURE' WHERE clinic_id = $1`, o.not.ID); err != nil {
		t.Fatal(err)
	}
	denied(t, "closing a DEMO clinic", exec(o.not, `UPDATE tenancy.clinic SET status = 'ARCHIVED' WHERE clinic_id = $1`, o.not.ID))
	// Another clinic's row is not visible: the update finds nothing.
	if err := exec(o.mine, `UPDATE tenancy.clinic SET status = 'SUSPENDED', status_reason = 'CLOSURE' WHERE clinic_id = $1`, o.not.ID); err != nil {
		t.Errorf("another clinic's row: %v", err)
	}
	if o.status(t, o.not) != "SUSPENDED" {
		t.Errorf("the other clinic is %s", o.status(t, o.not))
	}

	// The history: the two moves as the owner, nothing else.
	denied(t, "history of a reinstatement", exec(o.mine, `INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor) VALUES ($1, 'SUSPENDED', 'ACTIVE', 'REINSTATED', 'owner:x')`, id))
	denied(t, "history of a closure as the platform", exec(o.mine, `INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor) VALUES ($1, 'ACTIVE', 'SUSPENDED', 'CLOSURE', 'platform:op')`, id))
	denied(t, "history of another clinic", exec(o.mine, `INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor) VALUES ($1, 'ACTIVE', 'SUSPENDED', 'CLOSURE', 'owner:x')`, o.not.ID))

	// The events: the two that go with those moves, about its own clinic.
	ev := `INSERT INTO tenancy.outbox (id, clinic_id, type, payload, occurred_at, next_attempt_at) VALUES (gen_random_uuid(), $1, $2, '{}', now(), now())`
	denied(t, "an event of another kind", exec(o.mine, ev, id, "clinic.activated"))
	denied(t, "an event about another clinic", exec(o.mine, ev, o.not.ID, "clinic.suspended"))
	if err := exec(o.mine, ev, id, "clinic.suspended"); err != nil {
		t.Errorf("its own clinic's suspension: %v", err)
	}

	// The erasure: created waiting, confirmed with the full cooling-off, and never started or finished by the API.
	denied(t, "an erasure that is already cooling off", exec(o.mine, `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ($1, 'COOLING_OFF', now())`, id))
	denied(t, "starting an erasure", exec(o.mine, `UPDATE tenancy.erasure SET started_by = 'owner:x', started_at = now() WHERE clinic_id = $1`, id))
	denied(t, "deleting an erasure", exec(o.mine, `DELETE FROM tenancy.erasure WHERE clinic_id = $1`, id))
	denied(t, "deleting a status", exec(o.mine, `DELETE FROM tenancy.status_history WHERE clinic_id = $1`, id))
	denied(t, "deleting a bundle", exec(o.mine, `DELETE FROM tenancy.export_bundle WHERE clinic_id = $1`, id))
	denied(t, "keys", exec(o.mine, `UPDATE tenancy.clinic_key SET status = 'DESTROYED' WHERE clinic_id = $1`, id))
	if err := exec(o.mine, `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ($1, 'AWAITING_CONFIRMATION', now())`, id); err != nil {
		t.Fatalf("creating a waiting erasure: %v", err)
	}
	b := ids.New()
	if err := exec(o.mine, `INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES ($1, $2, 'BUILDING', 'p/', 'owner:x', now())`, b, id); err != nil {
		t.Fatalf("a bundle: %v", err)
	}
	denied(t, "a bundle as someone else", exec(o.mine, `INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES ($1, $2, 'BUILDING', 'p/', 'platform:op', now())`, ids.New(), id))
	denied(t, "a bundle for another clinic", exec(o.mine, `INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES ($1, $2, 'BUILDING', 'p/', 'owner:x', now())`, ids.New(), o.not.ID))
	denied(t, "confirming a bundle that is not ready", exec(o.mine, `UPDATE tenancy.export_bundle SET confirmed_by = 'owner:x', confirmed_at = now() WHERE bundle_id = $1`, b))
	denied(t, "expiring a bundle", exec(o.mine, `UPDATE tenancy.export_bundle SET status = 'EXPIRED' WHERE bundle_id = $1`, b))
	denied(t, "a confirmation with too short a cooling-off", exec(o.mine, `UPDATE tenancy.erasure SET status = 'COOLING_OFF', bundle_id = $2, confirmed_by = 'owner:x', confirmed_at = now(), cooling_until = now() + interval '13 days' WHERE clinic_id = $1`, id, b))
	denied(t, "a confirmation as someone else", exec(o.mine, `UPDATE tenancy.erasure SET status = 'COOLING_OFF', bundle_id = $2, confirmed_by = 'platform:op', confirmed_at = now(), cooling_until = now() + interval '14 days' WHERE clinic_id = $1`, id, b))
	denied(t, "erasing straight away", exec(o.mine, `UPDATE tenancy.erasure SET status = 'ERASING' WHERE clinic_id = $1`, id))

	// The console is not held to these rules: it archives, reinstates and erases as before.
	if _, err := o.e.console.Exec(ctx, `UPDATE tenancy.clinic SET status = 'ACTIVE', status_reason = NULL WHERE clinic_id = $1`, o.not.ID); err != nil {
		t.Errorf("the console's own change: %v", err)
	}
}

func TestTheOwnersClinicLookupSeesOnlyTheCallersOwnClinic(t *testing.T) {
	o := newOwnerEnv(t)
	f := &postgres.OwnerClinics{Pool: o.e.app}
	if _, _, err := f.Find(context.Background(), o.mine.ID); !errors.Is(err, tenant.ErrNoTenant) {
		t.Errorf("with no clinic in the context: %v", err)
	}
	c, ok, err := f.Find(o.as(o.mine), o.mine.ID)
	if err != nil || !ok || c.ID != o.mine.ID || c.Status != domain.Active {
		t.Errorf("their own clinic: %+v, %v, %v", c, ok, err)
	}
	// Another clinic's row is not visible to them, and not being there is an answer, not a failure.
	if _, ok, err := f.Find(o.as(o.mine), o.not.ID); err != nil || ok {
		t.Errorf("another clinic: found %v, %v", ok, err)
	}
	if _, ok, err := f.Find(o.as(o.mine), ids.New()); err != nil || ok {
		t.Errorf("a clinic that does not exist: found %v, %v", ok, err)
	}
}
