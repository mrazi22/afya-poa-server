package payments

import (
	"embed"
	"io/fs"
)

//go:embed internal/adapters/postgres/migrations/*.sql
var migrationFiles embed.FS

// Migrations returns the module's SQL migrations, with the files at the root of the returned
// filesystem as the migration runner expects. internal/wiring registers it after tenancy and audit, whose
// roles and row-level-security helper its tables use.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationFiles, "internal/adapters/postgres/migrations")
	if err != nil {
		panic(err) // the path is fixed at compile time and checked by the embed directive above
	}
	return sub
}
