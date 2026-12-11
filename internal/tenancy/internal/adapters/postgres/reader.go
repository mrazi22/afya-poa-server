// Package postgres is the tenancy module's database adapter: the API's read side, which runs as the
// API's role and sees one clinic at a time, and the console's side, which runs as the console's role.
package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Reader is the API's side of the registry. The pool connects as the API's role (a member of
// app_role): it can see the clinic of the transaction's context and no other, except through
// tenancy.resolve_slug.
type Reader struct {
	Pool *pgxpool.Pool
}

var _ ports.Reader = (*Reader)(nil)

// Resolve implements ports.Reader.
func (r *Reader) Resolve(ctx context.Context, slug domain.Slug) (ports.Resolved, bool, error) {
	var out ports.Resolved
	err := r.Pool.QueryRow(ctx, `
		SELECT clinic_id, kind, status::text, display_name, coalesce(public_phone, '')
		  FROM tenancy.resolve_slug($1)`, slug.String()).
		Scan(&out.ID, &out.Kind, &out.Status, &out.DisplayName, &out.PublicPhone)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.Resolved{}, false, nil
	}
	if err != nil {
		return ports.Resolved{}, false, fmt.Errorf("tenancy: resolve slug: %w", err)
	}
	return out, true, nil
}

// clinicColumns are what the API's role may read of a clinic. The owner's address is not among them.
const clinicColumns = `clinic_id, slug, kind, status::text, coalesce(status_reason, ''), legal_name, display_name,
	coalesce(address, ''), coalesce(public_phone, ''), coalesce(contact_email, ''), country, timezone,
	coalesce(facility_reg_no, ''), coalesce(tax_pin, ''), created_at`

func scanClinic(row pgx.Row, owner *string) (domain.Clinic, error) {
	var c domain.Clinic
	dest := []any{&c.ID, &c.Slug, &c.Kind, &c.Status, &c.Reason, &c.LegalName, &c.DisplayName,
		&c.Address, &c.PublicPhone, &c.ContactEmail, &c.Country, &c.Timezone, &c.FacilityReg, &c.TaxPIN, &c.CreatedAt}
	if owner != nil {
		dest = append(dest, owner)
	}
	if err := row.Scan(dest...); err != nil {
		return domain.Clinic{}, err
	}
	return c, nil
}

// Clinic implements ports.Reader.
func (r *Reader) Clinic(ctx context.Context, id ids.ID) (domain.Clinic, bool, error) {
	var c domain.Clinic
	found := false
	err := tenant.InTx(tenant.With(ctx, id), r.Pool, func(tx pgx.Tx) error {
		var err error
		c, err = scanClinic(tx.QueryRow(ctx, `SELECT `+clinicColumns+` FROM tenancy.clinic WHERE clinic_id = $1`, id), nil)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		return domain.Clinic{}, false, fmt.Errorf("tenancy: read clinic: %w", err)
	}
	return c, found, nil
}

// Keys implements ports.Reader.
func (r *Reader) Keys(ctx context.Context, id ids.ID) ([]ports.KeyRecord, error) {
	var out []ports.KeyRecord
	err := tenant.InTx(tenant.With(ctx, id), r.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT version, status FROM tenancy.clinic_key WHERE clinic_id = $1 ORDER BY version DESC`, id)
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
	if err != nil {
		return nil, fmt.Errorf("tenancy: read keys: %w", err)
	}
	return out, nil
}
