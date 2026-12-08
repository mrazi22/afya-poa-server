package wiring

import "github.com/mrazi22/afya-poa-server/internal/audit"

// Audit builds the audit module with its real adapters.
func Audit() *audit.Module { return audit.New() }
