package fake

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

var _ ports.LifecycleStore = (*Store)(nil)

// Suspend implements ports.LifecycleStore.
func (s *Store) Suspend(ctx context.Context, clinic ids.ID, reason domain.Reason, note, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	return s.move(ctx, "Suspend", clinic, note, actor, record, func(k domain.Kind, st domain.Status, r domain.Reason) (domain.Status, domain.Reason, bool) {
		return domain.Suspended, reason, domain.CanSuspend(k, st, r)
	})
}

// Reinstate implements ports.LifecycleStore.
func (s *Store) Reinstate(ctx context.Context, clinic ids.ID, note, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	return s.move(ctx, "Reinstate", clinic, note, actor, record, func(_ domain.Kind, st domain.Status, r domain.Reason) (domain.Status, domain.Reason, bool) {
		return domain.Active, "", domain.CanReinstate(st, r)
	})
}

func (s *Store) move(ctx context.Context, name string, clinic ids.ID, note, actor string, record func(ctx context.Context, tx db.DBTX) error,
	target func(k domain.Kind, s domain.Status, r domain.Reason) (domain.Status, domain.Reason, bool)) (domain.Transition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed(name); err != nil {
		return domain.Transition{}, err
	}
	var out domain.Transition
	err := s.transact(func(b *billing) error {
		c, ok := b.clinics[clinic]
		if !ok {
			return ports.ErrNoClinic
		}
		to, why, allowed := target(c.Kind, c.Status, c.Reason)
		if !allowed {
			return ports.ErrCannotChange
		}
		mode, _ := domain.ModeOf(to, why)
		out = domain.Transition{From: c.Status, To: to, Reason: why, Mode: mode}
		c.Status, c.Reason = to, why
		b.clinics[clinic] = c
		reason := "REINSTATED"
		if to == domain.Suspended {
			reason = string(why)
		}
		b.history = append(b.history, HistoryRow{Clinic: clinic, From: out.From, To: to, Actor: actor, Reason: reason, Note: note})
		b.raise(clinic, domain.EventFor(to), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: to, Reason: why, Mode: mode})
		return record(ctx, nil)
	})
	if err != nil {
		return domain.Transition{}, err
	}
	return out, nil
}
