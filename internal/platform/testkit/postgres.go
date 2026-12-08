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
