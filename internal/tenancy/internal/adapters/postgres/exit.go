package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Exit is the store of the clinic's way out. The console builds it on a pool that connects as the console's
// role, which sees every clinic. The API builds it on its own pool with Scoped set: every query then runs in a
// transaction that belongs to the clinic in the context (row-level security), and the database refuses what the
// owner's side may not do (migration 0009).
type Exit struct {
	Pool   *pgxpool.Pool
	Outbox *outbox.Writer
	// Scoped is true for the API's pool. A call without a clinic in its context is then refused.
	Scoped bool
}

// begin runs f in one transaction: the clinic's own when the store is Scoped.
func (x *Exit) begin(ctx context.Context, f func(tx pgx.Tx) error) error {
	if x.Scoped {
		return tenant.InTx(ctx, x.Pool, f)
	}
	return db.InTx(ctx, x.Pool, f)
}

// reading runs f against the console's pool as it is, or inside the clinic's own transaction when Scoped.
func (x *Exit) reading(ctx context.Context, f func(q queryer) error) error {
	if !x.Scoped {
		return f(x.Pool)
	}
	return tenant.InTx(ctx, x.Pool, func(tx pgx.Tx) error { return f(tx) })
}

var _ ports.ExitStore = (*Exit)(nil)

func (x *Exit) raise(ctx context.Context, tx pgx.Tx, clinic ids.ID, typ string, payload any) error {
	if x.Outbox == nil {
		return errors.New("tenancy: the outbox writer is not set")
	}
	_, err := x.Outbox.Add(ctx, tx, outbox.Event{ClinicID: clinic, Type: typ, Payload: payload})
	return err
}

// clinicRow is the part of a clinic's row the exit decides on, read with the row locked.
type clinicRow struct {
	kind        domain.Kind
	status      domain.Status
	reason      domain.Reason
	suspendedAt time.Time
	slug        string
}

func lockClinic(ctx context.Context, tx pgx.Tx, clinic ids.ID) (clinicRow, error) {
	var kind, status, slug string
	var reason *string
	var susp *time.Time
	err := tx.QueryRow(ctx, `SELECT kind, status::text, status_reason, suspended_at, slug FROM tenancy.clinic WHERE clinic_id = $1 FOR UPDATE`, clinic).
		Scan(&kind, &status, &reason, &susp, &slug)
	if errors.Is(err, pgx.ErrNoRows) {
		return clinicRow{}, ports.ErrNoClinic
	}
	if err != nil {
		return clinicRow{}, err
	}
	r := clinicRow{kind: domain.Kind(kind), status: domain.Status(status), slug: slug}
	if reason != nil {
		r.reason = domain.Reason(*reason)
	}
	if susp != nil {
		r.suspendedAt = *susp
	}
	return r, nil
}

func (x *Exit) run(ctx context.Context, what string, f func(tx pgx.Tx) error) error {
	err := x.begin(ctx, f)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ports.ErrNoClinic), errors.Is(err, ports.ErrCannotChange), errors.Is(err, ports.ErrNoBundle),
		errors.Is(err, domain.ErrErasureStarted), errors.Is(err, domain.ErrNotReadyToErase), errors.Is(err, domain.ErrRealClinic):
		return err
	}
	return wrap(what, err)
}

// step writes a status change of the locked clinic: the row, its history and its event.
func (x *Exit) step(ctx context.Context, tx pgx.Tx, clinic ids.ID, from clinicRow, to domain.Status, why domain.Reason, actor, histReason, note string, now time.Time) (domain.Transition, error) {
	mode, _ := domain.ModeOf(to, why)
	var reasonArg any
	if why != "" {
		reasonArg = string(why)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = $3,
		       suspended_at = CASE WHEN $2 = 'SUSPENDED' THEN $4::timestamptz WHEN $2 = 'ARCHIVED' THEN suspended_at ELSE NULL END,
		       archived_at  = CASE WHEN $2 = 'ARCHIVED' THEN $4::timestamptz ELSE NULL END
		 WHERE clinic_id = $1`, clinic, string(to), reasonArg, now); err != nil {
		return domain.Transition{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, note, actor, at)
		VALUES ($1, $2::tenancy.clinic_status, $3::tenancy.clinic_status, $4, NULLIF($5, ''), $6, $7)`, clinic, string(from.status), string(to), histReason, note, actor, now); err != nil {
		return domain.Transition{}, err
	}
	out := domain.Transition{From: from.status, To: to, Reason: why, Mode: mode}
	return out, x.raise(ctx, tx, clinic, domain.EventFor(to), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: to, Reason: why, Mode: mode})
}

// RequestClosure implements ports.ExitStore.
func (x *Exit) RequestClosure(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	var out domain.Transition
	err := x.run(ctx, "close the clinic", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		if !domain.CanRequestClosure(c.kind, c.status) {
			return ports.ErrCannotChange
		}
		if out, err = x.step(ctx, tx, clinic, c, domain.Suspended, domain.Closure, actor, string(domain.Closure), "", now); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	return out, err
}

func (x *Exit) archive(ctx context.Context, tx pgx.Tx, clinic ids.ID, c clinicRow, actor, note string, now time.Time) (domain.Transition, error) {
	out, err := x.step(ctx, tx, clinic, c, domain.Archived, "", actor, "ARCHIVED", note, now)
	if err != nil {
		return out, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ($1, 'AWAITING_CONFIRMATION', $2) ON CONFLICT (clinic_id) DO NOTHING`, clinic, now)
	return out, err
}

// Archive implements ports.ExitStore.
func (x *Exit) Archive(ctx context.Context, clinic ids.ID, actor, note string, auto bool, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	var out domain.Transition
	err := x.run(ctx, "archive the clinic", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		if !domain.CanArchive(c.kind, c.status) || (auto && !domain.ArchiveDue(c.kind, c.status, c.reason, c.suspendedAt, now)) {
			return ports.ErrCannotChange
		}
		if out, err = x.archive(ctx, tx, clinic, c, actor, note, now); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	return out, err
}

// Reopen implements ports.ExitStore.
func (x *Exit) Reopen(ctx context.Context, clinic ids.ID, actor, note string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	var out domain.Transition
	err := x.run(ctx, "reopen the clinic", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		if !domain.CanReopen(c.kind, c.status) {
			return ports.ErrCannotChange
		}
		var st string
		switch err := tx.QueryRow(ctx, `SELECT status FROM tenancy.erasure WHERE clinic_id = $1 FOR UPDATE`, clinic).Scan(&st); {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return err
		case st == string(domain.ErasureErasing) || st == string(domain.ErasureDone):
			return domain.ErrErasureStarted
		default:
			if _, err := tx.Exec(ctx, `DELETE FROM tenancy.erasure WHERE clinic_id = $1`, clinic); err != nil {
				return err
			}
		}
		if out, err = x.step(ctx, tx, clinic, c, domain.Active, "", actor, "REOPENED", note, now); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	return out, err
}

// DueForArchive implements ports.ExitStore.
func (x *Exit) DueForArchive(ctx context.Context, now time.Time) ([]ids.ID, error) {
	return idList(ctx, x.Pool, `
		SELECT clinic_id FROM tenancy.clinic
		 WHERE kind = 'REAL' AND status = 'SUSPENDED' AND status_reason IN ('NONPAYMENT', 'CLOSURE')
		   AND suspended_at IS NOT NULL AND suspended_at + make_interval(secs => $1) <= $2
		 ORDER BY clinic_id`, domain.ArchiveAfter.Seconds(), now)
}

// --- Bundles ----------------------------------------------------------------------------------

const bundleColumns = `bundle_id, clinic_id, status, prefix, manifest, checksum, requested_by, requested_at, ready_at, expires_at, confirmed_by, confirmed_at, last_error`

type scanner interface{ Scan(dest ...any) error }

func scanBundle(row scanner) (domain.ExportBundle, error) {
	var b domain.ExportBundle
	var status string
	var manifest []byte
	var ready, expires, confirmedAt *time.Time
	var confirmedBy, lastErr *string
	if err := row.Scan(&b.ID, &b.Clinic, &status, &b.Prefix, &manifest, &b.Checksum, &b.RequestedBy, &b.RequestedAt, &ready, &expires, &confirmedBy, &confirmedAt, &lastErr); err != nil {
		return b, err
	}
	b.Status = domain.BundleStatus(status)
	if manifest != nil {
		var m domain.Manifest
		if err := json.Unmarshal(manifest, &m); err != nil {
			return b, err
		}
		b.Manifest = &m
	}
	if ready != nil {
		b.ReadyAt = *ready
	}
	if expires != nil {
		b.ExpiresAt = *expires
	}
	if confirmedAt != nil {
		b.ConfirmedAt = *confirmedAt
	}
	if confirmedBy != nil {
		b.ConfirmedBy = *confirmedBy
	}
	if lastErr != nil {
		b.LastError = *lastErr
	}
	return b, nil
}

func progressOf(ctx context.Context, q queryer, bundle ids.ID) ([]domain.ModuleProgress, error) {
	rows, err := q.Query(ctx, `SELECT module, status, files, attempts, last_error FROM tenancy.export_part WHERE bundle_id = $1 ORDER BY module`, bundle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ModuleProgress
	for rows.Next() {
		var p domain.ModuleProgress
		var status string
		var files []byte
		var lastErr *string
		if err := rows.Scan(&p.Module, &status, &files, &p.Attempts, &lastErr); err != nil {
			return nil, err
		}
		p.Done = status == "DONE"
		if err := json.Unmarshal(files, &p.Files); err != nil {
			return nil, err
		}
		if lastErr != nil {
			p.LastError = *lastErr
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// BeginBundle implements ports.ExitStore.
func (x *Exit) BeginBundle(ctx context.Context, id, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.ExportBundle, error) {
	var out domain.ExportBundle
	err := x.run(ctx, "start the export", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		if !domain.CanExport(c.status) {
			return ports.ErrCannotChange
		}
		cur, err := scanBundle(tx.QueryRow(ctx, `SELECT `+bundleColumns+` FROM tenancy.export_bundle WHERE clinic_id = $1 AND status = 'BUILDING'`, clinic))
		switch {
		case err == nil:
			out = cur
			out.Progress, err = progressOf(ctx, tx, cur.ID)
			return err
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tenancy.export_bundle (bundle_id, clinic_id, status, prefix, requested_by, requested_at) VALUES ($1, $2, 'BUILDING', $3, $4, $5)`,
			id, clinic, domain.BundlePrefix(clinic, id), actor, now); err != nil {
			return err
		}
		out = domain.ExportBundle{ID: id, Clinic: clinic, Status: domain.BundleBuilding, Prefix: domain.BundlePrefix(clinic, id), RequestedBy: actor, RequestedAt: now}
		return record(ctx, tx)
	})
	return out, err
}

// Bundle implements ports.ExitStore.
func (x *Exit) Bundle(ctx context.Context, id ids.ID) (domain.ExportBundle, bool, error) {
	var b domain.ExportBundle
	found := true
	err := x.reading(ctx, func(q queryer) error {
		var err error
		b, err = scanBundle(q.QueryRow(ctx, `SELECT `+bundleColumns+` FROM tenancy.export_bundle WHERE bundle_id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			found = false
			return nil
		}
		if err != nil {
			return wrap("read the bundle", err)
		}
		b.Progress, err = progressOf(ctx, q, id)
		return wrap("read the bundle's progress", err)
	})
	if err != nil || !found {
		return domain.ExportBundle{}, false, err
	}
	return b, true, nil
}

// Bundles implements ports.ExitStore.
func (x *Exit) Bundles(ctx context.Context, clinic ids.ID) ([]domain.ExportBundle, error) {
	var out []domain.ExportBundle
	err := x.reading(ctx, func(q queryer) error {
		rows, err := q.Query(ctx, `SELECT `+bundleColumns+` FROM tenancy.export_bundle WHERE clinic_id = $1 ORDER BY requested_at DESC, bundle_id`, clinic)
		if err != nil {
			return wrap("list the bundles", err)
		}
		for rows.Next() {
			b, err := scanBundle(rows)
			if err != nil {
				rows.Close()
				return wrap("list the bundles", err)
			}
			out = append(out, b)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return wrap("list the bundles", err)
		}
		for i := range out {
			if out[i].Progress, err = progressOf(ctx, q, out[i].ID); err != nil {
				return wrap("list the bundles", err)
			}
		}
		return nil
	})
	return out, err
}

func (x *Exit) part(ctx context.Context, bundle ids.ID, module, status string, files []domain.ExportFile, what string, now time.Time) error {
	if files == nil {
		files = []domain.ExportFile{}
	}
	raw, err := json.Marshal(files)
	if err != nil {
		return err
	}
	return x.run(ctx, "record a module's part", func(tx pgx.Tx) error {
		var clinic ids.ID
		var st string
		if err := tx.QueryRow(ctx, `SELECT clinic_id, status FROM tenancy.export_bundle WHERE bundle_id = $1 FOR UPDATE`, bundle).Scan(&clinic, &st); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ports.ErrCannotChange
			}
			return err
		}
		if st != string(domain.BundleBuilding) {
			return ports.ErrCannotChange
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tenancy.export_part (bundle_id, clinic_id, module, status, files, attempts, last_error, updated_at)
			VALUES ($1, $2, $3, $4, $5, 1, NULLIF($6, ''), $7)
			ON CONFLICT (bundle_id, module) DO UPDATE
			   SET status = EXCLUDED.status, files = EXCLUDED.files, attempts = export_part.attempts + 1,
			       last_error = EXCLUDED.last_error, updated_at = EXCLUDED.updated_at`,
			bundle, clinic, module, status, raw, truncate(what, 500), now)
		return err
	})
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// FinishModule implements ports.ExitStore.
func (x *Exit) FinishModule(ctx context.Context, bundle ids.ID, module string, files []domain.ExportFile, now time.Time) error {
	return x.part(ctx, bundle, module, "DONE", files, "", now)
}

// FailModule implements ports.ExitStore.
func (x *Exit) FailModule(ctx context.Context, bundle ids.ID, module, what string, now time.Time) error {
	return x.part(ctx, bundle, module, "FAILED", nil, what, now)
}

// Ready implements ports.ExitStore.
func (x *Exit) Ready(ctx context.Context, bundle ids.ID, m domain.Manifest, now time.Time) (domain.ExportBundle, error) {
	raw := m.Text()
	var out domain.ExportBundle
	err := x.run(ctx, "finish the bundle", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE tenancy.export_bundle SET status = 'READY', manifest = $2::jsonb, checksum = $3, ready_at = $4, expires_at = $5
			 WHERE bundle_id = $1 AND status = 'BUILDING'`, bundle, raw, m.Checksum(), now, now.Add(domain.BundleLifetime))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ports.ErrCannotChange
		}
		out, err = scanBundle(tx.QueryRow(ctx, `SELECT `+bundleColumns+` FROM tenancy.export_bundle WHERE bundle_id = $1`, bundle))
		return err
	})
	return out, err
}

// ExpireBundles implements ports.ExitStore.
func (x *Exit) ExpireBundles(ctx context.Context, now time.Time) ([]domain.ExportBundle, error) {
	var out []domain.ExportBundle
	err := x.run(ctx, "expire bundles", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE tenancy.export_bundle SET status = 'EXPIRED'
			 WHERE status = 'READY' AND confirmed_at IS NULL AND expires_at <= $1
			RETURNING `+bundleColumns, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBundle(rows)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// --- Confirmation and erasure -----------------------------------------------------------------

const erasureColumns = `clinic_id, status, created_at, bundle_id, confirmed_by, confirmed_at, cooling_until, started_by, started_at, steps_done, finished_at`

func scanErasure(row scanner) (domain.Erasure, error) {
	var e domain.Erasure
	var status string
	var bundle *ids.ID
	var confirmedBy, startedBy *string
	var confirmedAt, cooling, startedAt, finished *time.Time
	if err := row.Scan(&e.Clinic, &status, &e.CreatedAt, &bundle, &confirmedBy, &confirmedAt, &cooling, &startedBy, &startedAt, &e.StepsDone, &finished); err != nil {
		return e, err
	}
	e.Status = domain.ErasureStatus(status)
	if bundle != nil {
		e.Bundle = *bundle
	}
	if confirmedBy != nil {
		e.ConfirmedBy = *confirmedBy
	}
	if startedBy != nil {
		e.StartedBy = *startedBy
	}
	for p, t := range map[*time.Time]*time.Time{&e.ConfirmedAt: confirmedAt, &e.CoolingUntil: cooling, &e.StartedAt: startedAt, &e.FinishedAt: finished} {
		if t != nil {
			*p = *t
		}
	}
	return e, nil
}

func readErasure(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, clinic ids.ID, lock bool) (domain.Erasure, bool, error) {
	sql := `SELECT ` + erasureColumns + ` FROM tenancy.erasure WHERE clinic_id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	e, err := scanErasure(q.QueryRow(ctx, sql, clinic))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Erasure{}, false, nil
	}
	return e, err == nil, err
}

// Confirm implements ports.ExitStore.
func (x *Exit) Confirm(ctx context.Context, clinic, bundle ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error) {
	var out domain.Erasure
	err := x.run(ctx, "confirm the export", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		b, err := scanBundle(tx.QueryRow(ctx, `SELECT `+bundleColumns+` FROM tenancy.export_bundle WHERE bundle_id = $1 AND clinic_id = $2 FOR UPDATE`, bundle, clinic))
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ErrNoBundle
		}
		if err != nil {
			return err
		}
		e, has, err := readErasure(ctx, tx, clinic, true)
		if err != nil {
			return err
		}
		switch {
		case has && (e.Status == domain.ErasureErasing || e.Status == domain.ErasureDone):
			return domain.ErrErasureStarted
		case has && e.Status == domain.ErasureCooling && e.Bundle == bundle:
			out = e
			return nil
		case has && e.Status == domain.ErasureCooling:
			return ports.ErrCannotChange
		case !domain.CanConfirmExport(c.status) || c.kind != domain.Real || b.Status != domain.BundleReady || b.Confirmed() || !now.Before(b.ExpiresAt):
			return ports.ErrCannotChange
		}
		if c.status == domain.Suspended {
			if _, err := x.step(ctx, tx, clinic, c, domain.Archived, "", actor, "ARCHIVED", "export confirmed", now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.export_bundle SET confirmed_by = $2, confirmed_at = $3 WHERE bundle_id = $1`, bundle, actor, now); err != nil {
			return err
		}
		// The erasure waits for confirmation first and is then confirmed: two steps, as the API's role may do them (and
		// the console's too), so the one rule the database holds is that an erasure is only ever confirmed from waiting.
		if _, err := tx.Exec(ctx, `INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES ($1, 'AWAITING_CONFIRMATION', $2) ON CONFLICT (clinic_id) DO NOTHING`, clinic, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tenancy.erasure
			   SET status = 'COOLING_OFF', bundle_id = $2, confirmed_by = $3, confirmed_at = $4, cooling_until = $5
			 WHERE clinic_id = $1`,
			clinic, bundle, actor, now, now.Add(domain.CoolingOff)); err != nil {
			return err
		}
		if out, _, err = readErasure(ctx, tx, clinic, false); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	return out, err
}

// Erasure implements ports.ExitStore.
func (x *Exit) Erasure(ctx context.Context, clinic ids.ID) (domain.Erasure, bool, error) {
	var e domain.Erasure
	var ok bool
	err := x.reading(ctx, func(q queryer) error {
		var err error
		e, ok, err = readErasure(ctx, q, clinic, false)
		return err
	})
	return e, ok, wrap("read the erasure", err)
}

// BeginErasure implements ports.ExitStore.
func (x *Exit) BeginErasure(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error) {
	var out domain.Erasure
	err := x.run(ctx, "begin the erasure", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		e, has, err := readErasure(ctx, tx, clinic, true)
		if err != nil {
			return err
		}
		if c.kind != domain.Real || c.status != domain.Archived || !has || !e.CanBegin(now) {
			return domain.ErrNotReadyToErase
		}
		if e.Status == domain.ErasureErasing {
			out = e
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.erasure SET status = 'ERASING', started_by = $2, started_at = $3 WHERE clinic_id = $1`, clinic, actor, now); err != nil {
			return err
		}
		if out, _, err = readErasure(ctx, tx, clinic, false); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	return out, err
}

// FinishStep implements ports.ExitStore.
func (x *Exit) FinishStep(ctx context.Context, clinic ids.ID, step string) error {
	return x.run(ctx, "record an erasure step", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE tenancy.erasure SET steps_done = CASE WHEN $2 = ANY (steps_done) THEN steps_done ELSE array_append(steps_done, $2) END
			 WHERE clinic_id = $1 AND status = 'ERASING'`, clinic, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ports.ErrCannotChange
		}
		return nil
	})
}

// FinishErasure implements ports.ExitStore.
func (x *Exit) FinishErasure(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	return x.run(ctx, "finish the erasure", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		e, has, err := readErasure(ctx, tx, clinic, true)
		if err != nil {
			return err
		}
		if has && e.Status == domain.ErasureDone {
			return nil
		}
		if !has || e.Status != domain.ErasureErasing || c.status != domain.Archived {
			return ports.ErrCannotChange
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.clinic_key SET status = 'DESTROYED', destroyed_at = $2 WHERE clinic_id = $1 AND status <> 'DESTROYED'`, clinic, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tenancy.clinic SET status = 'DELETED', status_reason = NULL, deleted_at = $2,
			       legal_name = '', display_name = '', address = NULL, public_phone = NULL, contact_email = NULL,
			       owner_email = NULL, facility_reg_no = NULL, tax_pin = NULL
			 WHERE clinic_id = $1`, clinic, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor, at)
			VALUES ($1, 'ARCHIVED', 'DELETED', 'ERASED', $2, $3)`, clinic, actor, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tenancy.erasure SET status = 'DONE', finished_at = $2,
			       steps_done = CASE WHEN 'keys' = ANY (steps_done) THEN steps_done ELSE array_append(steps_done, 'keys') END
			 WHERE clinic_id = $1`, clinic, now); err != nil {
			return err
		}
		if err := x.raise(ctx, tx, clinic, domain.EventErased, domain.ClinicErased{ClinicID: clinic, Slug: c.slug}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
}

// Keys implements ports.ExitStore.
func (x *Exit) Keys(ctx context.Context, clinic ids.ID) ([]ports.KeyRecord, error) {
	var out []ports.KeyRecord
	err := x.reading(ctx, func(q queryer) error {
		rows, err := q.Query(ctx, `SELECT version, status FROM tenancy.clinic_key WHERE clinic_id = $1 ORDER BY version DESC`, clinic)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k ports.KeyRecord
			if err := rows.Scan(&k.Version, &k.Status); err != nil {
				return err
			}
			out = append(out, k)
		}
		return rows.Err()
	})
	return slices.Clone(out), wrap("list the clinic's keys", err)
}

// MarkReset implements ports.ExitStore.
func (x *Exit) MarkReset(ctx context.Context, clinic ids.ID, actor string, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	return x.run(ctx, "record the demo reset", func(tx pgx.Tx) error {
		c, err := lockClinic(ctx, tx, clinic)
		if err != nil {
			return err
		}
		if c.kind != domain.Demo {
			return domain.ErrRealClinic
		}
		if c.status == domain.Deleted {
			return ports.ErrCannotChange
		}
		if err := x.raise(ctx, tx, clinic, domain.EventDemoReset, domain.DemoReset{ClinicID: clinic}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
}
