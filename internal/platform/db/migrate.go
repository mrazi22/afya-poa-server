package db

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"regexp"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"

	// Registers the "pgx" driver for database/sql.
	_ "github.com/jackc/pgx/v5/stdlib"
)

// MigrationSource is one module's migrations: plain .sql files at the root of FS, named so that
// they sort in the order they run (0001_create_tables.sql, 0002_add_index.sql, ...).
type MigrationSource struct {
	// Module is the module's name. It is also the name of the Postgres schema the module owns,
	// and the migrations' bookkeeping lives inside that schema, so dropping the schema removes
	// the module completely.
	Module string
	FS     fs.FS
}

// moduleName is the only shape allowed for a module name: it ends up quoted in SQL.
var moduleName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Ident checks that name is a legal schema name (lowercase letters, digits and underscores, starting
// with a letter) and returns it double-quoted, ready to put in SQL. The shared libraries that
// create tables in a module's schema use it, so a schema name can never inject SQL.
func Ident(name string) (string, error) {
	if !moduleName.MatchString(name) {
		return "", fmt.Errorf("%q is not a valid schema name (lowercase letters, digits and underscores)", name)
	}
	return `"` + name + `"`, nil
}

// Migrate applies every pending migration of every source, in the order the sources are given
// (the caller lists tenancy first, then whatever depends on it). Each module's schema is created
// if it is missing, and each module keeps its own version table, <module>.goose_version.
//
// Each migration runs in one transaction, so a failing one leaves nothing half applied. A
// database-wide advisory lock stops two runners (for example two deploys) from migrating at once.
// Migrations only go forward: there is no down step, and removing a column is done the slow way
// (stop using it, release, then drop it in a later migration).
func Migrate(ctx context.Context, dsn string, sources []MigrationSource) error {
	for _, s := range sources {
		if !moduleName.MatchString(s.Module) {
			return fmt.Errorf("migrate: %q is not a valid module name (lowercase letters, digits and underscores)", s.Module)
		}
	}

	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("migrate: open database: %w", err)
	}
	defer conn.Close()
	if err := conn.PingContext(ctx); err != nil {
		return fmt.Errorf("migrate: reach database: %w", err)
	}

	for _, s := range sources {
		if err := migrateModule(ctx, conn, s); err != nil {
			return fmt.Errorf("migrate: module %s: %w", s.Module, err)
		}
	}
	return nil
}

func migrateModule(ctx context.Context, conn *sql.DB, s MigrationSource) error {
	if _, err := conn.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS "`+s.Module+`"`); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, conn, s.FS,
		goose.WithTableName(s.Module+".goose_version"),
		goose.WithSessionLocker(locker),
	)
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}
