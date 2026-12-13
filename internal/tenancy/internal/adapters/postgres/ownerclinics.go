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

// OwnerClinics reads the clinic of the context for the owner's routes. Its pool connects as the API's role, so
// the row it can read is the clinic's own, without the owner's address.
type OwnerClinics struct {
	Pool *pgxpool.Pool
}

var _ ports.ClinicFinder = (*OwnerClinics)(nil)

// Find implements ports.ClinicFinder.
func (o *OwnerClinics) Find(ctx context.Context, id ids.ID) (domain.Clinic, bool, error) {
	var c domain.Clinic
	found := true
	err := tenant.InTx(ctx, o.Pool, func(tx pgx.Tx) error {
		var err error
		c, err = scanClinic(tx.QueryRow(ctx, `SELECT `+clinicColumns+` FROM tenancy.clinic WHERE clinic_id = $1`, id), nil)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false
			return nil
		}
		return err
	})
	if err != nil {
		return domain.Clinic{}, false, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	return c, found, nil
}
