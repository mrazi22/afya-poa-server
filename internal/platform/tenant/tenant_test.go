package tenant_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

func TestWithAndFrom(t *testing.T) {
	ctx := context.Background()
	if _, ok := tenant.From(ctx); ok {
		t.Error("an empty context has a clinic")
	}
	if _, ok := tenant.From(tenant.With(ctx, ids.ID{})); ok {
		t.Error("the zero id counts as a clinic")
	}
	clinic := ids.New()
	got, ok := tenant.From(tenant.With(ctx, clinic))
	if !ok || got != clinic {
		t.Errorf("From = %v, %v; want %v, true", got, ok, clinic)
	}
	// A nested context with the zero id clears the clinic, it does not keep the outer one.
	if _, ok := tenant.From(tenant.With(tenant.With(ctx, clinic), ids.ID{})); ok {
		t.Error("With(zero) did not clear the clinic")
	}
}

func TestInTxRefusesWithoutAClinic(t *testing.T) {
	pool, _ := testkit.Postgres(t)
	called := false
	err := tenant.InTx(context.Background(), pool, func(pgx.Tx) error { called = true; return nil })
	if !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("err = %v, want ErrNoTenant", err)
	}
	if called {
		t.Error("the function ran without a clinic")
	}
}

func TestInTxSetsTheClinicForOneTransactionOnly(t *testing.T) {
	pool, _ := testkit.Postgres(t)
	clinic := ids.New()
	ctx := tenant.With(context.Background(), clinic)

	// One connection for everything, as a pool would hand the same one to two requests in a row.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()

	setting := func(q interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}) string {
		var s string
		if err := q.QueryRow(ctx, `SELECT coalesce(current_setting('app.clinic_id', true), '')`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	if got := setting(conn); got != "" {
		t.Fatalf("a fresh connection already has a clinic: %q", got)
	}
	err = tenant.InTx(ctx, conn, func(tx pgx.Tx) error {
		if got := setting(tx); got != clinic.String() {
			return fmt.Errorf("inside the transaction the clinic is %q, want %q", got, clinic)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := setting(conn); got != "" {
		t.Errorf("after the transaction the same connection still has the clinic %q", got)
	}
}

func TestInTxRollsBackAndReturnsTheError(t *testing.T) {
	pool, schema := testkit.Postgres(t)
	ctx := tenant.With(context.Background(), ids.New())
	table := fmt.Sprintf(`"%s".t`, schema)
	if _, err := pool.Exec(ctx, `CREATE TABLE `+table+` (n int)`); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := tenant.InTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO `+table+` VALUES (1)`); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d rows survived a failed transaction", n)
	}
}

func TestInTxDetectsAChangedClinic(t *testing.T) {
	pool, schema := testkit.Postgres(t)
	ctx := tenant.With(context.Background(), ids.New())
	table := fmt.Sprintf(`"%s".t`, schema)
	if _, err := pool.Exec(ctx, `CREATE TABLE `+table+` (n int)`); err != nil {
		t.Fatal(err)
	}
	for name, replacement := range map[string]string{
		"another clinic": ids.New().String(),
		"cleared":        "",
		"not a uuid":     "garbage",
	} {
		t.Run(name, func(t *testing.T) {
			err := tenant.InTx(ctx, pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `INSERT INTO `+table+` VALUES (1)`); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `SELECT set_config('app.clinic_id', $1, true)`, replacement)
				return err
			})
			if !errors.Is(err, tenant.ErrContextChanged) {
				t.Fatalf("err = %v, want ErrContextChanged", err)
			}
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("%d rows survived a transaction whose clinic was changed", n)
			}
		})
	}
}

// The role checks need a role that can be created and dropped, so they run only where the test
// database user may do that (the local and CI databases, where it is a superuser).
func TestVerifyAppRoleRefusesRolesThatSkipRowSecurity(t *testing.T) {
	pool, _ := testkit.Postgres(t)
	ctx := context.Background()

	var super bool
	if err := pool.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil {
		t.Fatal(err)
	}
	if !super {
		t.Skip("the test database user is not a superuser, so it cannot create the roles this test needs")
	}

	// The connection as it is: a superuser.
	if err := tenant.VerifyAppRole(ctx, pool); !errors.Is(err, tenant.ErrUnsafeRole) || !strings.Contains(err.Error(), "superuser") {
		t.Errorf("superuser: err = %v, want ErrUnsafeRole mentioning superuser", err)
	}

	suffix := time.Now().UnixNano()
	cases := []struct {
		name, attrs, want string
	}{
		{"bypassrls", "BYPASSRLS", "BYPASSRLS"},
		{"plain role that is not in app_role", "", "not a member of app_role"},
	}
	for i, c := range cases {
		role := fmt.Sprintf("zt_role_%d_%d", suffix, i)
		if _, err := pool.Exec(ctx, `CREATE ROLE `+role+` NOLOGIN `+c.attrs); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DROP ROLE `+role) })

		t.Run(c.name, func(t *testing.T) {
			conn, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			if _, err := conn.Exec(ctx, `SET ROLE `+role); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), `RESET ROLE`) }()

			err = tenant.VerifyAppRole(ctx, conn)
			if !errors.Is(err, tenant.ErrUnsafeRole) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want ErrUnsafeRole mentioning %q", err, c.want)
			}
		})
	}
}

// Design section 10 lists "any missing-context error" as an alert; the alert is a log line a person can search for.
func TestAMissingOrChangedClinicIsLoggedAsAnAlertWithItsRunbook(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	if err := tenant.InTx(context.Background(), nil, func(pgx.Tx) error { return nil }); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatal(err)
	}
	for _, want := range []string{"level=ERROR", "alert=" + tenant.AlertMissingContext, "docs/runbooks/missing-tenant-context.md"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the missing-clinic line lacks %q: %s", want, logs.String())
		}
	}

	pool, _ := testkit.Postgres(t)
	clinic := ids.New()
	logs.Reset()
	err := tenant.InTx(tenant.With(context.Background(), clinic), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `SELECT set_config('app.clinic_id', $1, true)`, ids.New().String())
		return err
	})
	if !errors.Is(err, tenant.ErrContextChanged) {
		t.Fatal(err)
	}
	for _, want := range []string{"level=ERROR", "alert=" + tenant.AlertContextChanged, clinic.String()} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the changed-clinic line lacks %q: %s", want, logs.String())
		}
	}
	// A call that works says nothing.
	logs.Reset()
	if err := tenant.InTx(tenant.With(context.Background(), clinic), pool, func(pgx.Tx) error { return nil }); err != nil || logs.Len() != 0 {
		t.Errorf("a good call: %v, log %q", err, logs.String())
	}
}
