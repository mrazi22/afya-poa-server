package wiring

import "github.com/mrazi22/afya-poa-server/internal/platform/db"

// Migrations lists every module's migrations in the order they must run: tenancy first, then
// audit, then identity, then the modules that depend on them. cmd/migrate applies them in this
// order.
//
// A module gets a line here when it gets its first migration: its public package embeds the
// files under internal/adapters/postgres/migrations and exposes them, and this function adds
// db.MigrationSource{Module: "<name>", FS: <module>.Migrations()}. No module has one yet.
func Migrations() []db.MigrationSource { return nil }
