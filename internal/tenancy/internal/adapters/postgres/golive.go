package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// GoLive is the console's side of going live. Its pool connects as the console's role.
type GoLive struct {
	Pool   *pgxpool.Pool
	Outbox *outbox.Writer
}

var _ ports.GoLiveStore = (*GoLive)(nil)

// ManualChecks implements ports.GoLiveStore.
func (g *GoLive) ManualChecks(ctx context.Context, clinic ids.ID) ([]domain.ManualCheck, error) {
	rows, err := g.Pool.Query(ctx, `
		SELECT m.key, m.done, m.note, m.evidence, m.recorded_by, coalesce(o.display_name, ''), m.recorded_at
		  FROM tenancy.manual_check m
		  LEFT JOIN tenancy.operator o ON o.operator_id = m.recorded_by
		 WHERE m.clinic_id = $1
		 ORDER BY m.key`, clinic)
	if err != nil {
		return nil, fmt.Errorf("tenancy: read the manual items: %w", err)
	}
	defer rows.Close()
	var out []domain.ManualCheck
	for rows.Next() {
		m := domain.ManualCheck{Clinic: clinic}
		if err := rows.Scan(&m.Key, &m.Done, &m.Note, &m.Evidence, &m.By, &m.ByName, &m.At); err != nil {
			return nil, fmt.Errorf("tenancy: read the manual items: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenancy: read the manual items: %w", err)
	}
	return out, nil
}

// RecordManualCheck implements ports.GoLiveStore.
func (g *GoLive) RecordManualCheck(ctx context.Context, m domain.ManualCheck, record func(ctx context.Context, tx db.DBTX) error) error {
	err := db.InTx(ctx, g.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.manual_check (clinic_id, key, done, note, evidence, recorded_by, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (clinic_id, key) DO UPDATE
			   SET done = EXCLUDED.done, note = EXCLUDED.note, evidence = EXCLUDED.evidence,
			       recorded_by = EXCLUDED.recorded_by, recorded_at = EXCLUDED.recorded_at`,
			m.Clinic, m.Key, m.Done, m.Note, m.Evidence, m.By, m.At); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.manual_check_history (clinic_id, key, done, note, evidence, recorded_by, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			m.Clinic, m.Key, m.Done, m.Note, m.Evidence, m.By, m.At); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23503" && pg.ConstraintName == "manual_check_clinic_id_fkey" {
		return ports.ErrNoClinic
	}
	if err != nil {
		return fmt.Errorf("tenancy: record the manual item: %w", err)
	}
	return nil
}

// Gate implements ports.GoLiveStore.
func (g *GoLive) Gate(ctx context.Context) (domain.Gate, error) {
	return readGate(ctx, g.Pool)
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func readGate(ctx context.Context, q queryRower) (domain.Gate, error) {
	var value string
	var gate domain.Gate
	err := q.QueryRow(ctx, `SELECT value, version, changed_by, changed_at FROM tenancy.platform_setting WHERE key = $1`,
		domain.SettingRealDataAllowed).Scan(&value, &gate.Version, &gate.ChangedBy, &gate.ChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Gate{}, nil // never touched: closed
	}
	if err != nil {
		return domain.Gate{}, fmt.Errorf("tenancy: read the real-data gate: %w", err)
	}
	gate.Open = value == "true" // anything else, including a value nobody understands, is closed
	return gate, nil
}

// PendingRealClinics implements ports.GoLiveStore.
func (g *GoLive) PendingRealClinics(ctx context.Context) ([]domain.ClinicRef, error) {
	rows, err := g.Pool.Query(ctx, `
		SELECT clinic_id, slug, display_name FROM tenancy.clinic
		 WHERE kind = 'REAL' AND status = 'PENDING_SETUP'
		 ORDER BY created_at, clinic_id`)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list the clinics waiting to go live: %w", err)
	}
	defer rows.Close()
	var out []domain.ClinicRef
	for rows.Next() {
		var c domain.ClinicRef
		if err := rows.Scan(&c.ID, &c.Slug, &c.DisplayName); err != nil {
			return nil, fmt.Errorf("tenancy: list the clinics waiting to go live: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenancy: list the clinics waiting to go live: %w", err)
	}
	return out, nil
}

type signoffJSON struct {
	Signer    string `json:"signer"`
	Role      string `json:"role"`
	Reference string `json:"reference"`
	SignedOn  string `json:"signed_on"`
}

func signoffOf(s domain.Signoff) signoffJSON {
	return signoffJSON{Signer: s.Signer, Role: s.Role, Reference: s.Reference, SignedOn: s.SignedOn.Format("2006-01-02")}
}

// SetGate implements ports.GoLiveStore.
func (g *GoLive) SetGate(ctx context.Context, open bool, hosting, consent domain.Signoff, by ids.ID, affected int, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.Gate, error) {
	var gate domain.Gate
	err := db.InTx(ctx, g.Pool, func(tx pgx.Tx) error {
		if open {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM tenancy.clinic WHERE kind = 'REAL' AND status = 'PENDING_SETUP'`).Scan(&n); err != nil {
				return err
			}
			if n != affected {
				return ports.ErrGateStale
			}
		}
		value := "false"
		evidence := []byte("{}")
		if open {
			value = "true"
			var err error
			if evidence, err = json.Marshal(map[string]signoffJSON{"hosting": signoffOf(hosting), "consent": signoffOf(consent)}); err != nil {
				return err
			}
		}
		var version int
		if err := tx.QueryRow(ctx, `
			INSERT INTO tenancy.platform_setting (key, value, version, changed_by, changed_at)
			VALUES ($1, $2, 1, $3, $4)
			ON CONFLICT (key) DO UPDATE
			   SET value = EXCLUDED.value, version = tenancy.platform_setting.version + 1,
			       changed_by = EXCLUDED.changed_by, changed_at = EXCLUDED.changed_at
			RETURNING version`, domain.SettingRealDataAllowed, value, by, now).Scan(&version); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.platform_setting_history (key, version, value, changed_by, changed_at, evidence)
			VALUES ($1, $2, $3, $4, $5, $6)`, domain.SettingRealDataAllowed, version, value, by, now, evidence); err != nil {
			return err
		}
		if err := record(ctx, tx); err != nil {
			return err
		}
		gate = domain.Gate{Open: open, Version: version, ChangedBy: by, ChangedAt: now}
		return nil
	})
	if errors.Is(err, ports.ErrGateStale) {
		return domain.Gate{}, err
	}
	if err != nil {
		return domain.Gate{}, fmt.Errorf("tenancy: change the real-data gate: %w", err)
	}
	return gate, nil
}

// Activate implements ports.GoLiveStore.
func (g *GoLive) Activate(ctx context.Context, clinic ids.ID, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) error {
	if g.Outbox == nil {
		return errors.New("tenancy: the outbox writer is not set")
	}
	err := db.InTx(ctx, g.Pool, func(tx pgx.Tx) error {
		var (
			slug, kind, country, tz string
			status                  domain.Status
		)
		// The row is locked: two presses at once, or a press and an archive, are taken in turn.
		err := tx.QueryRow(ctx, `SELECT slug, kind, status::text, country, timezone FROM tenancy.clinic WHERE clinic_id = $1 FOR UPDATE`, clinic).
			Scan(&slug, &kind, &status, &country, &tz)
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ErrNoClinic
		}
		if err != nil {
			return err
		}
		if status != domain.PendingSetup {
			return ports.ErrNotPending
		}
		if domain.Kind(kind) == domain.Real {
			// Read for share, so closing the gate (an update of that row) waits for a go-live that is
			// already past this point, and a go-live after the close sees it closed.
			var value string
			err := tx.QueryRow(ctx, `SELECT value FROM tenancy.platform_setting WHERE key = $1 FOR SHARE`, domain.SettingRealDataAllowed).Scan(&value)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && value != "true" {
				return ports.ErrGateClosed
			}
			if err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.clinic SET status = 'ACTIVE', activated_at = $2 WHERE clinic_id = $1`, clinic, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor, at)
			VALUES ($1, 'PENDING_SETUP', 'ACTIVE', 'GO_LIVE', $2, $3)`, clinic, actor, now); err != nil {
			return err
		}
		if _, err := g.Outbox.Add(ctx, tx, outbox.Event{ClinicID: clinic, Type: domain.EventClinicActivated, Payload: domain.ClinicActivated{
			ClinicID: clinic, Slug: slug, Kind: domain.Kind(kind), Country: country, Timezone: tz,
		}}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	switch {
	case errors.Is(err, ports.ErrNoClinic), errors.Is(err, ports.ErrNotPending), errors.Is(err, ports.ErrGateClosed):
		return err
	case err != nil:
		return fmt.Errorf("tenancy: take the clinic live: %w", err)
	}
	return nil
}
