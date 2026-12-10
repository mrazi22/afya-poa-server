package identity

import (
	"errors"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
)

// Deps is what the module needs from outside.
type Deps struct {
	// Clock is the time source for the multi-factor window and for support grants. Nil means the
	// system clock.
	Clock clock.Clock
	// Refusals records every refusal Can gives. Required: a module that refused silently would hide
	// exactly the attempts the audit trail exists to show.
	Refusals Refusals
	// Log receives the failure to record a refusal. Nil means slog.Default().
	Log *slog.Logger
}

// Module is what internal/wiring builds and what each process mounts. It will expose Routes, Jobs,
// Subscribers, Readiness, Exporter and Eraser as the later steps add them.
type Module struct {
	authz *authz.Authz
}

// New returns the module.
func New(d Deps) (*Module, error) {
	if d.Refusals == nil {
		return nil, errors.New("identity: Deps.Refusals is required, or refused requests would go unrecorded")
	}
	return &Module{authz: authz.New(catalogue, d.Clock, d.Refusals, d.Log)}, nil
}

// Authz is what other modules are given to authorise with.
func (m *Module) Authz() Authz { return m.authz }
