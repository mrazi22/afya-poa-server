package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// HealthIn counts inside a transaction the test owns, so the figures cannot be moved by other tests
// that share the database.
func (r *ConsoleReads) HealthIn(ctx context.Context, tx pgx.Tx, now time.Time) (domain.Health, error) {
	return r.health(ctx, tx, now)
}
