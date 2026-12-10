package tenancy

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	tenancyhttp "github.com/mrazi22/afya-poa-server/internal/tenancy/internal/http"
)

// Deps is what the module needs from outside. A process builds the sides it serves: the API process
// sets API, the console process sets Console, and a test sets both.
type Deps struct {
	// Clock is the time source. Nil means the system clock.
	Clock clock.Clock
	// Log receives what a request or a step could not do. Nil means slog.Default().
	Log *slog.Logger
	// Vault holds the clinic keys. Required.
	Vault Vault
	// API turns on the read side: finding a clinic, its mode, its keys, and the public entry page.
	API *APIDeps
	// Console turns on the side that creates clinics and runs their setup.
	Console *ConsoleDeps
}

// APIDeps is the read side. Its pool connects as the API's database role (a member of app_role),
// which sees one clinic at a time.
type APIDeps struct {
	Pool *pgxpool.Pool
	// BaseURL is the platform's public address, such as https://afyapoa.co.ke, with no path.
	BaseURL string
	// KeyTTL is how long a clinic key read from the secrets store is kept in memory. Zero means ten minutes.
	KeyTTL time.Duration
}

// ConsoleDeps is the console's side. Its pool connects as the console's role (a member of console_role).
type ConsoleDeps struct {
	Pool     *pgxpool.Pool
	Identity IdentityProvisioner
}

// ErrNotConfigured is what a side of the module that this process did not build answers.
var ErrNotConfigured = errors.New("tenancy: this side of the module is not configured in this process")

// Module is what internal/wiring builds and what each process mounts. It will expose Jobs,
// Subscribers, Readiness, Exporter and Eraser as the later steps add them.
type Module struct {
	reg      *app.Registry
	prov     *app.Provisioner
	routes   []httpx.Route
	tenancy  Tenancy
	platform Platform
}

// New returns the module.
func New(d Deps) (*Module, error) {
	if d.Vault == nil {
		return nil, errors.New("tenancy: Deps.Vault is required: without the clinic keys nothing can be sealed")
	}
	if d.Clock == nil {
		d.Clock = clock.System{}
	}
	m := &Module{tenancy: off{}, platform: off{}}

	if d.API != nil {
		if d.API.Pool == nil {
			return nil, errors.New("tenancy: APIDeps needs a Pool")
		}
		reg, err := app.NewRegistry(&app.Registry{
			Reader: &postgres.Reader{Pool: d.API.Pool}, Vault: d.Vault, Clock: d.Clock, BaseURL: d.API.BaseURL, KeyTTL: d.API.KeyTTL,
		})
		if err != nil {
			return nil, err
		}
		m.reg, m.tenancy = reg, readSide{reg}
		m.routes = tenancyhttp.Routes(reg, d.Log)
	}

	if d.Console != nil {
		if d.Console.Pool == nil || d.Console.Identity == nil {
			return nil, errors.New("tenancy: ConsoleDeps needs a Pool and an Identity")
		}
		writer, err := outbox.NewWriter("tenancy", d.Clock)
		if err != nil {
			return nil, err
		}
		prov, err := app.NewProvisioner(&app.Provisioner{
			Console: &postgres.Console{Pool: d.Console.Pool, Outbox: writer}, Vault: d.Vault, Identity: d.Console.Identity, Clock: d.Clock, Log: d.Log,
		})
		if err != nil {
			return nil, err
		}
		m.prov, m.platform = prov, writeSide{prov}
	}
	return m, nil
}

// Tenancy returns what other modules call. It answers ErrNotConfigured when the process did not set API.
func (m *Module) Tenancy() Tenancy { return m.tenancy }

// Platform returns what the console calls. It answers ErrNotConfigured when the process did not set Console.
func (m *Module) Platform() Platform { return m.platform }

// Routes returns the module's HTTP routes for wiring to mount: today the public entry page.
func (m *Module) Routes() []httpx.Route { return m.routes }

type readSide struct{ r *app.Registry }

func (s readSide) ResolveSlug(ctx context.Context, slug string) (Resolved, error) {
	return s.r.ResolveSlug(ctx, slug)
}
func (s readSide) Entry(ctx context.Context, slug string) (EntryPage, error) {
	return s.r.Entry(ctx, slug)
}
func (s readSide) Profile(ctx context.Context, c ClinicID) (Profile, error) {
	return s.r.Profile(ctx, c)
}
func (s readSide) Mode(ctx context.Context, c ClinicID) (Mode, error)     { return s.r.Mode(ctx, c) }
func (s readSide) Access(ctx context.Context, c ClinicID) (Access, error) { return s.r.Access(ctx, c) }
func (s readSide) EntryLink(ctx context.Context, c ClinicID) (string, error) {
	return s.r.EntryLink(ctx, c)
}
func (s readSide) CurrentKey(ctx context.Context, c ClinicID) (Key, error) {
	return s.r.CurrentKey(ctx, c)
}
func (s readSide) KeyVersion(ctx context.Context, c ClinicID, v int) (Key, error) {
	return s.r.KeyVersion(ctx, c, v)
}

type writeSide struct{ p *app.Provisioner }

func (s writeSide) CreateClinic(ctx context.Context, in NewClinic) (Provisioning, error) {
	return s.p.CreateClinic(ctx, in)
}
func (s writeSide) Provision(ctx context.Context, c ClinicID) (Provisioning, error) {
	return s.p.Provision(ctx, c)
}
func (s writeSide) ProvisioningStatus(ctx context.Context, c ClinicID) (Provisioning, error) {
	return s.p.Status(ctx, c)
}

// off answers every call with ErrNotConfigured: a process that did not build a side cannot reach it
// by mistake and be told "no such clinic" or, worse, "yes".
type off struct{}

func (off) ResolveSlug(context.Context, string) (Resolved, error) {
	return Resolved{}, ErrNotConfigured
}
func (off) Entry(context.Context, string) (EntryPage, error)       { return EntryPage{}, ErrNotConfigured }
func (off) Profile(context.Context, ClinicID) (Profile, error)     { return Profile{}, ErrNotConfigured }
func (off) Mode(context.Context, ClinicID) (Mode, error)           { return "", ErrNotConfigured }
func (off) Access(context.Context, ClinicID) (Access, error)       { return Access{}, ErrNotConfigured }
func (off) EntryLink(context.Context, ClinicID) (string, error)    { return "", ErrNotConfigured }
func (off) CurrentKey(context.Context, ClinicID) (Key, error)      { return Key{}, ErrNotConfigured }
func (off) KeyVersion(context.Context, ClinicID, int) (Key, error) { return Key{}, ErrNotConfigured }
func (off) CreateClinic(context.Context, NewClinic) (Provisioning, error) {
	return Provisioning{}, ErrNotConfigured
}
func (off) Provision(context.Context, ClinicID) (Provisioning, error) {
	return Provisioning{}, ErrNotConfigured
}
func (off) ProvisioningStatus(context.Context, ClinicID) (Provisioning, error) {
	return Provisioning{}, ErrNotConfigured
}
