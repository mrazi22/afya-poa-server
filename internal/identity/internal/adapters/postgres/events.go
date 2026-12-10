package postgres

import (
	"context"
	"errors"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
)

// Events writes Identity's events to its outbox, in the transaction of the change they describe.
type Events struct {
	Writer *outbox.Writer
}

var _ ports.Events = (*Events)(nil)

// Raise implements ports.Events.
func (e *Events) Raise(ctx context.Context, tx db.DBTX, ev ports.Event) error {
	if e.Writer == nil {
		return errors.New("identity: the outbox writer is not set")
	}
	_, err := e.Writer.Add(ctx, tx, outbox.Event{ClinicID: ev.Clinic, Type: ev.Type, Payload: ev.Payload})
	return err
}
