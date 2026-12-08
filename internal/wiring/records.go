package wiring

import "github.com/mrazi22/afya-poa-server/internal/records"

// Records builds the records module with its real adapters.
func Records() *records.Module { return records.New() }
