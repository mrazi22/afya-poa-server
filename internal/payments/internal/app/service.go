// Package app holds Payments' use cases: make a payment for a consult, confirm it, waive it, cancel it, say what
// it is. Each is one database transaction. Confirm is the one function that makes a payment real; every route to
// "paid" ends in it.
package app

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// Errors the use cases return, beyond the domain's and the store's.
var (
	// ErrNoClinic: the context belongs to no clinic.
	ErrNoClinic = errors.New("payments: no clinic in the context")
	// ErrNoActor: nobody is acting, or the actor may not do this.
	ErrNoActor = errors.New("payments: no actor who may do this")
	// ErrAmountChanged: a payment already exists for the consult with another fee.
	ErrAmountChanged = errors.New("payments: the consult already has a payment with another fee")
	// ErrBadReason: a cancellation reason is not a short code.
	ErrBadReason = errors.New("payments: the reason must be a short code of lower-case letters and underscores")
)

// OnConfirmed is what Consultation registers so that "payment confirmed" and "consult PAID" commit together
// (decision PM2). It runs inside the confirming transaction, after the money is counted and the receipt numbered;
// if it fails the whole confirmation rolls back. It is the only place two modules share a transaction.
type OnConfirmed func(ctx context.Context, q db.DBTX, p domain.ConfirmedPayment) error

// Service is the module's use cases.
type Service struct {
	Store  ports.Store
	Outbox *outbox.Writer
	Facts  ports.Facts
	Clock  clock.Clock
	// Rand is where references come from; nil means crypto/rand.
	Rand io.Reader
	Log  *slog.Logger

	mu          sync.RWMutex
	onConfirmed OnConfirmed
}

// SetOnConfirmed registers the handler run inside every confirmation. Call it once at start-up; nil removes it.
func (s *Service) SetOnConfirmed(h OnConfirmed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onConfirmed = h
}

func (s *Service) handler() OnConfirmed {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.onConfirmed
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now().UTC()
	}
	return s.Clock.Now().UTC()
}

func (s *Service) rand() io.Reader {
	if s.Rand == nil {
		return rand.Reader
	}
	return s.Rand
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// actor says who is acting, from the verified context: never from an argument, so a caller cannot forge it. A
// patient may start a payment, an admin or the system may decide one; anything else may do neither.
type actor struct {
	label string // for the history: 'patient', 'admin:<id>', 'system'
	staff ids.ID // the admin's id, for the attempt's decided_by
	kind  principal.Kind
}

func actorOf(ctx context.Context) (actor, error) {
	p, ok := principal.From(ctx)
	if !ok {
		return actor{}, ErrNoActor
	}
	switch p.Kind {
	case principal.Staff:
		if p.ID.IsZero() {
			return actor{}, ErrNoActor
		}
		return actor{label: "admin:" + p.ID.String(), staff: p.ID, kind: p.Kind}, nil
	case principal.System:
		return actor{label: "system", kind: p.Kind}, nil
	case principal.Patient:
		return actor{label: "patient", kind: p.Kind}, nil
	}
	return actor{}, ErrNoActor
}

func (a actor) mayDecide() bool { return a.kind == principal.Staff || a.kind == principal.System }

// CreateInput is what Consultation hands over to have a payment made for a consult.
type CreateInput struct {
	ConsultID ids.ID
	Amount    money.Money
}

// CreateForConsult makes the payment a consult owes, in the caller's transaction (the consult and its payment
// then exist together or not at all). It is safe to repeat: the same consult and the same fee give back the same
// payment, another fee is ErrAmountChanged. The fee must be a whole number of shillings; zero is a follow-up
// that Waive will settle.
func (s *Service) CreateForConsult(ctx context.Context, q db.DBTX, in CreateInput) (ids.ID, error) {
	clinic, ok := tenant.From(ctx)
	if !ok {
		return ids.ID{}, ErrNoClinic
	}
	who, err := actorOf(ctx)
	if err != nil {
		return ids.ID{}, err
	}
	tx := s.Store.Bind(q)
	same := func() (ids.ID, error) {
		existing, err := tx.PaymentByConsult(ctx, in.ConsultID)
		if err != nil {
			return ids.ID{}, err
		}
		if existing.Due != in.Amount {
			return ids.ID{}, ErrAmountChanged
		}
		return existing.ID, nil
	}
	if id, err := same(); err == nil {
		return id, nil
	} else if !errors.Is(err, ports.ErrNotFound) {
		return ids.ID{}, err
	}
	const tries = 5
	for i := 0; i < tries; i++ {
		ref, err := domain.NewReference(s.rand())
		if err != nil {
			return ids.ID{}, err
		}
		p, err := domain.NewPayment(ids.New(), clinic, in.ConsultID, ref, in.Amount, s.now())
		if err != nil {
			return ids.ID{}, err
		}
		switch err := tx.InsertPayment(ctx, p); {
		case err == nil:
			if err := tx.AddEvent(ctx, ports.Event{ClinicID: clinic, PaymentID: p.ID, Type: "created", Actor: who.label,
				Data: map[string]any{"due_minor": p.Due.Minor()}}); err != nil {
				return ids.ID{}, err
			}
			if err := s.emit(ctx, tx, clinic, domain.EventPaymentCreated, domain.PaymentCreatedEvent{
				PaymentID: p.ID, ConsultID: p.ConsultID, Reference: p.Reference, AmountDueMinor: p.Due.Minor(), Currency: string(money.KES),
			}); err != nil {
				return ids.ID{}, err
			}
			return p.ID, nil
		case errors.Is(err, ports.ErrConsultTaken):
			return same() // another request made it a moment ago
		case errors.Is(err, ports.ErrReferenceTaken):
			continue
		default:
			return ids.ID{}, err
		}
	}
	return ids.ID{}, fmt.Errorf("payments: no free reference after %d tries", tries)
}

// emit adds an event to the outbox in the transaction.
func (s *Service) emit(ctx context.Context, tx ports.Tx, clinic ids.ID, typ string, payload any) error {
	if _, err := s.Outbox.Add(ctx, tx.DB(), outbox.Event{ClinicID: clinic, Type: typ, Payload: payload}); err != nil {
		return err
	}
	return nil
}

// retryable says whether a transaction that failed may be tried again: the database chose it as the loser of a
// deadlock or a serialisation clash, or a row was changed between the read and the write.
func retryable(err error) bool {
	if errors.Is(err, ports.ErrStale) {
		return true
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "40P01" || pg.Code == "40001")
}

// inTxWithRetry runs fn in a transaction of its own, again up to three times (with a little jitter) when the
// database picks it as a deadlock victim. The lock order, always payment then attempt then the receipt counter,
// makes that rare; the retry makes it harmless.
func (s *Service) inTxWithRetry(ctx context.Context, fn func(ports.Tx) error) error {
	const tries = 3
	var err error
	for i := 0; i < tries; i++ {
		if err = s.Store.InTx(ctx, fn); err == nil || !retryable(err) {
			return err
		}
		s.log().WarnContext(ctx, "payments: a transaction was retried", "attempt", i+1, "error", err)
		jitter, _ := rand.Int(rand.Reader, big.NewInt(40))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(10+jitter.Int64()) * time.Millisecond):
		}
	}
	return err
}
