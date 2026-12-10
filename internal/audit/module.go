package audit

import (
	"errors"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/audit/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
)

// Hasher makes the keyed hashes that stand in for a network address and a device string. The
// platform's *crypto.KeyedHasher is one.
type Hasher interface {
	Hash(purpose, data string) []byte
}

// Deps is what the module needs from outside.
type Deps struct {
	// Pool is the API's connection pool, logged in as a member of app_role. Record uses the
	// caller's transaction; RecordDenied opens its own on this pool.
	Pool db.Beginner
	// Hasher hashes the request's IP address and user agent before they are stored.
	Hasher Hasher
	// Log receives the failure of a best-effort (SECURITY) write. Nil means slog.Default().
	Log *slog.Logger
}

// Module is what internal/wiring builds and what each process mounts. It will expose Routes, Jobs,
// Subscribers, Readiness, Exporter and Eraser as the later steps add them.
type Module struct {
	audit Audit
}

// New returns the module.
func New(d Deps) (*Module, error) {
	if d.Pool == nil {
		return nil, errors.New("audit: Deps.Pool is required")
	}
	if d.Hasher == nil {
		return nil, errors.New("audit: Deps.Hasher is required, or addresses and devices would go unrecorded")
	}
	return &Module{audit: &app.Recorder{
		Catalogue: catalogue,
		Store:     &postgres.Store{Pool: d.Pool},
		Hasher:    d.Hasher,
		Log:       d.Log,
	}}, nil
}

// Audit is what other modules are given to record with.
func (m *Module) Audit() Audit { return m.audit }
