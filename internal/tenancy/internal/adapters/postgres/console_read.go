package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ConsoleReads is what the console's lists and health read. Its pool connects as the console's role,
// which sees every clinic's row in the tenancy schema and nothing outside it.
type ConsoleReads struct {
	Pool *pgxpool.Pool
}

var _ ports.ConsoleReader = (*ConsoleReads)(nil)

// List implements ports.ConsoleReader. It pages by (created_at, clinic_id), newest first, so a clinic
// created while someone pages is neither shown twice nor skipped.
func (r *ConsoleReads) List(ctx context.Context, f domain.ListFilter) ([]domain.ClinicSummary, error) {
	var after any
	var afterID any
	if !f.After.CreatedAt.IsZero() {
		after, afterID = f.After.CreatedAt, f.After.ID
	}
	rows, err := r.Pool.Query(ctx, `
		SELECT c.clinic_id, c.slug, c.kind, c.status::text, coalesce(c.status_reason, ''), c.legal_name, c.display_name,
		       c.country, c.created_at,
		       EXISTS (SELECT 1 FROM tenancy.provision_step p WHERE p.clinic_id = c.clinic_id AND p.status = 'FAILED')
		  FROM tenancy.clinic c
		 WHERE ($1 = '' OR c.status::text = $1)
		   AND ($2 = '' OR c.kind = $2)
		   AND ($3::timestamptz IS NULL OR (c.created_at, c.clinic_id) < ($3::timestamptz, $4::uuid))
		 ORDER BY c.created_at DESC, c.clinic_id DESC
		 LIMIT $5`, string(f.Status), string(f.Kind), after, afterID, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list the clinics: %w", err)
	}
	defer rows.Close()
	var out []domain.ClinicSummary
	for rows.Next() {
		var s domain.ClinicSummary
		if err := rows.Scan(&s.ID, &s.Slug, &s.Kind, &s.Status, &s.Reason, &s.LegalName, &s.DisplayName,
			&s.Country, &s.CreatedAt, &s.SetupFailed); err != nil {
			return nil, fmt.Errorf("tenancy: list the clinics: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenancy: list the clinics: %w", err)
	}
	return out, nil
}

// Detail implements ports.ConsoleReader. It reads one snapshot, so the steps and the history belong
// to the row that was read with them.
func (r *ConsoleReads) Detail(ctx context.Context, clinic ids.ID) (domain.ClinicDetail, bool, error) {
	var d domain.ClinicDetail
	found := false
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return d, false, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	c, err := scanClinic(tx.QueryRow(ctx, `SELECT `+clinicColumns+` FROM tenancy.clinic WHERE clinic_id = $1`, clinic), nil)
	if err == pgx.ErrNoRows {
		return d, false, nil
	}
	if err != nil {
		return d, false, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	found = true
	d.ClinicSummary = domain.ClinicSummary{ID: c.ID, Slug: c.Slug, Kind: c.Kind, Status: c.Status, Reason: c.Reason,
		LegalName: c.LegalName, DisplayName: c.DisplayName, Country: c.Country, CreatedAt: c.CreatedAt}
	d.Timezone, d.PublicPhone, d.ContactEmail, d.Address, d.FacilityReg, d.TaxPIN =
		c.Timezone, c.PublicPhone, c.ContactEmail, c.Address, c.FacilityReg, c.TaxPIN

	steps, err := tx.Query(ctx, `SELECT step, status, attempts, coalesce(last_error, ''), updated_at
		FROM tenancy.provision_step WHERE clinic_id = $1`, clinic)
	if err != nil {
		return d, false, fmt.Errorf("tenancy: read the steps: %w", err)
	}
	byName := map[domain.Step]domain.StepState{}
	for steps.Next() {
		var s domain.StepState
		if err := steps.Scan(&s.Step, &s.Status, &s.Attempts, &s.LastError, &s.UpdatedAt); err != nil {
			steps.Close()
			return d, false, fmt.Errorf("tenancy: read the steps: %w", err)
		}
		byName[s.Step] = s
	}
	steps.Close()
	if err := steps.Err(); err != nil {
		return d, false, fmt.Errorf("tenancy: read the steps: %w", err)
	}
	for _, name := range domain.Steps { // in the order they run; a step this code does not know is left out
		if s, ok := byName[name]; ok {
			d.Steps = append(d.Steps, s)
			d.SetupFailed = d.SetupFailed || s.Status == domain.StepFailed
		}
	}

	hist, err := tx.Query(ctx, `SELECT coalesce(from_status::text, ''), to_status::text, coalesce(reason, ''), coalesce(note, ''), actor, at
		FROM tenancy.status_history WHERE clinic_id = $1 ORDER BY id`, clinic)
	if err != nil {
		return d, false, fmt.Errorf("tenancy: read the history: %w", err)
	}
	defer hist.Close()
	for hist.Next() {
		var h domain.StatusChange
		if err := hist.Scan(&h.From, &h.To, &h.Reason, &h.Note, &h.Actor, &h.At); err != nil {
			return d, false, fmt.Errorf("tenancy: read the history: %w", err)
		}
		d.History = append(d.History, h)
	}
	if err := hist.Err(); err != nil {
		return d, false, fmt.Errorf("tenancy: read the history: %w", err)
	}
	hist.Close()

	err = tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM tenancy.clinic_key WHERE clinic_id = $1 AND status = 'ACTIVE'`, clinic).Scan(&d.KeyVersion)
	if err != nil {
		return d, false, fmt.Errorf("tenancy: read the key: %w", err)
	}
	return d, found, nil
}

// Health implements ports.ConsoleReader: counts only, one snapshot. Demo clinics are counted apart
// and in no other figure.
func (r *ConsoleReads) Health(ctx context.Context, now time.Time) (domain.Health, error) {
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return domain.Health{At: now, ByStatus: map[domain.Status]int{}}, fmt.Errorf("tenancy: read the health: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return r.health(ctx, tx, now)
}

// health counts inside the transaction it is given, so a test can count in a snapshot of its own.
func (r *ConsoleReads) health(ctx context.Context, tx pgx.Tx, now time.Time) (domain.Health, error) {
	h := domain.Health{At: now, ByStatus: map[domain.Status]int{}}
	rows, err := tx.Query(ctx, `SELECT status::text, count(*) FROM tenancy.clinic WHERE kind = 'REAL' GROUP BY status`)
	if err != nil {
		return h, fmt.Errorf("tenancy: count the clinics: %w", err)
	}
	for rows.Next() {
		var s domain.Status
		var n int
		if err := rows.Scan(&s, &n); err != nil {
			rows.Close()
			return h, fmt.Errorf("tenancy: count the clinics: %w", err)
		}
		h.ByStatus[s] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return h, fmt.Errorf("tenancy: count the clinics: %w", err)
	}

	err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM tenancy.clinic WHERE kind = 'DEMO' AND status <> 'DELETED'),
		(SELECT count(*) FROM tenancy.clinic WHERE kind = 'REAL' AND status = 'PENDING_SETUP' AND created_at < $1),
		(SELECT count(*) FROM tenancy.provision_step p JOIN tenancy.clinic c USING (clinic_id)
		  WHERE c.kind = 'REAL' AND p.status = 'FAILED'),
		(SELECT count(DISTINCT p.clinic_id) FROM tenancy.provision_step p JOIN tenancy.clinic c USING (clinic_id)
		  WHERE c.kind = 'REAL' AND p.status = 'PENDING' AND p.updated_at < $2),
		(SELECT count(*) FROM tenancy.operator WHERE status = 'ACTIVE'),
		(SELECT count(*) FROM tenancy.console_session WHERE revoked_at IS NULL AND expires_at > $3 AND last_seen_at > $4)`,
		now.Add(-domain.PendingLimit), now.Add(-domain.StuckLimit), now, now.Add(-domain.ConsoleIdleLimit)).
		Scan(&h.DemoClinics, &h.PendingOverLimit, &h.FailedSteps, &h.StuckSetups, &h.Operators, &h.LiveSessions)
	if err != nil {
		return h, fmt.Errorf("tenancy: count the health: %w", err)
	}
	return h, nil
}
