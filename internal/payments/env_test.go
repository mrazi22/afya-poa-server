package payments_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/payments"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests run the module against the real migrated database as the API's own role, so row-level security and the
// privileges are in force, with a stand-in for the audit module behind it. They skip without TEST_DATABASE_URL. Tests of the
// schema's own constraints and privileges are in internal/wiring.

var (
	migrateOnce sync.Once
	migrateErr  error
)

type env struct {
	owner *pgxpool.Pool // the database owner, who reads every clinic and cleans up
	app   *pgxpool.Pool // logged in as app_role
	mod   *payments.Module
	svc   *app.Service
	logs  *syncBuffer // what the module said it kept to itself
}

func newEnv(t *testing.T) env {
	t.Helper()
	owner, _ := testkit.Postgres(t) // skips when there is no test database
	dsn := os.Getenv("TEST_DATABASE_URL")
	migrateOnce.Do(func() { migrateErr = db.Migrate(context.Background(), dsn, wiring.Migrations()) })
	if migrateErr != nil {
		t.Fatalf("apply the migrations: %v", migrateErr)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 64
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE app_role`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	logs := &syncBuffer{}
	mod, err := payments.New(payments.Deps{Pool: pool, Facts: txFacts{}, Log: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return env{owner: owner, app: pool, mod: mod, svc: mod.Service(), logs: logs}
}

// clinic returns a clinic id whose rows are removed when the test ends. The history is append-only
// for the API's role, so the cleanup runs as the database owner with the triggers off for its own session.
func (e env) clinic(t *testing.T) ids.ID {
	t.Helper()
	c := ids.New()
	t.Cleanup(func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			t.Errorf("clean up: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, sql := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM payments.payment_event WHERE clinic_id = $1`,
			`DELETE FROM payments.refund WHERE clinic_id = $1`,
			`DELETE FROM payments.receipt WHERE clinic_id = $1`,
			`DELETE FROM payments.receipt_counter WHERE clinic_id = $1`,
			`DELETE FROM payments.clinic_settings WHERE clinic_id = $1`,
			`DELETE FROM payments.provider_callback WHERE clinic_id = $1`,
			`DELETE FROM payments.attempt WHERE clinic_id = $1`,
			`DELETE FROM payments.payment WHERE clinic_id = $1`,
			`DELETE FROM payments.outbox WHERE clinic_id = $1`,
		} {
			var err error
			if sql[:3] == "SET" {
				_, err = tx.Exec(ctx, sql)
			} else {
				_, err = tx.Exec(ctx, sql, c)
			}
			if err != nil {
				t.Errorf("clean up: %s: %v", sql, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("clean up: %v", err)
		}
	})
	return c
}

// as returns a context for who acts in clinic.
func as(clinic ids.ID, kind principal.Kind) context.Context {
	p := principal.Principal{Kind: kind, Clinic: clinic, SessionID: ids.New()}
	if kind != principal.System {
		p.ID = ids.New()
		p.Role = "admin"
	}
	ctx := principal.With(context.Background(), p)
	ctx = principal.WithRequest(ctx, principal.Request{ID: ids.New()})
	return tenant.With(ctx, clinic)
}

// admin is a context for a member of staff acting in clinic, and the staff member's id.
func admin(clinic ids.ID) (context.Context, ids.ID) {
	ctx := as(clinic, principal.Staff)
	p, _ := principal.From(ctx)
	return ctx, p.ID
}

func shillings(t testing.TB, n int64) money.Money {
	t.Helper()
	m, err := money.Shillings(n)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// newPayment makes a payment through the public interface, in a transaction of the caller's own, as Consultation would.
func (e env) newPayment(t *testing.T, clinic ids.ID, due int64) (payment, consult ids.ID) {
	t.Helper()
	consult = ids.New()
	ctx := as(clinic, principal.System)
	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		var err error
		payment, err = e.mod.Payments().CreateForConsult(ctx, tx, payments.CreatePaymentInput{ConsultID: consult, Amount: shillings(t, due)})
		return err
	})
	if err != nil {
		t.Fatalf("create a payment: %v", err)
	}
	return payment, consult
}

// attempt inserts an attempt in the given state, as the database owner (the later steps build the use cases that
// make them; M0 only needs them to exist).
func (e env) attempt(t *testing.T, clinic, payment ids.ID, method, status string, minor int64, code string) ids.ID {
	t.Helper()
	id := ids.New()
	var codeArg, reqArg any
	if code != "" {
		codeArg = code
	}
	if method == "MPESA_STK" && status != "CREATED" {
		reqArg = "ws_CO_" + id.String()
	}
	_, err := e.owner.Exec(context.Background(), `INSERT INTO payments.attempt (id, payment_id, clinic_id, method, status, amount_minor, provider_ref, provider_request_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, payment, clinic, method, status, minor, codeArg, reqArg)
	if err != nil {
		t.Fatalf("insert an attempt: %v", err)
	}
	return id
}

// review makes a typed code in review for the whole amount, which is the usual start of a confirmation.
func (e env) review(t *testing.T, clinic, payment ids.ID, shillings int64, code string) ids.ID {
	return e.attempt(t, clinic, payment, "MPESA_PAYBILL_MANUAL", "IN_REVIEW", shillings*100, code)
}

func (e env) confirm(ctx context.Context, payment, attempt ids.ID, shillingsPaid int64, code string) (app.ConfirmResult, error) {
	amt, _ := money.Shillings(shillingsPaid)
	return e.svc.Confirm(ctx, app.ConfirmInput{PaymentID: payment, AttemptID: attempt, Amount: amt, Code: code})
}

type paymentRow struct {
	Status    string
	PaidMinor int64
	Version   int
	Confirmed bool
}

func (e env) payment(t *testing.T, payment ids.ID) paymentRow {
	t.Helper()
	var r paymentRow
	if err := e.owner.QueryRow(context.Background(), `SELECT status, amount_paid_minor, version, confirmed_at IS NOT NULL FROM payments.payment WHERE id = $1`, payment).
		Scan(&r.Status, &r.PaidMinor, &r.Version, &r.Confirmed); err != nil {
		t.Fatal(err)
	}
	return r
}

func (e env) attemptStatus(t *testing.T, attempt ids.ID) string {
	t.Helper()
	var s string
	if err := e.owner.QueryRow(context.Background(), `SELECT status FROM payments.attempt WHERE id = $1`, attempt).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e env) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.owner.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (e env) outbox(t *testing.T, clinic ids.ID, typ string) int {
	return e.count(t, `SELECT count(*) FROM payments.outbox WHERE clinic_id = $1 AND type = $2`, clinic, typ)
}

// facts counts what the module told its audit recorder, by the probe row txFacts wrote in the same transaction.
func (e env) facts(t *testing.T, clinic ids.ID, kind string) int {
	return e.count(t, `SELECT count(*) FROM payments.payment_event WHERE clinic_id = $1 AND type = $2`, clinic, "fact_"+kind)
}

func (e env) receipts(t *testing.T, clinic ids.ID) []string {
	t.Helper()
	rows, err := e.owner.Query(context.Background(), `SELECT number FROM payments.receipt WHERE clinic_id = $1 ORDER BY number`, clinic)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

var errHandler = errors.New("the consult could not be marked paid")

var _ = time.Now

// txFacts stands in for the audit module (which a module's tests cannot import): it writes a probe row into the
// payment's history in the caller's own transaction, so the tests can see that a recorded fact commits and rolls
// back with the change it describes. The real adapter is tested in internal/wiring.
type txFacts struct{}

var _ payments.Facts = txFacts{}

func (txFacts) PaymentConfirmed(ctx context.Context, q db.DBTX, payment ids.ID) error {
	return probe(ctx, q, `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) SELECT clinic_id, id, 'fact_confirmed', 'system' FROM payments.payment WHERE id = $1`, payment)
}

func (txFacts) PaymentWaived(ctx context.Context, q db.DBTX, payment ids.ID) error {
	return probe(ctx, q, `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) SELECT clinic_id, id, 'fact_waived', 'system' FROM payments.payment WHERE id = $1`, payment)
}

func (txFacts) RefundRequested(ctx context.Context, q db.DBTX, refund ids.ID) error {
	return probe(ctx, q, `INSERT INTO payments.payment_event (clinic_id, payment_id, type, actor) SELECT clinic_id, payment_id, 'fact_refund', 'system' FROM payments.refund WHERE id = $1`, refund)
}

func probe(ctx context.Context, q db.DBTX, sql string, id ids.ID) error {
	tag, err := q.Exec(ctx, sql, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("the fact's subject is not visible in the transaction")
	}
	return nil
}

// syncBuffer is a log destination that several goroutines may write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
