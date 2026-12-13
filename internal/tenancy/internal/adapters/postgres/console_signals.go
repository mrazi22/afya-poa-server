package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// listedClinics is domain.MaxAlertClinics as SQL text; a test holds the two together.
const listedClinics = "10"

// Signals implements ports.ConsoleReader: the numbers the alerts' rules read, in one read-only snapshot, over REAL
// clinics (demo clinics never alert). Only counts, times and clinic ids come out of the database.
func (r *ConsoleReads) Signals(ctx context.Context, now time.Time) (domain.Signals, error) {
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return domain.Signals{At: now}, fmt.Errorf("tenancy: read the alert signals: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return r.signals(ctx, tx, now)
}

// signals reads inside the transaction it is given, so a test can read in a snapshot of its own.
func (r *ConsoleReads) signals(ctx context.Context, tx pgx.Tx, now time.Time) (domain.Signals, error) {
	s := domain.Signals{At: now}
	var err error

	// Each query returns the distinct clinics the signal is about; hits counts them and keeps the first few ids.
	hits := func(clinics string, args ...any) (domain.Hits, error) {
		var h domain.Hits
		var list []ids.ID
		err := tx.QueryRow(ctx, `SELECT count(*), coalesce((array_agg(clinic_id ORDER BY clinic_id))[1:`+listedClinics+`], '{}')
			FROM (`+clinics+`) s`, args...).Scan(&h.N, &list)
		h.Clinics = list
		return h, err
	}
	fail := func(what string, err error) (domain.Signals, error) {
		return s, fmt.Errorf("tenancy: read the alert signals (%s): %w", what, err)
	}
	if s.PendingOverLimit, err = hits(`SELECT clinic_id FROM tenancy.clinic WHERE kind = 'REAL' AND status = 'PENDING_SETUP' AND created_at < $1`, now.Add(-domain.PendingLimit)); err != nil {
		return fail("pending", err)
	}
	if s.FailedSteps, err = hits(`SELECT DISTINCT p.clinic_id FROM tenancy.provision_step p JOIN tenancy.clinic c USING (clinic_id)
		WHERE c.kind = 'REAL' AND p.status = 'FAILED'`); err != nil {
		return fail("failed steps", err)
	}
	if s.StuckSetups, err = hits(`SELECT DISTINCT p.clinic_id FROM tenancy.provision_step p JOIN tenancy.clinic c USING (clinic_id)
		WHERE c.kind = 'REAL' AND p.status = 'PENDING' AND p.updated_at < $1`, now.Add(-domain.StuckLimit)); err != nil {
		return fail("stuck setups", err)
	}
	// Late is counted in the platform's days: an invoice due on the 1st is 7 days late on the 8th, Nairobi time.
	if s.OverdueInvoices, err = hits(`SELECT DISTINCT i.clinic_id FROM tenancy.invoice i JOIN tenancy.clinic c USING (clinic_id)
		WHERE c.kind = 'REAL' AND i.status = 'ISSUED' AND i.due_date < ($1::timestamptz AT TIME ZONE 'Africa/Nairobi')::date`, now.Add(-domain.InvoiceOverdueAfter)); err != nil {
		return fail("overdue invoices", err)
	}
	if s.StuckExits, err = hits(`SELECT clinic_id FROM tenancy.export_bundle WHERE status = 'BUILDING' AND requested_at < $1
		UNION SELECT clinic_id FROM tenancy.erasure WHERE status = 'ERASING' AND started_at < $1`, now.Add(-domain.ExitStuckAfter)); err != nil {
		return fail("exits", err)
	}
	if s.KeysDestroyed, err = hits(`SELECT DISTINCT clinic_id FROM tenancy.clinic_key WHERE status = 'DESTROYED' AND destroyed_at >= $1`, now.Add(-domain.KeyEventWindow)); err != nil {
		return fail("keys", err)
	}
	var dbNow time.Time
	var waited float64
	err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM tenancy.platform_setting_history WHERE key = $1 AND changed_at >= $2),
		(SELECT count(*) FROM tenancy.outbox WHERE published_at IS NULL AND dead_at IS NOT NULL),
		coalesce((SELECT extract(epoch FROM $3::timestamptz - min(occurred_at)) FROM tenancy.outbox WHERE published_at IS NULL AND dead_at IS NULL), 0)::float8,
		clock_timestamp()`, domain.SettingRealDataAllowed, now.Add(-domain.GateEventWindow), now).
		Scan(&s.GateChanges, &s.OutboxDead, &waited, &dbNow)
	if err != nil {
		return fail("platform", err)
	}
	s.OutboxOldest = time.Duration(waited * float64(time.Second))
	s.ClockSkew = dbNow.Sub(now)
	return s, nil
}
