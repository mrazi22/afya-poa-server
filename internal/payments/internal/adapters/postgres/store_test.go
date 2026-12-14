package postgres_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

var (
	migrateOnce sync.Once
	migrateErr  error
)

// newStore returns the store over a pool that logs in as app_role, a clinic whose rows are removed when the test
// ends, and a context for that clinic. These tests are about what the store promises its callers: what it maps a
// database refusal to, and that a stale write is refused. The money rules are tested in internal/payments.
func newStore(t *testing.T) (*postgres.Store, context.Context, ids.ID) {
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
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE app_role`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	clinic := ids.New()
	t.Cleanup(func() {
		ctx := context.Background()
		tx, err := owner.Begin(ctx)
		if err != nil {
			t.Errorf("clean up: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Errorf("clean up: %v", err)
			return
		}
		for _, table := range []string{"payment_event", "refund", "receipt", "receipt_counter", "clinic_settings", "attempt", "payment"} {
			if _, err := tx.Exec(ctx, `DELETE FROM payments.`+table+` WHERE clinic_id = $1`, clinic); err != nil {
				t.Errorf("clean up %s: %v", table, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("clean up: %v", err)
		}
	})
	return &postgres.Store{Pool: pool}, tenant.With(context.Background(), clinic), clinic
}

func kes(t *testing.T, shillings int64) money.Money {
	t.Helper()
	m, err := money.Shillings(shillings)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newPayment(t *testing.T, clinic ids.ID, reference string) domain.Payment {
	t.Helper()
	p, err := domain.NewPayment(ids.New(), clinic, ids.New(), reference, kes(t, 1000), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newAttempt(t *testing.T, p domain.Payment, method domain.Method, status domain.AttemptStatus) domain.Attempt {
	t.Helper()
	now := time.Now().UTC()
	return domain.Attempt{ID: ids.New(), PaymentID: p.ID, ClinicID: p.ClinicID, Method: method, Status: status, Amount: kes(t, 1000), CreatedAt: now, UpdatedAt: now, Version: 1}
}

func TestTheStoreTellsAConsultThatIsTakenFromAReferenceThatIsTaken(t *testing.T) {
	s, ctx, clinic := newStore(t)
	first := newPayment(t, clinic, "AP234567")
	err := s.InTx(ctx, func(tx ports.Tx) error {
		if err := tx.InsertPayment(ctx, first); err != nil {
			return err
		}
		same := newPayment(t, clinic, "AP345678")
		same.ConsultID = first.ConsultID
		if err := tx.InsertPayment(ctx, same); !errors.Is(err, ports.ErrConsultTaken) {
			t.Errorf("the same consult: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.InTx(ctx, func(tx ports.Tx) error {
		if err := tx.InsertPayment(ctx, newPayment(t, clinic, "AP234567")); !errors.Is(err, ports.ErrReferenceTaken) {
			t.Errorf("the same reference: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAStaleWriteIsRefusedAndAFreshOneBumpsTheVersion(t *testing.T) {
	s, ctx, clinic := newStore(t)
	p := newPayment(t, clinic, "AP234567")
	a := newAttempt(t, p, domain.MpesaPaybill, domain.AttemptInReview)
	err := s.InTx(ctx, func(tx ports.Tx) error {
		if err := tx.InsertPayment(ctx, p); err != nil {
			return err
		}
		return tx.InsertAttempt(ctx, a)
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.InTx(ctx, func(tx ports.Tx) error {
		mine, err := tx.PaymentForUpdate(ctx, p.ID)
		if err != nil {
			return err
		}
		stale := mine // a copy read at the same version
		mine.Status = domain.PaymentPendingReview
		if err := tx.SavePayment(ctx, &mine); err != nil || mine.Version != 2 {
			t.Errorf("a fresh save: version %d, %v", mine.Version, err)
		}
		if err := tx.SavePayment(ctx, &stale); !errors.Is(err, ports.ErrStale) {
			t.Errorf("a stale payment: %v", err)
		}
		att, err := tx.AttemptForUpdate(ctx, a.ID)
		if err != nil {
			return err
		}
		old := att
		att.Status, att.UpdatedAt = domain.AttemptRejected, time.Now().UTC()
		if err := tx.SaveAttempt(ctx, &att); err != nil || att.Version != 2 {
			t.Errorf("a fresh attempt save: version %d, %v", att.Version, err)
		}
		if err := tx.SaveAttempt(ctx, &old); !errors.Is(err, ports.ErrStale) {
			t.Errorf("a stale attempt: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTheStoreMapsAReusedCodeAndAReusedKeyToTheirOwnErrors(t *testing.T) {
	s, ctx, clinic := newStore(t)
	p1, p2 := newPayment(t, clinic, "AP234567"), newPayment(t, clinic, "AP345678")
	err := s.InTx(ctx, func(tx ports.Tx) error {
		for _, p := range []domain.Payment{p1, p2} {
			if err := tx.InsertPayment(ctx, p); err != nil {
				return err
			}
		}
		first := newAttempt(t, p1, domain.MpesaPaybill, domain.AttemptSucceeded)
		first.Code = "QGH7K2L9XP"
		if err := tx.InsertAttempt(ctx, first); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.InTx(ctx, func(tx ports.Tx) error {
		second := newAttempt(t, p2, domain.MpesaPaybill, domain.AttemptSucceeded)
		second.Code = "QGH7K2L9XP"
		if err := tx.InsertAttempt(ctx, second); !errors.Is(err, ports.ErrCodeInUse) {
			t.Errorf("a reused code: %v", err)
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
	err = s.InTx(ctx, func(tx ports.Tx) error {
		one := newAttempt(t, p2, domain.MpesaSTK, domain.AttemptFailed)
		one.Key = "key-1"
		if err := tx.InsertAttempt(ctx, one); err != nil {
			return err
		}
		two := newAttempt(t, p2, domain.MpesaSTK, domain.AttemptFailed)
		two.Key = "key-1"
		if err := tx.InsertAttempt(ctx, two); !errors.Is(err, ports.ErrKeyUsed) {
			t.Errorf("a reused key: %v", err)
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
}

var errRollback = errors.New("roll back")

func TestAPaymentOfAnotherClinicIsNotFound(t *testing.T) {
	s, ctx, clinic := newStore(t)
	p := newPayment(t, clinic, "AP234567")
	if err := s.InTx(ctx, func(tx ports.Tx) error { return tx.InsertPayment(ctx, p) }); err != nil {
		t.Fatal(err)
	}
	other := tenant.With(context.Background(), ids.New())
	err := s.InTx(other, func(tx ports.Tx) error {
		_, err := tx.PaymentForUpdate(other, p.ID)
		return err
	})
	if !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("another clinic's payment: %v", err)
	}
	if err := s.InTx(context.Background(), func(ports.Tx) error { return nil }); err == nil {
		t.Error("a transaction with no clinic was accepted")
	}
}
