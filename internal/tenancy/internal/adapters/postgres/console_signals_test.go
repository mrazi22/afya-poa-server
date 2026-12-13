package postgres_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func (h *healthRig) signals() domain.Signals {
	h.t.Helper()
	got, err := h.e.reads().SignalsIn(context.Background(), h.tx, h.now)
	if err != nil {
		h.t.Fatal(err)
	}
	return got
}

func (h *healthRig) has(hits domain.Hits, c ids.ID) bool {
	if hits.N > domain.MaxAlertClinics {
		return true // the list is cut; the count says it
	}
	for _, id := range hits.Clinics {
		if id == c {
			return true
		}
	}
	return false
}

func TestTheAlertSignalsSeeEachConditionAtItsBoundaryAndOnlyForRealClinics(t *testing.T) {
	h := newHealthRig(t)
	// Events other tests left waiting would hide the oldest wait below; the transaction is rolled back, so they come back.
	h.exec(`DELETE FROM tenancy.outbox WHERE published_at IS NULL`)
	before := h.signals()
	day := 24 * time.Hour

	// Pending too long: a real clinic past the limit counts, one just inside it and a demo one do not.
	pend := h.clinic(domain.Real, domain.PendingSetup, h.now.Add(-domain.PendingLimit-time.Minute))
	h.clinic(domain.Real, domain.PendingSetup, h.now.Add(-domain.PendingLimit+time.Minute))
	h.clinic(domain.Demo, domain.PendingSetup, h.now.Add(-domain.PendingLimit-time.Hour))

	// Creation steps: a failed one, a stuck one, one waiting less than a day, and a failed one of a demo clinic.
	failed := h.clinic(domain.Real, domain.PendingSetup, h.now)
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, last_error) VALUES ($1, 'key', 'FAILED', 'x')`, failed)
	stuck := h.clinic(domain.Real, domain.PendingSetup, h.now)
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, updated_at) VALUES ($1, 'identity', 'PENDING', $2)`, stuck, h.now.Add(-domain.StuckLimit-time.Minute))
	fresh := h.clinic(domain.Real, domain.PendingSetup, h.now)
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, updated_at) VALUES ($1, 'identity', 'PENDING', $2)`, fresh, h.now.Add(-domain.StuckLimit+time.Minute))
	finished := h.clinic(domain.Real, domain.PendingSetup, h.now)
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, updated_at) VALUES ($1, 'identity', 'DONE', $2)`, finished, h.now.Add(-domain.StuckLimit-time.Hour))
	demo := h.clinic(domain.Demo, domain.PendingSetup, h.now)
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, last_error) VALUES ($1, 'key', 'FAILED', 'x')`, demo)

	// Invoices: due 8 days ago is late by more than 7; due 6 days ago is not; a paid one and a demo clinic's never count.
	late, notYet, paid := h.clinic(domain.Real, domain.Active, h.now), h.clinic(domain.Real, domain.Active, h.now), h.clinic(domain.Real, domain.Active, h.now)
	weekExactly := h.clinic(domain.Real, domain.Active, h.now)
	demoLate := h.clinic(domain.Demo, domain.Active, h.now)
	invoice := func(c ids.ID, status string, daysAgo int) {
		due := h.now.AddDate(0, 0, -daysAgo).Format("2006-01-02")
		h.exec(`INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, number, status, total_minor, issue_date, due_date, created_at)
			VALUES ($1, $2, '2150-01-01', '2150-02-01', $3, $4, 100, $5::date - 14, $5::date, $6)`, ids.New(), c, "S8-"+ids.New().String(), status, due, h.now)
	}
	invoice(late, "ISSUED", 8)
	invoice(notYet, "ISSUED", 6)
	invoice(weekExactly, "ISSUED", 7) // seven days late is not yet more than seven
	invoice(paid, "PAID", 30)
	invoice(demoLate, "ISSUED", 30)

	// The exit: a bundle building for over a day, one for less, and an erasure running for over a day.
	slow, quick, erasing := h.clinic(domain.Real, domain.Archived, h.now), h.clinic(domain.Real, domain.Archived, h.now), h.clinic(domain.Real, domain.Archived, h.now)
	bundle := func(c ids.ID, status string, requested time.Time) ids.ID {
		id := ids.New()
		if status == "BUILDING" {
			h.exec(`INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES ($1, $2, 'BUILDING', 'p/', 'owner:x', $3)`, id, c, requested)
		} else {
			h.exec(`INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, manifest, checksum, requested_by, requested_at, ready_at, expires_at, confirmed_by, confirmed_at)
				VALUES ($1, $2, 'READY', 'p/', '{}', decode(repeat('ab', 32), 'hex'), 'owner:x', $3::timestamptz, $3::timestamptz, $3::timestamptz + interval '30 days', 'owner:x', $3::timestamptz)`, id, c, requested)
		}
		return id
	}
	bundle(slow, "BUILDING", h.now.Add(-day-time.Minute))
	bundle(quick, "BUILDING", h.now.Add(-day+time.Minute))
	ready := bundle(erasing, "READY", h.now.Add(-3*day))
	h.exec(`INSERT INTO tenancy.erasure (clinic_id, status, created_at, bundle_id, confirmed_by, confirmed_at, cooling_until, started_by, started_at)
		VALUES ($1, 'ERASING', $2, $3, 'owner:x', $2, $2, 'platform:y', $4)`, erasing, h.now.Add(-20*day), ready, h.now.Add(-day-time.Minute))

	// What is finished is not stuck, however long ago it began: a ready bundle and a finished erasure.
	done := h.clinic(domain.Real, domain.Deleted, h.now)
	doneBundle := bundle(done, "READY", h.now.Add(-5*day))
	h.exec(`INSERT INTO tenancy.erasure (clinic_id, status, created_at, bundle_id, confirmed_by, confirmed_at, cooling_until, started_by, started_at, finished_at)
		VALUES ($1, 'DONE', $2, $3, 'owner:x', $2, $2, 'platform:y', $2, $4)`, done, h.now.Add(-30*day), doneBundle, h.now.Add(-4*day))

	// A key destroyed an hour ago counts; one destroyed two days ago does not.
	recent, old := h.clinic(domain.Real, domain.Deleted, h.now), h.clinic(domain.Real, domain.Deleted, h.now)
	h.exec(`INSERT INTO tenancy.clinic_key (clinic_id, version, status, destroyed_at) VALUES ($1, 1, 'DESTROYED', $2)`, recent, h.now.Add(-time.Hour))
	h.exec(`INSERT INTO tenancy.clinic_key (clinic_id, version, status, destroyed_at) VALUES ($1, 1, 'DESTROYED', $2)`, old, h.now.Add(-2*day))

	// The gate: a change an hour ago counts, another of a different key does not.
	op := ids.New()
	h.exec(`INSERT INTO tenancy.operator (operator_id, subject, display_name, status, created_at) VALUES ($1, $2, 'S8', 'ACTIVE', $3)`, op, "s8-"+op.String(), h.now)
	nextVersion := func(key string) int {
		var v int
		if err := h.tx.QueryRow(context.Background(), `SELECT coalesce(max(version), 0) + 1 FROM tenancy.platform_setting_history WHERE key = $1`, key).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	h.exec(`INSERT INTO tenancy.platform_setting_history (key, version, value, changed_by, changed_at) VALUES ('real_data_allowed', $1, 'true', $2, $3)`, nextVersion("real_data_allowed"), op, h.now.Add(-time.Hour))
	h.exec(`INSERT INTO tenancy.platform_setting_history (key, version, value, changed_by, changed_at) VALUES ('maintenance_banner', $1, 'x', $2, $3)`, nextVersion("maintenance_banner"), op, h.now.Add(-time.Hour))
	h.exec(`INSERT INTO tenancy.platform_setting_history (key, version, value, changed_by, changed_at) VALUES ('real_data_allowed', $1, 'false', $2, $3)`, nextVersion("real_data_allowed"), op, h.now.Add(-2*day))

	// The outbox: a parked event and one waiting for twenty minutes.
	h.exec(`INSERT INTO tenancy.outbox (id, clinic_id, type, payload, occurred_at, next_attempt_at, dead_at) VALUES ($1, $2, 'clinic.created', '{}', $3, $3, $3)`, ids.New(), pend, h.now.Add(-time.Hour))
	h.exec(`INSERT INTO tenancy.outbox (id, clinic_id, type, payload, occurred_at, next_attempt_at) VALUES ($1, $2, 'clinic.created', '{}', $3, $3)`, ids.New(), pend, h.now.Add(-20*time.Minute))
	h.exec(`INSERT INTO tenancy.outbox (id, clinic_id, type, payload, occurred_at, next_attempt_at) VALUES ($1, $2, 'clinic.created', '{}', $3, $3)`, ids.New(), pend, h.now.Add(-5*time.Minute))

	after := h.signals()
	for name, got := range map[string][2]int{
		"pending too long": {after.PendingOverLimit.N - before.PendingOverLimit.N, 1},
		"failed steps":     {after.FailedSteps.N - before.FailedSteps.N, 1},
		"stuck setups":     {after.StuckSetups.N - before.StuckSetups.N, 1},
		"overdue invoices": {after.OverdueInvoices.N - before.OverdueInvoices.N, 1},
		"stuck exits":      {after.StuckExits.N - before.StuckExits.N, 2},
		"keys destroyed":   {after.KeysDestroyed.N - before.KeysDestroyed.N, 1},
		"gate changes":     {after.GateChanges - before.GateChanges, 1},
		"dead events":      {after.OutboxDead - before.OutboxDead, 1},
	} {
		if got[0] != got[1] {
			t.Errorf("%s grew by %d, want %d", name, got[0], got[1])
		}
	}
	for name, c := range map[string]struct {
		hits domain.Hits
		id   ids.ID
	}{
		"pending": {after.PendingOverLimit, pend}, "failed": {after.FailedSteps, failed}, "stuck": {after.StuckSetups, stuck},
		"overdue": {after.OverdueInvoices, late}, "slow bundle": {after.StuckExits, slow}, "erasing": {after.StuckExits, erasing}, "key": {after.KeysDestroyed, recent},
	} {
		if !h.has(c.hits, c.id) {
			t.Errorf("%s: the clinic is not listed", name)
		}
	}
	for name, c := range map[string]struct {
		hits domain.Hits
		id   ids.ID
	}{"a demo clinic's failed step": {after.FailedSteps, demo}, "a step waiting less than a day": {after.StuckSetups, fresh}, "an invoice not yet a week late": {after.OverdueInvoices, notYet},
		"a paid invoice": {after.OverdueInvoices, paid}, "a demo clinic's invoice": {after.OverdueInvoices, demoLate}, "a bundle building for less than a day": {after.StuckExits, quick}, "a step that is done": {after.StuckSetups, finished},
		"an invoice seven days late": {after.OverdueInvoices, weekExactly}, "a finished exit": {after.StuckExits, done}, "an old destruction": {after.KeysDestroyed, old}} {
		if after.StuckExits.N <= domain.MaxAlertClinics && h.has(c.hits, c.id) {
			t.Errorf("%s was listed", name)
		}
	}
	// The wait of the oldest event is the one that is not parked, to the second; the database's clock is its own.
	if after.OutboxOldest < 19*time.Minute {
		t.Errorf("the oldest event has waited %v", after.OutboxOldest)
	}
	// The parked event, an hour old, is not the one the relay is waiting on.
	if after.OutboxOldest > 30*time.Minute {
		t.Errorf("the oldest event has waited %v: a parked event was counted as waiting", after.OutboxOldest)
	}
	if skew := after.ClockSkew; skew < -time.Minute || skew > time.Hour {
		t.Errorf("clock skew read as %v with this process's clock as now", skew)
	}
}

func TestTheAlertSignalsCanBeReadByTheConsoleRoleOnItsOwn(t *testing.T) {
	e := newEnv(t)
	s, err := e.reads().Signals(context.Background(), time.Now())
	if err != nil {
		t.Fatalf("the console cannot read the signals: %v", err)
	}
	if s.ClockSkew > time.Minute || s.ClockSkew < -time.Minute {
		t.Errorf("this machine's clock and its database differ by %v", s.ClockSkew)
	}
}

func TestTheSignalsKeepAsManyClinicsAsTheAlertsListNoMore(t *testing.T) {
	if postgres.ListedClinics != strconv.Itoa(domain.MaxAlertClinics) {
		t.Errorf("the SQL keeps %s ids and the alerts list %d", postgres.ListedClinics, domain.MaxAlertClinics)
	}
}
