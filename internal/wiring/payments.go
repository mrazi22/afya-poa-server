package wiring

import "github.com/mrazi22/afya-poa-server/internal/payments"

// Payments builds the payments module with its real adapters.
func Payments() *payments.Module { return payments.New() }
