package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Console is the console's side of the registry. The pool connects as the console's role (a member
// of console_role): full rights in the tenancy schema, nothing on a clinical table.
type Console struct {
	Pool   *pgxpool.Pool
	Outbox *outbox.Writer
}

var _ ports.Console = (*Console)(nil)

// Create implements ports.Console.
func (c *Console) Create(ctx context.Context, cl domain.Clinic, actor string) (bool, error) {
	created := false
	err := db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO tenancy.clinic (clinic_id, slug, kind, status, legal_name, display_name, address, public_phone,
			                            contact_email, owner_email, country, timezone, facility_reg_no, tax_pin, created_at)
			VALUES ($1, $2, $3, $4::tenancy.clinic_status, $5, $6, nullif($7, ''), nullif($8, ''),
			        nullif($9, ''), nullif($10, ''), $11, $12, nullif($13, ''), nullif($14, ''), $15)
			ON CONFLICT DO NOTHING`,
			cl.ID, cl.Slug.String(), cl.Kind, cl.Status, cl.LegalName, cl.DisplayName, cl.Address, cl.PublicPhone,
			cl.ContactEmail, cl.OwnerEmail, cl.Country, cl.Timezone, cl.FacilityReg, cl.TaxPIN, cl.CreatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Nothing was inserted: the id or the address is already there. No conflict target is named
			// on purpose: two callers making the same clinic at once collide on the address, not the id,
			// and that must read as "the same request again", not "address taken". If no clinic has
			// this id, the address belongs to another clinic.
			have, err := scanClinic(tx.QueryRow(ctx, `SELECT `+clinicColumns+` FROM tenancy.clinic WHERE clinic_id = $1`, cl.ID), nil)
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrSlugTaken
			}
			if err != nil {
				return err
			}
			if have.Slug != cl.Slug || have.Kind != cl.Kind || have.LegalName != cl.LegalName || have.DisplayName != cl.DisplayName {
				return ports.ErrIdempotencyMismatch
			}
			return nil
		}
		created = true
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor)
			VALUES ($1, NULL, $2::tenancy.clinic_status, 'CREATED', $3)`, cl.ID, cl.Status, actor); err != nil {
			return err
		}
		for _, step := range domain.Steps {
			status := domain.StepPending
			if step == domain.StepRegistry {
				status = domain.StepDone // the row that was just inserted is that step
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tenancy.provision_step (clinic_id, step, status) VALUES ($1, $2, $3)`,
				cl.ID, step, status); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, translate(err)
	}
	return created, nil
}

// translate turns the database's refusals of an address into the domain's errors.
func translate(err error) error {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	switch {
	case pg.ConstraintName == "clinic_slug_key" && pg.Code == "23505":
		return domain.ErrSlugTaken
	case pg.ConstraintName == "clinic_slug_reserved":
		return domain.ErrSlugReserved
	}
	return err
}

// Find implements ports.Console.
func (c *Console) Find(ctx context.Context, id ids.ID) (domain.Clinic, bool, error) {
	var owner string
	cl, err := scanClinic(c.Pool.QueryRow(ctx, `SELECT `+clinicColumns+`, coalesce(owner_email, '')
		FROM tenancy.clinic WHERE clinic_id = $1`, id), &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Clinic{}, false, nil
	}
	if err != nil {
		return domain.Clinic{}, false, fmt.Errorf("tenancy: read clinic: %w", err)
	}
	cl.OwnerEmail = owner
	return cl, true, nil
}

// Steps implements ports.Console.
func (c *Console) Steps(ctx context.Context, id ids.ID) ([]domain.StepState, error) {
	rows, err := c.Pool.Query(ctx, `
		SELECT step, status, attempts, coalesce(last_error, ''), updated_at
		  FROM tenancy.provision_step WHERE clinic_id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("tenancy: read steps: %w", err)
	}
	defer rows.Close()
	var out []domain.StepState
	for rows.Next() {
		var s domain.StepState
		if err := rows.Scan(&s.Step, &s.Status, &s.Attempts, &s.LastError, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("tenancy: read steps: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenancy: read steps: %w", err)
	}
	// The saga's order, not the table's. A step this code does not know goes last.
	slices.SortStableFunc(out, func(a, b domain.StepState) int { return stepIndex(a.Step) - stepIndex(b.Step) })
	return out, nil
}

func stepIndex(s domain.Step) int {
	if i := slices.Index(domain.Steps, s); i >= 0 {
		return i
	}
	return len(domain.Steps)
}

// EnsureSteps implements ports.Console.
func (c *Console) EnsureSteps(ctx context.Context, id ids.ID, steps []domain.Step) error {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = string(s)
	}
	_, err := c.Pool.Exec(ctx, `
		INSERT INTO tenancy.provision_step (clinic_id, step, status)
		SELECT $1, s, 'PENDING' FROM unnest($2::text[]) AS s
		ON CONFLICT (clinic_id, step) DO NOTHING`, id, names)
	if err != nil {
		return fmt.Errorf("tenancy: add steps: %w", err)
	}
	return nil
}

// markDone marks a step done and says whether this call is the one that did it: the row changes
// only when it was not done already, so of two calls at once exactly one gets true.
func markDone(ctx context.Context, tx pgx.Tx, id ids.ID, step domain.Step) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO tenancy.provision_step (clinic_id, step, status, attempts, last_error, updated_at)
		VALUES ($1, $2, 'DONE', 1, NULL, now())
		ON CONFLICT (clinic_id, step) DO UPDATE
		   SET status = 'DONE', last_error = NULL, attempts = tenancy.provision_step.attempts + 1, updated_at = now()
		 WHERE tenancy.provision_step.status <> 'DONE'`, id, step)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Finish implements ports.Console.
func (c *Console) Finish(ctx context.Context, id ids.ID, step domain.Step) error {
	return db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		_, err := markDone(ctx, tx, id, step)
		return err
	})
}

// FinishKey implements ports.Console.
func (c *Console) FinishKey(ctx context.Context, id ids.ID, version int) error {
	return db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.clinic_key (clinic_id, version, status) VALUES ($1, $2, 'ACTIVE')
			ON CONFLICT (clinic_id, version) DO NOTHING`, id, version); err != nil {
			return err
		}
		_, err := markDone(ctx, tx, id, domain.StepKey)
		return err
	})
}

// FinishIdentity implements ports.Console.
func (c *Console) FinishIdentity(ctx context.Context, id ids.ID) error {
	return db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tenancy.clinic SET owner_email = NULL WHERE clinic_id = $1`, id); err != nil {
			return err
		}
		_, err := markDone(ctx, tx, id, domain.StepIdentity)
		return err
	})
}

// FinishAnnounce implements ports.Console.
func (c *Console) FinishAnnounce(ctx context.Context, id ids.ID, ev domain.ClinicCreated) error {
	if c.Outbox == nil {
		return errors.New("tenancy: the outbox writer is not set")
	}
	return db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		first, err := markDone(ctx, tx, id, domain.StepAnnounce)
		if err != nil || !first {
			return err
		}
		_, err = c.Outbox.Add(ctx, tx, outbox.Event{ClinicID: id, Type: domain.EventClinicCreated, Payload: ev})
		return err
	})
}

// Fail implements ports.Console.
func (c *Console) Fail(ctx context.Context, id ids.ID, step domain.Step, what string) error {
	what = domain.ShortError(what)
	_, err := c.Pool.Exec(ctx, `
		INSERT INTO tenancy.provision_step (clinic_id, step, status, attempts, last_error, updated_at)
		VALUES ($1, $2, 'FAILED', 1, $3, now())
		ON CONFLICT (clinic_id, step) DO UPDATE
		   SET status = 'FAILED', last_error = EXCLUDED.last_error, attempts = tenancy.provision_step.attempts + 1, updated_at = now()
		 WHERE tenancy.provision_step.status <> 'DONE'`, id, step, what)
	if err != nil {
		return fmt.Errorf("tenancy: record a failed step: %w", err)
	}
	return nil
}
