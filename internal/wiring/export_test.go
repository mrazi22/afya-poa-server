package wiring

import (
	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/payments"
)

// FactActions lets the external tests see which audit action each fact of patient sign-in maps to.
var FactActions = factActions

// PaymentFacts lets the external tests reach the adapter that turns Payments' facts into audit entries.
func PaymentFacts(a audit.Audit) payments.Facts { return paymentFacts{audit: a} }
