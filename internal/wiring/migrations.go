package wiring

import (
	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/payments"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

// Migrations lists every module's migrations in the order they must run: tenancy first (it creates
// the database roles and the row-level-security helpers every other module's tables use), then
// audit, then identity, then the modules that depend on them. cmd/migrate applies them in this
// order, and tools/rlslint checks the result.
//
// A module gets a line here when it gets its first migration: its public package embeds the
// files under internal/adapters/postgres/migrations and exposes them, and this function adds
// db.MigrationSource{Module: "<name>", FS: <module>.Migrations()}.
func Migrations() []db.MigrationSource {
	return []db.MigrationSource{
		{Module: "tenancy", FS: tenancy.Migrations()},
		{Module: "audit", FS: audit.Migrations()},
		{Module: "identity", FS: identity.Migrations()},
		{Module: "payments", FS: payments.Migrations()},
	}
}
