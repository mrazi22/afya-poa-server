package wiring

import (
	"context"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
)

// Identity builds the identity module with its real adapters. Every refusal of Identity's Authz is
// written to the audit trail through a.RecordDenied, on its own connection, so it survives the
// rollback of the refused request.
func Identity(a audit.Audit, clk clock.Clock, log *slog.Logger) (*identity.Module, error) {
	return identity.New(identity.Deps{Clock: clk, Refusals: auditRefusals{audit: a}, Log: log})
}

// auditRefusals satisfies identity.Refusals with the audit module: the one place the two meet.
type auditRefusals struct{ audit audit.Audit }

func (r auditRefusals) Refused(ctx context.Context, f identity.Refusal) error {
	e := audit.Entry{Action: audit.IdentityAuthzRefused, Reason: f.Permission}
	if f.Kind != "" && !f.ID.IsZero() {
		e.Subject = audit.Subject{Kind: string(f.Kind), ID: f.ID}
	}
	return r.audit.RecordDenied(ctx, e)
}
