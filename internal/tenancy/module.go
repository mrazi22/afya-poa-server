package tenancy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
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
	// Owner turns on the clinic owner's routes for the way out (Tenancy S7b). Without it the API serves none.
	Owner *OwnerDeps
}

// OwnerDeps is what the owner's routes need. Every field but the exit's lists is required: a route that closes a
// clinic must know who is asking, ask whether they may, and write its entry in the clinic's audit chain.
type OwnerDeps struct {
	// Guard puts the routes behind staff sign-in and the clinic the person is working in (Identity's Module.Guard).
	Guard func(http.Handler) http.Handler
	// Authz asks whether the signed-in person is the clinic's owner (with a fresh second factor to change anything).
	Authz OwnerAuthz
	// Facts writes the owner's entries in the clinic's own audit chain.
	Facts OwnerFacts
	// Exit names the modules that export and erase and the object store, as for the console. The owner's side and
	// the console's must name the same modules, or a bundle built by one would miss what the other erases.
	Exit ExitDeps
}

// ConsoleDeps is the console's side. Its pool connects as the console's role (a member of console_role).
type ConsoleDeps struct {
	Pool     *pgxpool.Pool
	Identity IdentityProvisioner
	// SignIn turns on the operator's sign-in, the clinic list and the health counts. Without it the
	// side can create clinics from Go but has no routes and no way for a person to use them.
	SignIn *SignInDeps
	// Readiness are the modules' answers to "is this clinic ready to open", asked when the operator looks
	// at a clinic's checklist or presses Go live. A process lists every module that has something to say;
	// a module that is not listed is not asked, so the wiring of the console process must name them all.
	Readiness []ReadinessSource
	// CheckTimeout bounds each module's answer. Zero means five seconds.
	CheckTimeout time.Duration
	// Exit turns on the export bundle, the erasure and the demo reset (Tenancy S7).
	Exit *ExitDeps
}

// ExitDeps is what the clinic's way out needs. Without it the console still archives, reopens and shows the
// state, but no bundle can be made and nothing can be erased.
type ExitDeps struct {
	// Blobs is the object store for export bundles. Nil means none: no bundle can be made.
	Blobs BundleStore
	// Participants are the modules that export and erase their clinic data.
	Participants []Participant
	// Required names every module that holds clinic data. While one is not among the Participants, a bundle or an
	// erasure refuses: a clinic's key is destroyed over data nobody erased, and it would be unreadable but present.
	Required []string
}

// SignInDeps is what the console's sign-in needs. Every field is required: a console that could not
// check a token, hash a cookie, write its audit entries or tell the browser where it is must not start.
type SignInDeps struct {
	// OIDC is Keycloak's platform realm as a sign-in provider.
	OIDC OIDC
	// Facts writes the console's entries on the platform's own chain of the audit trail.
	Facts Facts
	// Hasher makes the keyed hashes that stand in for cookies and states.
	Hasher Hasher
	// WebBase is the console web app's address, https with no path (http for localhost): where the
	// browser goes after sign-in and the only Origin that may change anything.
	WebBase string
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

	console       *app.Console
	consoleRoutes []httpx.Route
	operators     Operators
	exit          ExitOwner
	jobs          BillingJobs
	alerts        AlertJobs
}

// jobRunner runs the billing jobs and the exit's clock together, as the console's ticker calls them.
type jobRunner struct {
	bill *app.Billing
	exit *app.Exit
}

func (j jobRunner) RunJobs(ctx context.Context) (JobReport, error) {
	rep, berr := j.bill.RunJobs(ctx)
	x, xerr := j.exit.RunJobs(ctx)
	rep.Archived, rep.ExpiredBundles = x.Archived, x.Expired
	rep.Failures += x.Failures
	return rep, errors.Join(berr, xerr)
}

type alertRunner struct{ w *app.AlertWatch }

func (a alertRunner) RunAlerts(ctx context.Context) (AlertRun, error) { return a.w.Run(ctx) }

// New returns the module.
func New(d Deps) (*Module, error) {
	if d.Vault == nil {
		return nil, errors.New("tenancy: Deps.Vault is required: without the clinic keys nothing can be sealed")
	}
	if d.Clock == nil {
		d.Clock = clock.System{}
	}
	m := &Module{tenancy: off{}, platform: off{}, operators: off{}, jobs: off{}, alerts: off{}, exit: off{}}

	if d.API != nil {
		if d.API.Pool == nil {
			return nil, errors.New("tenancy: APIDeps needs a Pool")
		}
		reg, err := app.NewRegistry(&app.Registry{
			Reader: &postgres.Reader{Pool: d.API.Pool}, Platform: &postgres.Reader{Pool: d.API.Pool}, Vault: d.Vault, Clock: d.Clock, BaseURL: d.API.BaseURL, KeyTTL: d.API.KeyTTL,
		})
		if err != nil {
			return nil, err
		}
		m.reg, m.tenancy = reg, readSide{reg}
		m.routes = tenancyhttp.Routes(reg, d.Log)
		if d.API.Owner != nil {
			routes, err := buildOwner(d)
			if err != nil {
				return nil, err
			}
			m.routes = append(m.routes, routes...)
		}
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
		// Who may use the console is kept and changed with the console's pool alone, so it can be
		// managed from the command line before any sign-in exists.
		m.operators = operatorAdmin{store: &postgres.ConsoleAuth{Pool: d.Console.Pool}, clock: d.Clock}

		if d.Console.SignIn != nil {
			if err := m.buildConsole(d, prov); err != nil {
				return nil, err
			}
		}
	}
	return m, nil
}

// buildOwner builds the clinic owner's routes: the exit on the API's own pool, scoped to the clinic of each
// request, behind Identity's guard.
func buildOwner(d Deps) ([]httpx.Route, error) {
	o := d.API.Owner
	if o.Guard == nil || o.Authz == nil || o.Facts == nil {
		return nil, errors.New("tenancy: OwnerDeps needs a Guard, an Authz and Facts")
	}
	writer, err := outbox.NewWriter("tenancy", d.Clock)
	if err != nil {
		return nil, err
	}
	exit, err := app.NewExit(&app.Exit{
		Clinics: &postgres.OwnerClinics{Pool: d.API.Pool}, Store: &postgres.Exit{Pool: d.API.Pool, Outbox: writer, Scoped: true},
		Vault: d.Vault, Blobs: o.Exit.Blobs, Participants: o.Exit.Participants, Required: o.Exit.Required, Clock: d.Clock, Log: d.Log,
	})
	if err != nil {
		return nil, err
	}
	owner, err := app.NewOwner(&app.Owner{Exit: exit, Authz: o.Authz, Facts: o.Facts})
	if err != nil {
		return nil, err
	}
	return tenancyhttp.OwnerRoutes(owner, o.Guard, d.Log), nil
}

func (m *Module) buildConsole(d Deps, prov *app.Provisioner) error {
	si := d.Console.SignIn
	if si.OIDC == nil || si.Facts == nil || si.Hasher == nil || si.WebBase == "" {
		return errors.New("tenancy: SignInDeps needs an OIDC, Facts, Hasher and WebBase")
	}
	auth := &postgres.ConsoleAuth{Pool: d.Console.Pool}
	writer, err := outbox.NewWriter("tenancy", d.Clock)
	if err != nil {
		return err
	}
	live, err := app.NewGoLive(&app.GoLive{
		Clinics: prov.Console, Store: &postgres.GoLive{Pool: d.Console.Pool, Outbox: writer}, Sources: d.Console.Readiness,
		CheckTimeout: d.Console.CheckTimeout, Clock: d.Clock, Log: d.Log,
	})
	if err != nil {
		return err
	}
	contentStore := &postgres.Content{Pool: d.Console.Pool, Outbox: writer}
	bill, err := app.NewBilling(&app.Billing{
		Clinics: prov.Console, Store: &postgres.Billing{Pool: d.Console.Pool, Outbox: writer}, Settings: contentStore, Clock: d.Clock, Log: d.Log,
	})
	if err != nil {
		return err
	}
	content, err := app.NewContent(&app.Content{Store: contentStore, Gate: &postgres.GoLive{Pool: d.Console.Pool, Outbox: writer}, Clock: d.Clock, Log: d.Log})
	if err != nil {
		return err
	}
	exitDeps := d.Console.Exit
	if exitDeps == nil {
		exitDeps = &ExitDeps{}
	}
	exit, err := app.NewExit(&app.Exit{
		Clinics: prov.Console, Store: &postgres.Exit{Pool: d.Console.Pool, Outbox: writer}, Vault: d.Vault, Blobs: exitDeps.Blobs,
		Participants: exitDeps.Participants, Required: exitDeps.Required, Clock: d.Clock, Log: d.Log,
	})
	if err != nil {
		return err
	}
	c, err := app.NewConsole(&app.Console{
		Store: auth, Reader: &postgres.ConsoleReads{Pool: d.Console.Pool}, OIDC: si.OIDC, Facts: si.Facts,
		Secrets: app.Secrets{Hasher: si.Hasher}, Prov: prov, Live: live, Bill: bill, Content: content, Exit: exit, Clock: d.Clock, Log: d.Log,
	})
	if err != nil {
		return err
	}
	routes, err := tenancyhttp.ConsoleRoutes(c, tenancyhttp.ConsoleConfig{WebBase: si.WebBase, Log: d.Log})
	if err != nil {
		return err
	}
	m.console, m.consoleRoutes, m.jobs, m.exit = c, routes, jobRunner{bill: bill, exit: exit}, ownerExit{exit}
	m.alerts = alertRunner{w: c.Watch}
	return nil
}

// Tenancy returns what other modules call. It answers ErrNotConfigured when the process did not set API.
func (m *Module) Tenancy() Tenancy { return m.tenancy }

// Platform returns what the console calls. It answers ErrNotConfigured when the process did not set Console.
func (m *Module) Platform() Platform { return m.platform }

// Routes returns the module's HTTP routes for wiring to mount: today the public entry page.
func (m *Module) Routes() []httpx.Route { return m.routes }

// ConsoleRoutes returns the console's routes: sign-in, the operator, the clinic list and view,
// creating a clinic and the health counts. They are the console process's, never the API's; the module
// has none unless Deps.Console.SignIn was given.
func (m *Module) ConsoleRoutes() []httpx.Route { return m.consoleRoutes }

// BillingJobs returns the billing-day batch and the late-payment clock, for the console process's
// ticker to run. It answers ErrNotConfigured when the process did not build the console's side.
func (m *Module) BillingJobs() BillingJobs { return m.jobs }

// Jobs returns the billing jobs and the alerts' watch together, for the console process's timers.
func (m *Module) Jobs() ConsoleJobs {
	return struct {
		BillingJobs
		AlertJobs
	}{m.jobs, m.alerts}
}

// AlertJobs returns the alerts' watch, for the console process's ticker. It answers ErrNotConfigured when the
// process did not set Console.
func (m *Module) AlertJobs() AlertJobs { return m.alerts }

// Exit returns the owner's side of the way out. It answers ErrNotConfigured when the process did not build the
// console's side.
func (m *Module) Exit() ExitOwner { return m.exit }

// Operators returns who may use the console. It answers ErrNotConfigured when the process did not
// build the console's side.
func (m *Module) Operators() Operators { return m.operators }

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
func (s readSide) Banner(ctx context.Context, c ClinicID) (Banner, error) { return s.r.Banner(ctx, c) }
func (s readSide) EntryLink(ctx context.Context, c ClinicID) (string, error) {
	return s.r.EntryLink(ctx, c)
}
func (s readSide) CurrentKey(ctx context.Context, c ClinicID) (Key, error) {
	return s.r.CurrentKey(ctx, c)
}
func (s readSide) KeyVersion(ctx context.Context, c ClinicID, v int) (Key, error) {
	return s.r.KeyVersion(ctx, c, v)
}
func (s readSide) Setting(ctx context.Context, key string) (string, error) {
	return s.r.Setting(ctx, key)
}
func (s readSide) OpenCountries(ctx context.Context) ([]string, error) { return s.r.OpenCountries(ctx) }
func (s readSide) RequireSignoff(ctx context.Context, kind SignoffKind, hash []byte) error {
	return s.r.RequireSignoff(ctx, kind, hash)
}

type ownerExit struct{ e *app.Exit }

func (o ownerExit) RequestClosure(ctx context.Context, clinic ClinicID, owner ids.ID, record Record) error {
	_, err := o.e.RequestClosure(ctx, clinic, owner, record)
	return err
}
func (o ownerExit) StartExport(ctx context.Context, clinic ClinicID, owner ids.ID, record Record) (ExportBundle, error) {
	return o.e.StartExport(ctx, clinic, app.OwnerActor(owner), record)
}
func (o ownerExit) Bundle(ctx context.Context, clinic ClinicID, bundle ids.ID) (ExportBundle, error) {
	return o.e.Bundle(ctx, clinic, bundle)
}
func (o ownerExit) ConfirmExport(ctx context.Context, clinic ClinicID, bundle ids.ID, typedName string, owner ids.ID, record Record) (Erasure, error) {
	return o.e.ConfirmExport(ctx, clinic, bundle, typedName, app.OwnerActor(owner), record)
}
func (o ownerExit) WriteBundle(ctx context.Context, clinic ClinicID, bundle ids.ID, w io.Writer) error {
	return o.e.WriteBundle(ctx, clinic, bundle, w)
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
func (s writeSide) ReissueOwnerInvitation(ctx context.Context, c ClinicID) (OwnerInvitation, error) {
	return s.p.ReissueOwnerInvitation(ctx, c)
}
func (s writeSide) OwnerState(ctx context.Context, c ClinicID) (OwnerState, error) {
	return s.p.OwnerState(ctx, c)
}

// off answers every call with ErrNotConfigured: a process that did not build a side cannot reach it
// by mistake and be told "no such clinic" or, worse, "yes".
type off struct{}

func (off) ResolveSlug(context.Context, string) (Resolved, error) {
	return Resolved{}, ErrNotConfigured
}
func (off) Entry(context.Context, string) (EntryPage, error)               { return EntryPage{}, ErrNotConfigured }
func (off) Profile(context.Context, ClinicID) (Profile, error)             { return Profile{}, ErrNotConfigured }
func (off) Mode(context.Context, ClinicID) (Mode, error)                   { return "", ErrNotConfigured }
func (off) Access(context.Context, ClinicID) (Access, error)               { return Access{}, ErrNotConfigured }
func (off) Banner(context.Context, ClinicID) (Banner, error)               { return "", ErrNotConfigured }
func (off) EntryLink(context.Context, ClinicID) (string, error)            { return "", ErrNotConfigured }
func (off) CurrentKey(context.Context, ClinicID) (Key, error)              { return Key{}, ErrNotConfigured }
func (off) KeyVersion(context.Context, ClinicID, int) (Key, error)         { return Key{}, ErrNotConfigured }
func (off) Setting(context.Context, string) (string, error)                { return "", ErrNotConfigured }
func (off) OpenCountries(context.Context) ([]string, error)                { return nil, ErrNotConfigured }
func (off) RequireSignoff(context.Context, SignoffKind, []byte) error      { return ErrNotConfigured }
func (off) RequestClosure(context.Context, ClinicID, ids.ID, Record) error { return ErrNotConfigured }
func (off) StartExport(context.Context, ClinicID, ids.ID, Record) (ExportBundle, error) {
	return ExportBundle{}, ErrNotConfigured
}
func (off) Bundle(context.Context, ClinicID, ids.ID) (ExportBundle, error) {
	return ExportBundle{}, ErrNotConfigured
}
func (off) ConfirmExport(context.Context, ClinicID, ids.ID, string, ids.ID, Record) (Erasure, error) {
	return Erasure{}, ErrNotConfigured
}
func (off) WriteBundle(context.Context, ClinicID, ids.ID, io.Writer) error { return ErrNotConfigured }
func (off) CreateClinic(context.Context, NewClinic) (Provisioning, error) {
	return Provisioning{}, ErrNotConfigured
}
func (off) Provision(context.Context, ClinicID) (Provisioning, error) {
	return Provisioning{}, ErrNotConfigured
}
func (off) ProvisioningStatus(context.Context, ClinicID) (Provisioning, error) {
	return Provisioning{}, ErrNotConfigured
}
func (off) ReissueOwnerInvitation(context.Context, ClinicID) (OwnerInvitation, error) {
	return OwnerInvitation{}, ErrNotConfigured
}
func (off) OwnerState(context.Context, ClinicID) (OwnerState, error) {
	return OwnerState{}, ErrNotConfigured
}

type operatorAdmin struct {
	store *postgres.ConsoleAuth
	clock clock.Clock
}

func (o operatorAdmin) Add(ctx context.Context, subject, name string) (ids.ID, error) {
	return addOperator(ctx, o.store, o.clock.Now(), subject, name)
}
func (o operatorAdmin) Enable(ctx context.Context, subject string) error {
	return setOperator(ctx, o.store, o.clock.Now(), subject, domain.OperatorActive)
}
func (o operatorAdmin) Disable(ctx context.Context, subject string) error {
	return setOperator(ctx, o.store, o.clock.Now(), subject, domain.OperatorDisabled)
}
func (off) RunJobs(context.Context) (JobReport, error)          { return JobReport{}, ErrNotConfigured }
func (off) RunAlerts(context.Context) (AlertRun, error)         { return AlertRun{}, ErrNotConfigured }
func (off) Add(context.Context, string, string) (ids.ID, error) { return ids.ID{}, ErrNotConfigured }
func (off) Enable(context.Context, string) error                { return ErrNotConfigured }
func (off) Disable(context.Context, string) error               { return ErrNotConfigured }

func addOperator(ctx context.Context, s *postgres.ConsoleAuth, now time.Time, subject, name string) (ids.ID, error) {
	subject = strings.TrimSpace(subject)
	name = domain.CleanName(name)
	if subject == "" || len(subject) > 255 || name == "" {
		return ids.ID{}, domain.ErrInvalid
	}
	op := domain.Operator{ID: ids.New(), Subject: subject, DisplayName: name, Status: domain.OperatorActive, CreatedAt: now}
	if err := s.AddOperator(ctx, op); err != nil {
		return ids.ID{}, err
	}
	return op.ID, nil
}

func setOperator(ctx context.Context, s *postgres.ConsoleAuth, now time.Time, subject string, st domain.OperatorStatus) error {
	found, err := s.SetOperatorStatus(ctx, strings.TrimSpace(subject), st, now)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	return nil
}
