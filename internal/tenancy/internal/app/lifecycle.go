package app

import (
	"context"
	"errors"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Suspend suspends a REAL clinic for cause or incident. Its mode becomes READ_ONLY: nothing clinical
// changes, billing and export stay open. The note says why and is kept in the clinic's history. A clinic
// suspended for non-payment may be suspended for cause too, which makes it stricter; the billing clock
// never lifts a suspension for cause, and a payment does not.
func (b *Billing) Suspend(ctx context.Context, clinic ids.ID, reason domain.Reason, note string, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	who, err := actor(ctx)
	if err != nil {
		return domain.Transition{}, err
	}
	reason, rerr := domain.CleanSuspendReason(reason)
	note, nerr := domain.CleanLifecycleNote(note)
	if err := joinFields(rerr, nerr); err != nil {
		return domain.Transition{}, err
	}
	return b.lifecycle(func() (domain.Transition, error) {
		return b.Life.Suspend(ctx, clinic, reason, note, who, b.Clock.Now().UTC(), record)
	})
}

// Reinstate brings a clinic suspended for cause or incident back to ACTIVE. The billing clock looks at
// it again on its next run, so a clinic that is also late for payment is not let off.
func (b *Billing) Reinstate(ctx context.Context, clinic ids.ID, note string, record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	who, err := actor(ctx)
	if err != nil {
		return domain.Transition{}, err
	}
	note, err = domain.CleanLifecycleNote(note)
	if err != nil {
		return domain.Transition{}, err
	}
	return b.lifecycle(func() (domain.Transition, error) {
		return b.Life.Reinstate(ctx, clinic, note, who, b.Clock.Now().UTC(), record)
	})
}

func (b *Billing) lifecycle(do func() (domain.Transition, error)) (domain.Transition, error) {
	t, err := do()
	switch {
	case errors.Is(err, ports.ErrNoClinic):
		return domain.Transition{}, ErrNotFound
	case errors.Is(err, ports.ErrCannotChange):
		return domain.Transition{}, ErrWrongState
	}
	return t, err
}

// joinFields merges the field errors of several checks into one ValidationError.
func joinFields(errs ...error) error {
	var fields []domain.FieldError
	for _, err := range errs {
		var v *domain.ValidationError
		if errors.As(err, &v) {
			fields = append(fields, v.Fields...)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return &domain.ValidationError{Fields: fields}
}
