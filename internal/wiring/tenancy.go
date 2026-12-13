package wiring

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

// TenancyDeps is what a process gives the tenancy module. The API process sets API, the console
// process sets Console, and a test sets both.
type TenancyDeps struct {
	Clock clock.Clock
	Log   *slog.Logger
	// Vault holds the clinic keys (the Infisical adapter). Nil means a stand-in that refuses: no key
	// is made and none is read, so no clinic can be set up and no phone number sealed. A stand-in
	// that invented keys would be a hole; one that says no is only a missing feature.
	Vault tenancy.Vault
	API   *tenancy.APIDeps
	// Console turns on creating clinics. Its Identity may be nil: a stand-in then fails that step, so a
	// clinic stops there, PENDING_SETUP, and its setup can be run again once something can do it. The
	// console process has no such thing yet, because its database role may not touch Identity's
	// tables (ADR 0010).
	Console *tenancy.ConsoleDeps
}

// Tenancy builds the tenancy module with its real adapters.
func Tenancy(d TenancyDeps) (*tenancy.Module, error) {
	deps := tenancy.Deps{Clock: d.Clock, Log: d.Log, Vault: d.Vault, API: d.API}
	if deps.Vault == nil {
		deps.Vault = noVault{}
	}
	if d.Console != nil {
		c := *d.Console
		if c.Identity == nil {
			c.Identity = noIdentityProvisioning{}
		}
		deps.Console = &c
	}
	return tenancy.New(deps)
}

type noVault struct{}

func (noVault) Create(context.Context, ids.ID, int) error {
	return errors.New("the secrets store is not configured")
}
func (noVault) Get(context.Context, ids.ID, int) ([]byte, error) {
	return nil, errors.New("the secrets store is not configured")
}
func (noVault) Destroy(context.Context, ids.ID, int) error {
	return errors.New("the secrets store is not configured")
}

type noIdentityProvisioning struct{}

var errNoIdentitySetup = errors.New("this process has no way to set a clinic up in Identity: the console's database role may not touch Identity's tables (ADR 0010)")

func (noIdentityProvisioning) ProvisionClinic(context.Context, tenancy.ProvisionRequest) (tenancy.OwnerInvitation, error) {
	return tenancy.OwnerInvitation{}, errNoIdentitySetup
}

func (noIdentityProvisioning) ReissueOwnerInvitation(context.Context, tenancy.ReissueRequest) (tenancy.OwnerInvitation, error) {
	return tenancy.OwnerInvitation{}, errNoIdentitySetup
}

func (noIdentityProvisioning) OwnerState(context.Context, ids.ID) (tenancy.OwnerState, error) {
	return tenancy.OwnerState{}, errNoIdentitySetup
}

// IdentityReadiness is Identity's answer to "is this clinic ready to open", for the console's go-live
// checklist: the clinic's first owner has joined. It reads through the reviewed door the console already
// uses to show where the owner stands, so it needs nothing the console's database role does not have.
// (Doctors, Google and the rest of Identity's design wait for the modules that make them.)
func IdentityReadiness(setup identity.ClinicSetup) tenancy.ReadinessSource {
	return tenancy.ReadinessSource{Module: "identity", Readiness: identityReadiness{setup}}
}

type identityReadiness struct{ setup identity.ClinicSetup }

func (r identityReadiness) Checks(ctx context.Context, clinic ids.ID) ([]tenancy.Check, error) {
	st, err := r.setup.OwnerState(ctx, clinic)
	if err != nil {
		return nil, err // shown as UNKNOWN: an error is never read as ready
	}
	ck := tenancy.Check{Key: "owner_joined", Title: "The clinic's first owner has joined", Required: true, Status: tenancy.CheckFail}
	switch st.Status {
	case identity.OwnerJoined:
		ck.Status = tenancy.CheckPass
	case identity.OwnerWaiting:
		ck.Detail = "The owner has a link and has not used it yet."
	case identity.OwnerExpired:
		ck.Detail = "The owner's link ran out. Make a fresh one."
	default:
		ck.Detail = "No invitation was written for the owner. Run the clinic's setup again."
	}
	return []tenancy.Check{ck}, nil
}

// TenancyClinics answers Identity's question about a clinic from Tenancy: patients may sign in at an
// active, past-due or suspended clinic, and at no other. A clinic Tenancy has never heard of is
// closed, not an error; any other failure is returned, so an outage is never read as "closed".
//
// The clinic's budget of codes is Identity's default until the plans exist (Tenancy S4) or Messaging
// says otherwise.
func TenancyClinics(t tenancy.Tenancy) identity.Clinics { return tenancyClinics{t} }

type tenancyClinics struct{ t tenancy.Tenancy }

func (c tenancyClinics) SignInPolicy(ctx context.Context, clinic ids.ID) (identity.ClinicPolicy, error) {
	access, err := c.t.Access(ctx, clinic)
	if errors.Is(err, tenancy.ErrNotFound) {
		return identity.ClinicPolicy{}, nil
	}
	if err != nil {
		return identity.ClinicPolicy{}, err
	}
	return identity.ClinicPolicy{SignInOpen: access.SignIn, Budget: identity.DefaultCodeBudget}, nil
}

// TenancyStaffClinics answers Identity's questions about a clinic for staff from Tenancy. A deleted
// clinic, or one Tenancy has never heard of, is closed: nobody works there. A clinic that is sealed
// (archived) is open to its owner only. Staff sign-in continues in every other mode, WIND_DOWN and
// READ_ONLY included, because the people who run a clinic that is winding down still need to get in
// (design 4.3). Any other failure is returned, so an outage is never read as "closed".
func TenancyStaffClinics(t tenancy.Tenancy) identity.StaffClinics { return tenancyStaffClinics{t} }

type tenancyStaffClinics struct{ t tenancy.Tenancy }

func (c tenancyStaffClinics) StaffClinic(ctx context.Context, clinic ids.ID) (identity.StaffClinic, error) {
	p, err := c.t.Profile(ctx, clinic)
	if errors.Is(err, tenancy.ErrNotFound) {
		return identity.StaffClinic{}, nil
	}
	if err != nil {
		return identity.StaffClinic{}, err
	}
	mode, err := c.t.Mode(ctx, clinic)
	if errors.Is(err, tenancy.ErrNotFound) {
		return identity.StaffClinic{}, nil
	}
	if err != nil {
		return identity.StaffClinic{}, err
	}
	banner, err := c.t.Banner(ctx, clinic)
	if errors.Is(err, tenancy.ErrNotFound) {
		return identity.StaffClinic{}, nil
	}
	if err != nil {
		return identity.StaffClinic{}, err
	}
	name := p.DisplayName
	if name == "" {
		name = p.LegalName
	}
	return identity.StaffClinic{
		Slug: p.Slug, Name: name, Open: true, OwnerOnly: mode == tenancy.ModeSealed,
		Banner: string(banner), Locked: !mode.Allows(tenancy.ClassAdmin),
	}, nil
}

func (c tenancyStaffClinics) BySlug(ctx context.Context, slug string) (ids.ID, bool, error) {
	r, err := c.t.ResolveSlug(ctx, slug)
	if errors.Is(err, tenancy.ErrNotFound) {
		return ids.ID{}, false, nil
	}
	if err != nil {
		return ids.ID{}, false, err
	}
	return r.ID, true, nil
}

// IdentityProvisioner is what Tenancy calls to set a clinic up on the Identity side from the console
// process: the organisation and the owner's link, a fresh link, and whether the owner has joined.
func IdentityProvisioner(p identity.ClinicSetup) tenancy.IdentityProvisioner {
	return identityProvisioner{p}
}

type identityProvisioner struct{ p identity.ClinicSetup }

func (i identityProvisioner) ProvisionClinic(ctx context.Context, r tenancy.ProvisionRequest) (tenancy.OwnerInvitation, error) {
	inv, err := i.p.SetUpClinic(ctx, identity.ProvisionRequest{Clinic: r.Clinic, Slug: r.Slug, DisplayName: r.DisplayName, OwnerEmail: r.OwnerEmail})
	return tenancy.OwnerInvitation{Link: inv.Link, ExpiresAt: inv.ExpiresAt}, err
}

func (i identityProvisioner) ReissueOwnerInvitation(ctx context.Context, r tenancy.ReissueRequest) (tenancy.OwnerInvitation, error) {
	inv, err := i.p.ReissueOwnerInvitation(ctx, identity.ReissueRequest{Clinic: r.Clinic, Slug: r.Slug, DisplayName: r.DisplayName})
	if errors.Is(err, identity.ErrNoOwnerInvitation) {
		err = tenancy.ErrNoOwnerInvitation
	}
	return tenancy.OwnerInvitation{Link: inv.Link, ExpiresAt: inv.ExpiresAt}, err
}

func (i identityProvisioner) OwnerState(ctx context.Context, clinic ids.ID) (tenancy.OwnerState, error) {
	st, err := i.p.OwnerState(ctx, clinic)
	return tenancy.OwnerState{Status: tenancy.OwnerStatus(st.Status), At: st.At}, err
}

// MailedIdentityProvisioner is what Tenancy calls when the process has a staff sign-in of its own
// (Identity's Module.Provisioner), which mails the owner's invitation. There is no link to give back,
// and no fresh link or owner state: those belong to the console process's reviewed door (ADR 0012).
func MailedIdentityProvisioner(p identity.ClinicProvisioner) tenancy.IdentityProvisioner {
	return mailedIdentityProvisioner{p}
}

type mailedIdentityProvisioner struct{ p identity.ClinicProvisioner }

func (m mailedIdentityProvisioner) ProvisionClinic(ctx context.Context, r tenancy.ProvisionRequest) (tenancy.OwnerInvitation, error) {
	return tenancy.OwnerInvitation{}, m.p.ProvisionClinic(ctx, identity.ProvisionRequest{Clinic: r.Clinic, Slug: r.Slug, DisplayName: r.DisplayName, OwnerEmail: r.OwnerEmail})
}

func (mailedIdentityProvisioner) ReissueOwnerInvitation(context.Context, tenancy.ReissueRequest) (tenancy.OwnerInvitation, error) {
	return tenancy.OwnerInvitation{}, errors.New("wiring: a fresh owner link is made by the console process")
}

func (mailedIdentityProvisioner) OwnerState(context.Context, ids.ID) (tenancy.OwnerState, error) {
	return tenancy.OwnerState{}, errors.New("wiring: the owner's state is read by the console process")
}

// LateProvisioner is the Identity side of the clinic saga for a process where Identity's provisioner
// needs the tenancy module (to seal the owner's address with the clinic's key) and the tenancy module
// needs the provisioner to be built: it is handed to Tenancy empty and filled in once Tenancy exists.
// Until it is filled in, every call fails, which stops the step and leaves the clinic to be retried.
type LateProvisioner struct {
	mu sync.RWMutex
	p  identity.ClinicSetup
}

// Set fills the provisioner in.
func (l *LateProvisioner) Set(p identity.ClinicSetup) {
	l.mu.Lock()
	l.p = p
	l.mu.Unlock()
}

var errProvisionerNotSet = errors.New("wiring: the provisioner was used before it was set")

func (l *LateProvisioner) get() (identity.ClinicSetup, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.p == nil {
		return nil, errProvisionerNotSet
	}
	return l.p, nil
}

// SetUpClinic implements identity.ClinicSetup.
func (l *LateProvisioner) SetUpClinic(ctx context.Context, r identity.ProvisionRequest) (identity.OwnerInvitation, error) {
	p, err := l.get()
	if err != nil {
		return identity.OwnerInvitation{}, err
	}
	return p.SetUpClinic(ctx, r)
}

// ReissueOwnerInvitation implements identity.ClinicSetup.
func (l *LateProvisioner) ReissueOwnerInvitation(ctx context.Context, r identity.ReissueRequest) (identity.OwnerInvitation, error) {
	p, err := l.get()
	if err != nil {
		return identity.OwnerInvitation{}, err
	}
	return p.ReissueOwnerInvitation(ctx, r)
}

// OwnerState implements identity.ClinicSetup.
func (l *LateProvisioner) OwnerState(ctx context.Context, clinic ids.ID) (identity.OwnerState, error) {
	p, err := l.get()
	if err != nil {
		return identity.OwnerState{}, err
	}
	return p.OwnerState(ctx, clinic)
}

// ConsoleProvisionerDeps is what the console process gives to set clinics up in Identity.
type ConsoleProvisionerDeps struct {
	// Pool is the console's pool; it reaches Identity through one reviewed database door.
	Pool      db.DBTX
	Hasher    identity.Hasher
	Directory identity.Directory
	// Mailer delivers the owner's invitation. Nil means it is not mailed: the link goes back to the
	// operator, who passes it on (ADR 0012), until Messaging exists.
	Mailer identity.StaffMailer
	// Tenancy gives the clinic's key to seal the owner's address.
	Tenancy tenancy.Tenancy
	WebBase string
	Clock   clock.Clock
}

// ConsoleProvisioner builds what Tenancy's saga calls from the console process.
func ConsoleProvisioner(d ConsoleProvisionerDeps) (identity.ClinicSetup, error) {
	return identity.NewProvisioner(identity.ProvisionerDeps{
		Pool: d.Pool, Hasher: d.Hasher, Directory: d.Directory, Mailer: d.Mailer,
		Sealer: ClinicSealer(d.Tenancy), WebBase: d.WebBase, Clock: d.Clock,
	})
}

// PlatformSealer seals what belongs to a person (a staff member's address) with the platform's own
// key, held by the process, and not with any clinic's.
func PlatformSealer(keys crypto.KeySource) identity.PersonSealer {
	return crypto.PersonSealer{Keys: keys}
}

// ClinicSealer seals and opens a clinic's small secrets (a patient's phone number) with that clinic's
// own key from the secrets store. It is Identity's Sealer.
func ClinicSealer(t tenancy.Tenancy) identity.Sealer { return crypto.Sealer{Keys: clinicKeys{t}} }

type clinicKeys struct{ t tenancy.Tenancy }

func (k clinicKeys) Current(ctx context.Context, clinic ids.ID) (int, []byte, error) {
	key, err := k.t.CurrentKey(ctx, clinic)
	return key.Version, key.Material, err
}

func (k clinicKeys) Version(ctx context.Context, clinic ids.ID, version int) ([]byte, error) {
	key, err := k.t.KeyVersion(ctx, clinic, version)
	return key.Material, err
}

// ConsoleOIDC is Keycloak's platform realm as the console's sign-in provider. It is the same adapter
// Identity uses for staff, pointed at the platform's realm and client, with the claims turned into
// Tenancy's: the operator needs a subject, a name, a second factor and when it was given.
func ConsoleOIDC(o identity.OIDC) tenancy.OIDC { return consoleOIDC{o} }

type consoleOIDC struct{ o identity.OIDC }

func (c consoleOIDC) AuthURL(a tenancy.AuthRequest) string {
	return c.o.AuthURL(identity.AuthRequest{State: a.State, Nonce: a.Nonce, Challenge: a.Challenge})
}

func (c consoleOIDC) Exchange(ctx context.Context, code, verifier, nonce string) (tenancy.OIDCClaims, error) {
	cl, err := c.o.Exchange(ctx, code, verifier, nonce)
	if err != nil {
		return tenancy.OIDCClaims{}, err
	}
	return tenancy.OIDCClaims{Subject: cl.Subject, Name: cl.Name, AuthTime: cl.AuthTime, MFA: cl.MFA}, nil
}

func (c consoleOIDC) EndSessionURL(postLogout string) string { return c.o.EndSessionURL(postLogout) }

// ConsoleFacts writes the console's entries on the platform's own chain of the audit trail. Each
// fact the console records is one catalogue action; a fact with none is an error, so a new fact
// cannot be recorded as nothing.
func ConsoleFacts(a audit.Audit) tenancy.Facts { return consoleFacts{a} }

var consoleActions = map[tenancy.Fact]audit.ActionKey{
	tenancy.FactConsoleLogin:          audit.TenancyConsoleLoginSucceeded,
	tenancy.FactClinicCreateRequested: audit.TenancyClinicCreateRequested,
	tenancy.FactClinicSetupRun:        audit.TenancyClinicSetupRun,
	tenancy.FactClinicOwnerLinkIssued: audit.TenancyClinicOwnerLinkIssued,

	tenancy.FactClinicManualCheckRecorded: audit.TenancyClinicManualCheckRecorded,
	tenancy.FactClinicWentLive:            audit.TenancyClinicWentLive,
	tenancy.FactClinicSuspended:           audit.TenancyClinicSuspended,
	tenancy.FactClinicReinstated:          audit.TenancyClinicReinstated,
	tenancy.FactRealDataOpened:            audit.TenancyPlatformRealDataOpened,
	tenancy.FactRealDataClosed:            audit.TenancyPlatformRealDataClosed,

	tenancy.FactPlanChanged:            audit.TenancyPlanChanged,
	tenancy.FactBillingDaySet:          audit.TenancyClinicBillingDaySet,
	tenancy.FactSubscriptionChanged:    audit.TenancyClinicSubscriptionChanged,
	tenancy.FactInvoiceEdited:          audit.TenancyInvoiceEdited,
	tenancy.FactInvoiceVoided:          audit.TenancyInvoiceVoided,
	tenancy.FactInvoiceIssued:          audit.TenancyInvoiceIssued,
	tenancy.FactInvoicePaymentRecorded: audit.TenancyInvoicePaymentRecorded,
	tenancy.FactInvoiceCreditNoted:     audit.TenancyInvoiceCreditNoted,

	tenancy.FactSignoffRecorded: audit.TenancySignoffRecorded,
	tenancy.FactContentReleased: audit.TenancyContentReleased,
	tenancy.FactCountryEnabled:  audit.TenancyCountryEnabled,
	tenancy.FactCountryDisabled: audit.TenancyCountryDisabled,
	tenancy.FactSettingChanged:  audit.TenancySettingChanged,

	tenancy.FactClinicArchived: audit.TenancyClinicArchived,
	tenancy.FactClinicReopened: audit.TenancyClinicReopened,
	tenancy.FactExportPrepared: audit.TenancyClinicExportPrepared,
	tenancy.FactErasureStarted: audit.TenancyClinicErasureStarted,
	tenancy.FactClinicErased:   audit.TenancyClinicErased,
	tenancy.FactKeyDestroyed:   audit.TenancyKeyDestroyed,
	tenancy.FactDemoReset:      audit.TenancyClinicDemoReset,
}

type consoleFacts struct{ a audit.Audit }

func (c consoleFacts) RecordPlatform(ctx context.Context, tx db.DBTX, f tenancy.Fact, s tenancy.Subject) error {
	action, ok := consoleActions[f]
	if !ok {
		return fmt.Errorf("wiring: the console fact %q has no audit action", f)
	}
	return c.a.RecordPlatform(ctx, tx, audit.Entry{Action: action, Subject: audit.Subject{Kind: s.Kind, ID: s.ID}})
}

// ConsoleHandler is the console process's HTTP handler: the tenancy module's console routes behind
// the shared middleware, and /healthz. The console and the API are different processes and serve
// different routes; neither serves the other's.
func ConsoleHandler(log *slog.Logger, t *tenancy.Module) http.Handler {
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return httpx.Handler(log, health, t.ConsoleRoutes()...)
}

// Routed is a module that serves HTTP routes: tenancy.Module and identity.Module both are.
type Routed interface{ Routes() []httpx.Route }

// APIHandler is the API's HTTP handler: every loaded module's routes behind the shared middleware,
// and /healthz. It is the one place that says which routes the API process serves.
func APIHandler(log *slog.Logger, mods ...Routed) http.Handler {
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	var routes []httpx.Route
	for _, m := range mods {
		routes = append(routes, m.Routes()...)
	}
	return httpx.Handler(log, health, routes...)
}

// OwnerLink connects the clinic owner's routes in Tenancy to Identity's sign-in and permissions, and to the
// audit trail. Identity needs Tenancy (the clinic keys, the clinic's mode) and Tenancy's owner routes need
// Identity (who is asking, may they), so one is built first and the link is bound to the other afterwards. A
// request that arrives before Bind is refused with 503, never let through.
type OwnerLink struct {
	trail audit.Audit
	mu    sync.RWMutex
	ident *identity.Module
}

// NewOwnerLink returns a link that writes the owner's entries with trail.
func NewOwnerLink(trail audit.Audit) *OwnerLink { return &OwnerLink{trail: trail} }

// Bind gives the link the identity module it asks. Call it once both modules are built.
func (l *OwnerLink) Bind(m *identity.Module) {
	l.mu.Lock()
	l.ident = m
	l.mu.Unlock()
}

func (l *OwnerLink) module() *identity.Module {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.ident
}

// Deps is what Tenancy's APIDeps.Owner takes, with exit naming the modules and the object store.
func (l *OwnerLink) Deps(exit tenancy.ExitDeps) *tenancy.OwnerDeps {
	return &tenancy.OwnerDeps{Guard: l.guard, Authz: ownerAuthz{l}, Facts: ownerFacts{l.trail}, Exit: exit}
}

// guard is Identity's guard, found when a request comes in, so the routes can be built before Identity is.
func (l *OwnerLink) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := l.module()
		if m == nil {
			httpx.Error(w, r, http.StatusServiceUnavailable, "sign_in_off")
			return
		}
		m.Guard(next).ServeHTTP(w, r)
	})
}

// ownerAuthz answers the owner's routes' question with Identity's Can: the permission is held by the clinic's
// owner only, and the one that changes something needs a second factor no older than 15 minutes.
type ownerAuthz struct{ l *OwnerLink }

func (o ownerAuthz) Authorize(ctx context.Context, a tenancy.OwnerAction) (tenancy.OwnerCaller, error) {
	m := o.l.module()
	if m == nil {
		return tenancy.OwnerCaller{}, errors.New("wiring: the owner's routes are not bound to identity")
	}
	actor, ok := identity.ActorFrom(ctx)
	if !ok || actor.Clinic.IsZero() {
		return tenancy.OwnerCaller{}, tenancy.ErrNotSignedIn
	}
	perm := identity.ClinicExitView
	if a == tenancy.OwnerManage {
		perm = identity.ClinicExitManage
	}
	err := m.Authz().Can(ctx, perm, identity.Resource{Kind: identity.KindClinic, Clinic: actor.Clinic})
	switch {
	case err == nil:
		return tenancy.OwnerCaller{Clinic: actor.Clinic, User: actor.ID}, nil
	case errors.Is(err, identity.ErrStepUp):
		return tenancy.OwnerCaller{}, tenancy.ErrNeedsStepUp
	case errors.Is(err, identity.ErrForbidden):
		return tenancy.OwnerCaller{}, tenancy.ErrNotOwner
	case errors.Is(err, identity.ErrUnauthenticated):
		return tenancy.OwnerCaller{}, tenancy.ErrNotSignedIn
	}
	return tenancy.OwnerCaller{}, err
}

var ownerActions = map[tenancy.OwnerFact]audit.ActionKey{
	tenancy.OwnerClosureRequested: audit.TenancyClosureRequested,
	tenancy.OwnerExportCreated:    audit.TenancyExportCreated,
	tenancy.OwnerExportConfirmed:  audit.TenancyExportConfirmed,
}

// ownerFacts writes the owner's entries in the clinic's own chain, in the transaction of the change.
type ownerFacts struct{ a audit.Audit }

func (f ownerFacts) Record(ctx context.Context, tx db.DBTX, fact tenancy.OwnerFact, clinic ids.ID) error {
	action, ok := ownerActions[fact]
	if !ok {
		return fmt.Errorf("wiring: the owner's fact %q has no audit action", fact)
	}
	return f.a.Record(ctx, tx, audit.Entry{Action: action, Subject: audit.Subject{Kind: "clinic", ID: clinic}})
}
