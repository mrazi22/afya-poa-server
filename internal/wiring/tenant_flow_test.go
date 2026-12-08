package wiring_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// appPool is a pool of ONE connection whose every session runs as app_role, the way the API's own
// login role would. One connection on purpose: every request below reuses it, as a busy pool would.
func appPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE app_role`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// TestTenantContextEndToEnd runs the request path of the design (D4) against a real table made
// with the helper: the clinic is put in the context, tenant.InTx sets it for the transaction, and
// the row-level-security policy does the rest, on a connection that is reused between requests.
func TestTenantContextEndToEnd(t *testing.T) {
	admin, schema := migratedPool(t)
	app := appPool(t)
	table := fmt.Sprintf(`"%s".note`, schema)
	execAll(t, admin,
		`GRANT USAGE ON SCHEMA "`+schema+`" TO app_role`,
		`CREATE TABLE `+table+` (id uuid PRIMARY KEY, clinic_id uuid NOT NULL, body text NOT NULL)`,
		`SELECT tenancy.enable_clinic_rls('`+table+`')`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON `+table+` TO app_role`,
	)

	a, b := ids.New(), ids.New()
	ctxA, ctxB := tenant.With(context.Background(), a), tenant.With(context.Background(), b)

	write := func(ctx context.Context, clinic ids.ID, body string) error {
		return tenant.InTx(ctx, app, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+table+` (id, clinic_id, body) VALUES ($1, $2, $3)`, ids.New(), clinic, body)
			return err
		})
	}
	read := func(ctx context.Context) (bodies []string) {
		t.Helper()
		err := tenant.InTx(ctx, app, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT body FROM `+table+` ORDER BY body`)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					return err
				}
				bodies = append(bodies, s)
			}
			return rows.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		return bodies
	}

	if err := tenant.VerifyAppRole(context.Background(), app); err != nil {
		t.Fatalf("the application role should be accepted: %v", err)
	}

	if err := write(ctxA, a, "a-1"); err != nil {
		t.Fatal(err)
	}
	if err := write(ctxA, a, "a-2"); err != nil {
		t.Fatal(err)
	}
	if err := write(ctxB, b, "b-1"); err != nil {
		t.Fatal(err)
	}

	if got := fmt.Sprint(read(ctxA)); got != "[a-1 a-2]" {
		t.Errorf("clinic A reads %s, want [a-1 a-2]", got)
	}
	if got := fmt.Sprint(read(ctxB)); got != "[b-1]" {
		t.Errorf("clinic B reads %s, want [b-1]", got)
	}

	t.Run("a clinic cannot write a row for another clinic", func(t *testing.T) {
		if err := write(ctxA, b, "forged"); err == nil {
			t.Error("clinic A wrote a row for clinic B")
		}
	})

	t.Run("a forged or unknown clinic sees nothing", func(t *testing.T) {
		if got := read(tenant.With(context.Background(), ids.New())); len(got) != 0 {
			t.Errorf("an unknown clinic read %v", got)
		}
	})

	t.Run("the reused connection carries no clinic into a request that never set one", func(t *testing.T) {
		// The same single connection just served A and B. A query outside tenant.InTx must see
		// nothing, and must not fail on the empty setting the earlier transactions left behind.
		var n int
		if err := app.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("a query with no clinic set failed instead of returning no rows: %v", err)
		}
		if n != 0 {
			t.Errorf("a query with no clinic set read %d rows", n)
		}
	})

	t.Run("no clinic in the context means nothing runs", func(t *testing.T) {
		err := tenant.InTx(context.Background(), app, func(pgx.Tx) error {
			t.Error("the function ran without a clinic")
			return nil
		})
		if err != tenant.ErrNoTenant {
			t.Errorf("err = %v, want ErrNoTenant", err)
		}
	})

	t.Run("the application role cannot wipe the table", func(t *testing.T) {
		if _, err := app.Exec(context.Background(), `TRUNCATE `+table); err == nil {
			t.Error("app_role could TRUNCATE a clinic table")
		}
		var n int
		if err := admin.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 3 {
			t.Errorf("%d rows left, want 3", n)
		}
	})
}
