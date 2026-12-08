package wiring

import "github.com/mrazi22/afya-poa-server/internal/tenancy"

// Tenancy builds the tenancy module with its real adapters.
func Tenancy() *tenancy.Module { return tenancy.New() }
