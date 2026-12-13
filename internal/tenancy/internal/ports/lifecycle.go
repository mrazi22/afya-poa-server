package ports

import (
	"context"
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// ErrCannotChange is returned when the clinic is not in a state the action applies to. Nothing was changed.
var ErrCannotChange = errors.New("tenancy: the clinic is not in a state that allows that")

// LifecycleStore moves a clinic in and out of suspension by the operator's decision. Each call is one
// transaction: the clinic row is locked, the status and its history row (with the note) change, the
// event goes to the outbox, and record writes the audit entry, together. If record fails nothing
// happens. It returns ErrNoClinic or ErrCannotChange.
type LifecycleStore interface {
	// Suspend suspends a clinic for cause or incident. The reason is already checked.
	Suspend(ctx context.Context, clinic ids.ID, reason domain.Reason, note, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error)
	// Reinstate returns a clinic suspended for cause or incident to ACTIVE. The billing clock decides
	// again, on its next run, whether it is late.
	Reinstate(ctx context.Context, clinic ids.ID, note, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error)
}
