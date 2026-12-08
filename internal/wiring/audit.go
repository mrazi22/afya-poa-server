package wiring

import "github.com/mrazi22/afya-poa-server/internal/audit"

// Audit builds the audit module with its real adapters. deps.Pool must log in as a member of
// app_role, deps.Hasher is the platform's keyed hasher.
func Audit(deps audit.Deps) (*audit.Module, error) { return audit.New(deps) }
