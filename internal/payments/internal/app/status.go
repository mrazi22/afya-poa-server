package app

import (
	"context"
	"errors"
	"regexp"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// Status is what a payment looks like from outside.
type Status struct {
	PaymentID ids.ID
	Status    domain.PaymentStatus
	Reference string
	Due       money.Money
	Paid      money.Money
}

// StatusForConsult says where a consult's payment stands. It reads in a transaction of its own, in the clinic of
// the context.
func (s *Service) StatusForConsult(ctx context.Context, consult ids.ID) (Status, error) {
	var out Status
	err := s.Store.InTx(ctx, func(tx ports.Tx) error {
		p, err := tx.PaymentByConsult(ctx, consult)
		if err != nil {
			return err
		}
		out = Status{PaymentID: p.ID, Status: p.Status, Reference: p.Reference, Due: p.Due, Paid: p.Paid}
		return nil
	})
	return out, err
}

var reasonCode = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)

// CancelOpenForConsult cancels the consult's payment when the consult expired or was abandoned, in the caller's
// transaction: the payment and every attempt that has not finished and can still be called off are cancelled. A
// prompt that is UNRESOLVED stays as it is, because money may be on its way; if it arrives later the payment, being
// cancelled, takes none of it and the caller stores it as an orphan. A consult with no payment, or one already
// confirmed or cancelled, is left alone. why is a short code, not text.
func (s *Service) CancelOpenForConsult(ctx context.Context, q db.DBTX, consult ids.ID, why string) error {
	if !reasonCode.MatchString(why) {
		return ErrBadReason
	}
	who, err := actorOf(ctx)
	if err != nil {
		return err
	}
	tx := s.Store.Bind(q)
	p, err := tx.PaymentByConsultForUpdate(ctx, consult)
	if err != nil {
		if errors.Is(err, ports.ErrNotFound) {
			return nil
		}
		return err
	}
	if p.Status.Final() {
		return nil
	}
	open, err := tx.OpenAttempts(ctx, p.ID)
	if err != nil {
		return err
	}
	now := s.now()
	for _, a := range open {
		if !a.CanMoveTo(domain.AttemptCancelled) {
			continue
		}
		a.Status, a.UpdatedAt = domain.AttemptCancelled, now
		if err := tx.SaveAttempt(ctx, &a); err != nil {
			return err
		}
		if err := tx.AddEvent(ctx, ports.Event{ClinicID: p.ClinicID, PaymentID: p.ID, AttemptID: a.ID, Type: "attempt_cancelled", Actor: who.label,
			Data: map[string]any{"reason": why}}); err != nil {
			return err
		}
	}
	p.Status = domain.PaymentCancelled
	if err := tx.SavePayment(ctx, &p); err != nil {
		return err
	}
	return tx.AddEvent(ctx, ports.Event{ClinicID: p.ClinicID, PaymentID: p.ID, Type: "cancelled", Actor: who.label, Data: map[string]any{"reason": why}})
}
