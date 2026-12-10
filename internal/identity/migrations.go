package identity

import (
	"embed"
	"io/fs"
)

//go:embed internal/adapters/postgres/migrations/*.sql
var migrationFiles embed.FS

// Migrations returns the module's SQL migrations, with the files at the root of the returned
// filesystem as the migration runner expects. internal/wiring registers it right after audit: the
// tables use the roles and the row-level-security helper tenancy creates, and every module that
// authorises or signs people in depends on them.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationFiles, "internal/adapters/postgres/migrations")
	if err != nil {
		panic(err) // the path is fixed at compile time and checked by the embed directive above
	}
	return sub
}
