package wiring

import "github.com/mrazi22/afya-poa-server/internal/identity"

// Identity builds the identity module with its real adapters.
func Identity() *identity.Module { return identity.New() }
