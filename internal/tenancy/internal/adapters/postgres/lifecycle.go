package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

var _ ports.LifecycleStore = (*Billing)(nil)

// Suspend implements ports.LifecycleStore.
func (b *Billing) Suspend(ctx context.Context, clinic ids.ID, reason domain.Reason, note, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	return b.move(ctx, clinic, note, actor, now, record, func(k domain.Kind, s domain.Status, r domain.Reason) (domain.Status, domain.Reason, bool) {
		return domain.Suspended, reason, domain.CanSuspend(k, s, r)
	})
}

// Reinstate implements ports.LifecycleStore.
func (b *Billing) Reinstate(ctx context.Context, clinic ids.ID, note, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error) {
	return b.move(ctx, clinic, note, actor, now, record, func(_ domain.Kind, s domain.Status, r domain.Reason) (domain.Status, domain.Reason, bool) {
		return domain.Active, "", domain.CanReinstate(s, r)
	})
}

// move is the one transaction both use: lock the row, ask whether the move is allowed from where the
// clinic is, then write the status, its history row and note, the event and the audit entry.
func (b *Billing) move(ctx context.Context, clinic ids.ID, note, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error,
	target func(k domain.Kind, s domain.Status, r domain.Reason) (domain.Status, domain.Reason, bool)) (domain.Transition, error) {
	var out domain.Transition
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		var kind, status string
		var reason *string
		err := tx.QueryRow(ctx, `SELECT kind, status::text, status_reason FROM tenancy.clinic WHERE clinic_id = $1 FOR UPDATE`, clinic).Scan(&kind, &status, &reason)
		if errors.Is(err, pgx.ErrNoRows) {
			return ports.ErrNoClinic
		}
		if err != nil {
			return err
		}
		var from domain.Reason
		if reason != nil {
			from = domain.Reason(*reason)
		}
		to, why, ok := target(domain.Kind(kind), domain.Status(status), from)
		if !ok {
			return ports.ErrCannotChange
		}
		mode, _ := domain.ModeOf(to, why)
		var reasonArg any
		if why != "" {
			reasonArg = string(why)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = $3,
			       suspended_at = CASE WHEN $2 = 'SUSPENDED' THEN $4::timestamptz ELSE NULL END
			 WHERE clinic_id = $1`, clinic, string(to), reasonArg, now); err != nil {
			return err
		}
		historyReason := "REINSTATED"
		if to == domain.Suspended {
			historyReason = string(why)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, note, actor, at)
			VALUES ($1, $2::tenancy.clinic_status, $3::tenancy.clinic_status, $4, $5, $6, $7)`, clinic, status, string(to), historyReason, note, actor, now); err != nil {
			return err
		}
		out = domain.Transition{From: domain.Status(status), To: to, Reason: why, Mode: mode}
		if err := b.raise(ctx, tx, clinic, domain.EventFor(to), domain.StatusChangedEvent{ClinicID: clinic, From: out.From, To: to, Reason: why, Mode: mode}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	switch {
	case errors.Is(err, ports.ErrNoClinic), errors.Is(err, ports.ErrCannotChange):
		return domain.Transition{}, err
	case err != nil:
		return domain.Transition{}, fmt.Errorf("tenancy: change the clinic's status: %w", err)
	}
	return out, nil
}
