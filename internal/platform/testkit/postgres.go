package testkit

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// schemaSeq numbers the scratch schemas made by this process.
var schemaSeq atomic.Int64

// Postgres returns a pool on the test database (TEST_DATABASE_URL) and the name of a schema that
// exists only for this test: it is dropped, with everything in it, when the test ends. The test
// skips itself when TEST_DATABASE_URL is not set, so `go test ./...` works without Docker.
//
// Apply a library's DDL into the schema, for example timers.DDL(schema), before using it.
func Postgres(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; start the stack with `task up` and run `task test:integration`")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to the test database: %v", err)
	}
	// The clock alone is not unique enough: on Windows it ticks every 100 ns, and several tests
	// (in this process and in other packages' processes) can start in the same tick.
	schema := fmt.Sprintf("zt%d_%d_%d", time.Now().UnixNano(), os.Getpid(), schemaSeq.Add(1))
	if _, err := pool.Exec(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		pool.Close()
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
		pool.Close()
	})
	return pool, schema
}

// Exclusive holds a Postgres advisory lock named name until the test ends. Tests in different packages
// run as separate processes against one database, so a test that changes a row that belongs to the
// whole platform (a global setting) must not overlap with another that does; each takes the same lock
// and they go one at a time. It waits for the lock for two minutes and then fails the test.
func Exclusive(t testing.TB, pool *pgxpool.Pool, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("take %s: %v", name, err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, name); err != nil {
		conn.Release()
		t.Fatalf("wait for %s: %v", name, err)
	}
	t.Cleanup(func() {
		bg := context.WithoutCancel(ctx)
		if _, err := conn.Exec(bg, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, name); err != nil {
			conn.Conn().Close(bg) //nolint:errcheck // closing the session releases the lock too
		}
		conn.Release()
	})
}
