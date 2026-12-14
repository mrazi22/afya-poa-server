package payments

import "github.com/mrazi22/afya-poa-server/internal/payments/internal/app"

// Service lets the module's tests reach the use cases the later steps will hang HTTP routes and jobs on.
func (m *Module) Service() *app.Service { return m.svc }
