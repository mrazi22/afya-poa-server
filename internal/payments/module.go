package payments

import (
	"context"
	"errors"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
)

// Deps is what the module needs from outside.
type Deps struct {
	// Pool is the API's connection pool, logged in as a member of app_role. Required.
	Pool db.Beginner
	// Facts records the audit entries of the money's changes. Required: a confirmation that could not be
	// recorded must not happen.
	Facts Facts
	// Clock is the time source. Nil means the system clock.
	Clock clock.Clock
	// Log receives what the module keeps to itself (a transaction it retried). Nil means slog.Default().
	Log *slog.Logger
}

// Module is what internal/wiring builds and what each process mounts. It will expose Routes, Jobs, Subscribers,
// Readiness, Exporter and Eraser as the later steps add them (M1 to M4).
type Module struct {
	svc *app.Service
}

// New returns the module.
func New(d Deps) (*Module, error) {
	if d.Pool == nil {
		return nil, errors.New("payments: Deps.Pool is required")
	}
	if d.Facts == nil {
		return nil, errors.New("payments: Deps.Facts is required, or a confirmation would go unrecorded")
	}
	c := d.Clock
	if c == nil {
		c = clock.System{}
	}
	w, err := outbox.NewWriter("payments", c)
	if err != nil {
		return nil, err
	}
	return &Module{svc: &app.Service{Store: &postgres.Store{Pool: d.Pool}, Outbox: w, Facts: d.Facts, Clock: c, Log: d.Log}}, nil
}

// Payments is what other modules are given to call.
func (m *Module) Payments() Payments { return facade{m.svc} }

// OnPaymentConfirmed registers the handler run inside every confirmation. Consultation calls it once at start-up
// (internal/wiring does it); until then confirmation commits without marking any consult.
func (m *Module) OnPaymentConfirmed(h OnPaymentConfirmed) { m.svc.SetOnConfirmed(h) }

// facade is the public interface over the use cases.
type facade struct{ s *app.Service }

func (f facade) CreateForConsult(ctx context.Context, q db.DBTX, in CreatePaymentInput) (ids.ID, error) {
	return f.s.CreateForConsult(ctx, q, app.CreateInput{ConsultID: in.ConsultID, Amount: in.Amount})
}

func (f facade) StatusForConsult(ctx context.Context, consult ids.ID) (Status, error) {
	return f.s.StatusForConsult(ctx, consult)
}

func (f facade) CancelOpenForConsult(ctx context.Context, q db.DBTX, consult ids.ID, why string) error {
	return f.s.CancelOpenForConsult(ctx, q, consult, why)
}

func (f facade) Waive(ctx context.Context, q db.DBTX, payment ids.ID) error {
	_, err := f.s.Waive(ctx, q, payment)
	return err
}
