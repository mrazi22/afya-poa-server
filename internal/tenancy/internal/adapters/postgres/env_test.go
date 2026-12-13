package postgres_test

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

var (
	migrateOnce sync.Once
	migrateErr  error
)

// env is the real database seen three ways: as its owner (a superuser locally and in CI, for setup
// and for looking at what is really there), as the API's role and as the console's role.
type env struct {
	owner   *pgxpool.Pool
	app     *pgxpool.Pool
	console *pgxpool.Pool
}

func newEnv(t *testing.T) env {
	t.Helper()
	owner, _ := testkit.Postgres(t) // skips when there is no test database
	dsn := os.Getenv("TEST_DATABASE_URL")
	migrateOnce.Do(func() { migrateErr = db.Migrate(context.Background(), dsn, wiring.Migrations()) })
	if migrateErr != nil {
		t.Fatalf("apply the migrations: %v", migrateErr)
	}
	as := func(role string) *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 20
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+role)
			return err
		}
		p, err := pgxpool.NewWithConfig(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}
	return env{owner: owner, app: as("app_role"), console: as("console_role")}
}

func (e env) reader() *postgres.Reader { return &postgres.Reader{Pool: e.app} }

func (e env) consoleStore(t *testing.T) *postgres.Console {
	t.Helper()
	w, err := outbox.NewWriter("tenancy", clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	return &postgres.Console{Pool: e.console, Outbox: w}
}

// clean removes the clinics' rows when the test ends. The history is append-only and its triggers
// refuse a delete, so the owner turns triggers off for this one transaction, as the audit tests do.
func (e env) clean(t *testing.T, clinics ...ids.ID) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			t.Errorf("cleanup: %v", err)
			return
		}
		for _, c := range clinics {
			for _, table := range []string{"tenancy.export_part", "tenancy.export_bundle", "tenancy.erasure", "tenancy.invoice_milestone", "tenancy.credit_note", "tenancy.invoice_payment", "tenancy.invoice_line", "tenancy.invoice",
				"tenancy.subscription_item", "tenancy.billing_account", "tenancy.manual_check_history", "tenancy.manual_check", "tenancy.status_history", "tenancy.provision_step", "tenancy.clinic_key", "tenancy.outbox", "tenancy.clinic"} {
				if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE clinic_id = $1`, c); err != nil {
					t.Errorf("cleanup %s: %v", table, err)
				}
			}
		}
		// What billing tests made that belongs to no clinic: their plans, and the numbers they used (in
		// years no real clock reaches).
		for _, sql := range []string{`DELETE FROM tenancy.plan WHERE name LIKE 'test-pg-%'`, `DELETE FROM tenancy.invoice_counter WHERE year >= 2100`} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
}

// clinic builds a valid new clinic with a slug no other test uses.
func clinic(t *testing.T, name string) domain.Clinic {
	t.Helper()
	id := ids.New()
	c, err := domain.NewClinic{
		ID: id, Slug: name + "-" + id.String()[24:], Kind: domain.Real, LegalName: "Mercy Medical Services Ltd",
		DisplayName: "Mercy Clinic", OwnerEmail: "owner@mercy.example", PublicPhone: "0722 000 000",
		Address: "Moi Avenue, Nairobi", FacilityReg: "FR-123", TaxPIN: "P000000000A", ContactEmail: "info@mercy.example",
	}.New(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return c
}
