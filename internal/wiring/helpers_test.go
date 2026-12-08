package wiring_test

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

var (
	migrateOnce sync.Once
	migrateErr  error
)

// migratedPool is testkit.Postgres plus the real migrations of every module, applied once per test
// run. The tests of the isolation machinery live here, not in internal/platform, because they need
// the tenancy module's roles and functions and the platform libraries may not import a module.
// Like testkit.Postgres it skips the test when TEST_DATABASE_URL is not set. The returned pool
// connects as the test database's own user (a superuser locally and in CI), and the schema is a
// scratch one that is dropped when the test ends.
func migratedPool(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	pool, schema := testkit.Postgres(t)
	migrateOnce.Do(func() {
		migrateErr = db.Migrate(context.Background(), os.Getenv("TEST_DATABASE_URL"), wiring.Migrations())
	})
	if migrateErr != nil {
		t.Fatalf("apply the migrations: %v", migrateErr)
	}
	return pool, schema
}

// execAll runs each statement in turn and fails the test on the first error.
func execAll(t testing.TB, pool *pgxpool.Pool, statements ...string) {
	t.Helper()
	for _, s := range statements {
		if _, err := pool.Exec(context.Background(), s); err != nil {
			t.Fatalf("%s\n%v", s, err)
		}
	}
}
