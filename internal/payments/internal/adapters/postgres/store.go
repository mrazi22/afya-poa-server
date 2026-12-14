// Package postgres is Payments' store: the schema "payments", row-level security on every table, and the one
// transaction each use case runs in. Every statement is fixed text with the values as parameters.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// Store implements ports.Store over a pool that logs in as a member of app_role.
type Store struct{ Pool db.Beginner }

var _ ports.Store = (*Store)(nil)

// InTx runs fn in one transaction that belongs to the clinic in ctx.
func (s *Store) InTx(ctx context.Context, fn func(ports.Tx) error) error {
	return tenant.InTx(ctx, s.Pool, func(tx pgx.Tx) error { return fn(&Tx{q: tx}) })
}

// Bind wraps a transaction the caller already has, which must belong to the clinic of the context.
func (s *Store) Bind(q db.DBTX) ports.Tx { return &Tx{q: q} }

// Tx runs the statements inside one transaction.
type Tx struct{ q db.DBTX }

var _ ports.Tx = (*Tx)(nil)

// DB is the transaction itself.
func (t *Tx) DB() db.DBTX { return t.q }

const paymentColumns = `id, clinic_id, consult_id, reference, amount_due_minor, amount_paid_minor, status, confirmed_at, version, created_at`

func scanPayment(row pgx.Row) (domain.Payment, error) {
	var (
		p        domain.Payment
		due, got int64
		status   string
	)
	err := row.Scan(&p.ID, &p.ClinicID, &p.ConsultID, &p.Reference, &due, &got, &status, &p.ConfirmedAt, &p.Version, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Payment{}, ports.ErrNotFound
	}
	if err != nil {
		return domain.Payment{}, fmt.Errorf("payments: read a payment: %w", err)
	}
	if p.Due, err = money.New(due, money.KES); err != nil {
		return domain.Payment{}, fmt.Errorf("payments: payment %s: %w", p.ID, err)
	}
	if p.Paid, err = money.New(got, money.KES); err != nil {
		return domain.Payment{}, fmt.Errorf("payments: payment %s: %w", p.ID, err)
	}
	p.Status = domain.PaymentStatus(status)
	p.CreatedAt = p.CreatedAt.UTC()
	return p, nil
}

// PaymentForUpdate reads a payment and locks its row: every confirmation of it queues up behind this one.
func (t *Tx) PaymentForUpdate(ctx context.Context, id ids.ID) (domain.Payment, error) {
	return scanPayment(t.q.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payments.payment WHERE id = $1 FOR UPDATE`, id))
}

// PaymentByConsultForUpdate reads the consult's payment and locks it.
func (t *Tx) PaymentByConsultForUpdate(ctx context.Context, consult ids.ID) (domain.Payment, error) {
	return scanPayment(t.q.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payments.payment WHERE consult_id = $1 FOR UPDATE`, consult))
}

// PaymentByConsult reads the consult's payment without locking it.
func (t *Tx) PaymentByConsult(ctx context.Context, consult ids.ID) (domain.Payment, error) {
	return scanPayment(t.q.QueryRow(ctx, `SELECT `+paymentColumns+` FROM payments.payment WHERE consult_id = $1`, consult))
}

// InsertPayment adds a payment. A clash on the consult or on the reference is told apart, because the caller
// answers them differently: the first means another request just made the payment, the second asks for a new reference.
func (t *Tx) InsertPayment(ctx context.Context, p domain.Payment) error {
	tag, err := t.q.Exec(ctx, `INSERT INTO payments.payment (id, clinic_id, consult_id, reference, amount_due_minor, amount_paid_minor, status, version, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING`,
		p.ID, p.ClinicID, p.ConsultID, p.Reference, p.Due.Minor(), p.Paid.Minor(), string(p.Status), p.Version, p.CreatedAt)
	if err != nil {
		return fmt.Errorf("payments: add a payment: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var taken bool
	if err := t.q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payments.payment WHERE consult_id = $1)`, p.ConsultID).Scan(&taken); err != nil {
		return fmt.Errorf("payments: add a payment: %w", err)
	}
	if taken {
		return ports.ErrConsultTaken
	}
	return ports.ErrReferenceTaken
}

// SavePayment writes what the use cases change on a payment, if nobody changed it since it was read.
func (t *Tx) SavePayment(ctx context.Context, p *domain.Payment) error {
	var version int
	err := t.q.QueryRow(ctx, `UPDATE payments.payment
SET amount_paid_minor = $3, status = $4, confirmed_at = $5, version = version + 1
WHERE id = $1 AND version = $2 RETURNING version`,
		p.ID, p.Version, p.Paid.Minor(), string(p.Status), p.ConfirmedAt).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrStale
	}
	if err != nil {
		return fmt.Errorf("payments: save a payment: %w", err)
	}
	p.Version = version
	return nil
}

const attemptColumns = `id, payment_id, clinic_id, method, status, amount_minor, provider_request_id, provider_ref, idempotency_key,
decided_by, decided_at, reject_reason, created_at, updated_at, version`

func scanAttempt(row pgx.Row) (domain.Attempt, error) {
	var (
		a                                        domain.Attempt
		method, status                           string
		amount                                   int64
		providerID, code, key, reason, decidedBy *string
	)
	err := row.Scan(&a.ID, &a.PaymentID, &a.ClinicID, &method, &status, &amount, &providerID, &code, &key,
		&decidedBy, &a.DecidedAt, &reason, &a.CreatedAt, &a.UpdatedAt, &a.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Attempt{}, ports.ErrNotFound
	}
	if err != nil {
		return domain.Attempt{}, fmt.Errorf("payments: read an attempt: %w", err)
	}
	if a.Amount, err = money.New(amount, money.KES); err != nil {
		return domain.Attempt{}, fmt.Errorf("payments: attempt %s: %w", a.ID, err)
	}
	a.Method, a.Status = domain.Method(method), domain.AttemptStatus(status)
	a.ProviderID, a.Code, a.Key, a.Reason = deref(providerID), deref(code), deref(key), deref(reason)
	if decidedBy != nil {
		if a.DecidedBy, err = ids.Parse(*decidedBy); err != nil {
			return domain.Attempt{}, fmt.Errorf("payments: attempt %s: %w", a.ID, err)
		}
	}
	a.CreatedAt, a.UpdatedAt = a.CreatedAt.UTC(), a.UpdatedAt.UTC()
	return a, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// text is a string for a nullable text column: empty means NULL.
func text(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// uuid is an id for a nullable uuid column: the zero id means NULL.
func uuid(id ids.ID) any {
	if id.IsZero() {
		return nil
	}
	return id
}

// AttemptForUpdate reads an attempt and locks it. Call it after the payment's lock.
func (t *Tx) AttemptForUpdate(ctx context.Context, id ids.ID) (domain.Attempt, error) {
	return scanAttempt(t.q.QueryRow(ctx, `SELECT `+attemptColumns+` FROM payments.attempt WHERE id = $1 FOR UPDATE`, id))
}

// OpenAttempts lists a payment's attempts that are not final, locked.
func (t *Tx) OpenAttempts(ctx context.Context, payment ids.ID) ([]domain.Attempt, error) {
	rows, err := t.q.Query(ctx, `SELECT `+attemptColumns+` FROM payments.attempt
WHERE payment_id = $1 AND status IN ('CREATED', 'SENT', 'UNRESOLVED', 'IN_REVIEW') ORDER BY created_at, id FOR UPDATE`, payment)
	if err != nil {
		return nil, fmt.Errorf("payments: list attempts: %w", err)
	}
	defer rows.Close()
	var out []domain.Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("payments: list attempts: %w", err)
	}
	return out, nil
}

// InsertAttempt adds an attempt.
func (t *Tx) InsertAttempt(ctx context.Context, a domain.Attempt) error {
	_, err := t.q.Exec(ctx, `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, provider_request_id, provider_ref, idempotency_key, created_at, updated_at, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		a.ID, a.PaymentID, a.ClinicID, string(a.Method), string(a.Status), a.Amount.Minor(),
		text(a.ProviderID), text(a.Code), text(a.Key), a.CreatedAt, a.UpdatedAt, a.Version)
	return attemptErr("add an attempt", err)
}

// SaveAttempt writes what the use cases change on an attempt, if nobody changed it since it was read.
func (t *Tx) SaveAttempt(ctx context.Context, a *domain.Attempt) error {
	var version int
	err := t.q.QueryRow(ctx, `UPDATE payments.attempt
SET status = $3, provider_ref = $4, decided_by = $5, decided_at = $6, reject_reason = $7, updated_at = $8, version = version + 1
WHERE id = $1 AND version = $2 RETURNING version`,
		a.ID, a.Version, string(a.Status), text(a.Code), uuid(a.DecidedBy), a.DecidedAt, text(a.Reason), a.UpdatedAt).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.ErrStale
	}
	if err != nil {
		return attemptErr("save an attempt", err)
	}
	a.Version = version
	return nil
}

// attemptErr turns the unique keys of the attempt table into the errors the use cases name.
func attemptErr(what string, err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		switch pg.ConstraintName {
		case "attempt_provider_ref_uq":
			return ports.ErrCodeInUse
		case "attempt_clinic_idempotency":
			return ports.ErrKeyUsed
		}
	}
	return fmt.Errorf("payments: %s: %w", what, err)
}

// InsertRefund adds a refund request.
func (t *Tx) InsertRefund(ctx context.Context, r domain.Refund) error {
	_, err := t.q.Exec(ctx, `INSERT INTO payments.refund (id, payment_id, clinic_id, attempt_id, amount_minor, reason, status, requested_by, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		r.ID, r.PaymentID, r.ClinicID, uuid(r.AttemptID), r.Amount.Minor(), string(r.Reason), string(r.Status), r.RequestedBy, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("payments: add a refund: %w", err)
	}
	return nil
}

// LiveRefundTotal adds up the payment's refunds that count against what was paid.
func (t *Tx) LiveRefundTotal(ctx context.Context, payment ids.ID) (money.Money, error) {
	var minor int64
	if err := t.q.QueryRow(ctx, `SELECT coalesce(sum(amount_minor), 0)::bigint FROM payments.refund
WHERE payment_id = $1 AND status <> 'REJECTED' AND reason <> 'DUPLICATE'`, payment).Scan(&minor); err != nil {
		return money.Money{}, fmt.Errorf("payments: add up refunds: %w", err)
	}
	return money.New(minor, money.KES)
}

// IssueReceipt numbers and stores a receipt. The counter row is locked by the update, so concurrent confirmations
// of one clinic's payments take their numbers one at a time, and a rollback leaves the counter where it was.
func (t *Tx) IssueReceipt(ctx context.Context, p domain.Payment, now time.Time) (domain.Receipt, error) {
	if _, err := t.q.Exec(ctx, `INSERT INTO payments.clinic_settings (clinic_id, receipt_code) VALUES ($1, $2) ON CONFLICT (clinic_id) DO NOTHING`,
		p.ClinicID, domain.DefaultReceiptCode(p.ClinicID)); err != nil {
		return domain.Receipt{}, fmt.Errorf("payments: settings for a receipt: %w", err)
	}
	var code string
	if err := t.q.QueryRow(ctx, `SELECT receipt_code FROM payments.clinic_settings WHERE clinic_id = $1`, p.ClinicID).Scan(&code); err != nil {
		return domain.Receipt{}, fmt.Errorf("payments: the clinic's receipt code: %w", err)
	}
	if _, err := t.q.Exec(ctx, `INSERT INTO payments.receipt_counter (clinic_id) VALUES ($1) ON CONFLICT (clinic_id) DO NOTHING`, p.ClinicID); err != nil {
		return domain.Receipt{}, fmt.Errorf("payments: the receipt counter: %w", err)
	}
	var serial int64
	if err := t.q.QueryRow(ctx, `UPDATE payments.receipt_counter SET next_number = next_number + 1 WHERE clinic_id = $1 RETURNING next_number - 1`, p.ClinicID).Scan(&serial); err != nil {
		return domain.Receipt{}, fmt.Errorf("payments: take a receipt number: %w", err)
	}
	r := domain.Receipt{ID: ids.New(), PaymentID: p.ID, ClinicID: p.ClinicID, Number: domain.ReceiptNumber(code, now, serial), IssuedAt: now.UTC()}
	if _, err := t.q.Exec(ctx, `INSERT INTO payments.receipt (id, payment_id, clinic_id, number, issued_at) VALUES ($1, $2, $3, $4, $5)`,
		r.ID, r.PaymentID, r.ClinicID, r.Number, r.IssuedAt); err != nil {
		return domain.Receipt{}, fmt.Errorf("payments: store a receipt: %w", err)
	}
	return r, nil
}

// AddEvent appends to the payment's history.
func (t *Tx) AddEvent(ctx context.Context, e ports.Event) error {
	data := []byte(`{}`)
	if len(e.Data) > 0 {
		var err error
		if data, err = json.Marshal(e.Data); err != nil {
			return fmt.Errorf("payments: encode event %s: %w", e.Type, err)
		}
	}
	if _, err := t.q.Exec(ctx, `INSERT INTO payments.payment_event (clinic_id, payment_id, attempt_id, type, actor, data) VALUES ($1, $2, $3, $4, $5, $6)`,
		e.ClinicID, e.PaymentID, uuid(e.AttemptID), e.Type, e.Actor, data); err != nil {
		return fmt.Errorf("payments: record event %s: %w", e.Type, err)
	}
	return nil
}
