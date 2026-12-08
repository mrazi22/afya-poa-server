package db_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
)

func TestMigrateRejectsBadModuleNames(t *testing.T) {
	// The name is checked before any connection is made, so this test needs no database.
	for _, name := range []string{"", "Tenancy", "1tenancy", `a"; drop schema public; --`, "a-b", "a b"} {
		err := db.Migrate(context.Background(), "postgres://unused", []db.MigrationSource{{Module: name, FS: fstest.MapFS{}}})
		if err == nil || !strings.Contains(err.Error(), "not a valid module name") {
			t.Errorf("module name %q: want a 'not a valid module name' error, got %v", name, err)
		}
	}
}

// testDB returns the test database address, or skips the test when none is configured.
func testDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; start the stack with `task up` and run `task test:db`")
	}
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return dsn, conn
}

// moduleNames returns two module names that cannot collide with a real module or another test run,
// and drops their schemas when the test ends.
func moduleNames(t *testing.T, conn *sql.DB) (string, string) {
	t.Helper()
	stamp := time.Now().UnixNano()
	a, b := fmt.Sprintf("zt%d_a", stamp), fmt.Sprintf("zt%d_b", stamp)
	t.Cleanup(func() {
		for _, m := range []string{a, b} {
			conn.Exec(`DROP SCHEMA IF EXISTS "` + m + `" CASCADE`)
		}
	})
	return a, b
}

func exists(t *testing.T, conn *sql.DB, qualified string) bool {
	t.Helper()
	var reg sql.NullString
	if err := conn.QueryRow(`SELECT to_regclass($1)::text`, qualified).Scan(&reg); err != nil {
		t.Fatal(err)
	}
	return reg.Valid
}

func up(sqlText string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("-- +goose Up\n" + sqlText + "\n")}
}

func TestMigrateAppliesModulesInOrderAndKeepsTheirVersionsInTheirOwnSchema(t *testing.T) {
	dsn, conn := testDB(t)
	a, b := moduleNames(t, conn)

	sources := []db.MigrationSource{
		{Module: a, FS: fstest.MapFS{"0001_items.sql": up(fmt.Sprintf(`CREATE TABLE %q.items (id int PRIMARY KEY);`, a))}},
		// This references module a's table, so it only works if a ran first.
		{Module: b, FS: fstest.MapFS{"0001_refs.sql": up(fmt.Sprintf(`CREATE TABLE %q.refs (item int REFERENCES %q.items (id));`, b, a))}},
	}
	if err := db.Migrate(context.Background(), dsn, sources); err != nil {
		t.Fatal(err)
	}

	for _, table := range []string{a + ".items", b + ".refs", a + ".goose_version", b + ".goose_version"} {
		if !exists(t, conn, table) {
			t.Errorf("%s does not exist after migrating", table)
		}
	}
}

func TestMigrateAgainAppliesOnlyWhatIsNew(t *testing.T) {
	dsn, conn := testDB(t)
	a, _ := moduleNames(t, conn)

	files := fstest.MapFS{"0001_items.sql": up(fmt.Sprintf(`CREATE TABLE %q.items (id int PRIMARY KEY);`, a))}
	src := func() []db.MigrationSource { return []db.MigrationSource{{Module: a, FS: files}} }

	if err := db.Migrate(context.Background(), dsn, src()); err != nil {
		t.Fatal(err)
	}
	// Running the same migrations again changes nothing and does not fail on the existing table.
	if err := db.Migrate(context.Background(), dsn, src()); err != nil {
		t.Fatalf("second run: %v", err)
	}

	files["0002_names.sql"] = up(fmt.Sprintf(`ALTER TABLE %q.items ADD COLUMN name text;`, a))
	if err := db.Migrate(context.Background(), dsn, src()); err != nil {
		t.Fatalf("third run with a new file: %v", err)
	}
	var n int
	err := conn.QueryRow(`SELECT count(*) FROM information_schema.columns WHERE table_schema = $1 AND table_name = 'items' AND column_name = 'name'`, a).Scan(&n)
	if err != nil || n != 1 {
		t.Fatalf("column name after the new migration: count=%d err=%v", n, err)
	}
}

func TestMigrateFailureNamesTheModuleAndLeavesNothingHalfApplied(t *testing.T) {
	dsn, conn := testDB(t)
	a, _ := moduleNames(t, conn)

	bad := up(fmt.Sprintf("CREATE TABLE %q.half (id int);\nSELECT 1/0;", a))
	err := db.Migrate(context.Background(), dsn, []db.MigrationSource{{Module: a, FS: fstest.MapFS{"0001_bad.sql": bad}}})
	if err == nil {
		t.Fatal("a migration that divides by zero should fail")
	}
	if !strings.Contains(err.Error(), "module "+a) {
		t.Errorf("error should name the module %s: %v", a, err)
	}
	if exists(t, conn, a+".half") {
		t.Error("the table from the failed migration exists: the migration was not rolled back")
	}
}
