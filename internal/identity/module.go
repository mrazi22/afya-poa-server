package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
)

// Deps is what the module needs from outside.
type Deps struct {
	// Clock is the time source for the multi-factor window, for support grants and for patient
	// sessions. Nil means the system clock.
	Clock clock.Clock
	// Refusals records every refusal Can gives. Required: a module that refused silently would hide
	// exactly the attempts the audit trail exists to show.
	Refusals Refusals
	// Log receives the failure to record a refusal and the failures sign-in keeps to itself (a limit
	// that could not be noted). Nil means slog.Default().
	Log *slog.Logger
	// Patients turns patient sign-in on. Nil leaves it off: Patients() then answers every call with
	// ErrPatientSignInOff (and no cookie is ever accepted), which is what a process that only
	// authorises staff, or a test of Authz alone, wants. A process that serves patients sets it.
	Patients *PatientDeps
	// Staff turns staff sign-in and the team's management on. Nil leaves them off: Routes() is then
	// empty and ProvisionClinic answers ErrStaffSignInOff.
	Staff *StaffDeps
}

// ErrPatientSignInOff is what a module built without Deps.Patients answers.
var ErrPatientSignInOff = errors.New("identity: patient sign-in is not configured in this process")

// Module is what internal/wiring builds and what each process mounts. It will expose Routes, Jobs,
// Subscribers, Readiness, Exporter and Eraser as the later steps add them.
type Module struct {
	authz    *authz.Authz
	patients PatientSignIn
	staff    *app.Staff
	routes   []httpx.Route
	guard    func(http.Handler) http.Handler
}

// New returns the module.
func New(d Deps) (*Module, error) {
	if d.Refusals == nil {
		return nil, errors.New("identity: Deps.Refusals is required, or refused requests would go unrecorded")
	}
	m := &Module{authz: authz.New(catalogue, d.Clock, d.Refusals, d.Log), patients: off{}}
	if d.Patients != nil {
		p, err := newPatientSignIn(*d.Patients, d.Clock, d.Log)
		if err != nil {
			return nil, err
		}
		m.patients = p
	}
	if d.Staff != nil {
		svc, routes, guard, err := newStaff(*d.Staff, m.authz, d.Clock, d.Log)
		if err != nil {
			return nil, err
		}
		m.staff, m.routes, m.guard = svc, routes, guard
	}
	return m, nil
}

func newPatientSignIn(p PatientDeps, clk clock.Clock, log *slog.Logger) (PatientSignIn, error) {
	if p.Pool == nil || p.Hasher == nil {
		return nil, errors.New("identity: PatientDeps needs a Pool and a Hasher")
	}
	if clk == nil {
		clk = clock.System{}
	}
	writer, err := outbox.NewWriter("identity", clk)
	if err != nil {
		return nil, err
	}
	// app.New checks the neighbours (Messenger, Sealer, Clinics, Bookings) and the audit facts are
	// all there, so a process cannot start with sign-in that could not send, seal or be audited.
	return app.New(app.Service{
		Store:     &postgres.Store{Pool: p.Pool},
		Rates:     &postgres.RateStore{Pool: p.Pool},
		Secrets:   app.Secrets{Hasher: p.Hasher},
		Clock:     clk,
		Messenger: p.Messenger,
		Sealer:    p.Sealer,
		Clinics:   p.Clinics,
		Bookings:  p.Bookings,
		Audit:     p.Facts,
		Events:    &postgres.Events{Writer: writer},
		Log:       log,
		Tuning:    p.Tuning,
	})
}

// Authz is what other modules are given to authorise with.
func (m *Module) Authz() Authz { return m.authz }

// Routes returns the HTTP endpoints of staff sign-in and the team: none when Deps.Staff was not set.
func (m *Module) Routes() []httpx.Route { return m.routes }

// Guard wraps another module's routes so they run only for a signed-in staff member working in a clinic: it
// answers 401 "sign_in" when there is no session, 409 "choose_clinic" when no clinic is chosen, 403 "bad_origin"
// for a change from another origin, and otherwise passes the request on with the actor in its context. A module
// built without Deps.Staff has no sign-in, so its guard refuses every request with 503 "sign_in_off": a route
// that needs a person never runs without one.
func (m *Module) Guard(next http.Handler) http.Handler {
	if m.guard == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpx.Error(w, r, http.StatusServiceUnavailable, "sign_in_off")
		})
	}
	return m.guard(next)
}

// Provisioner is what Tenancy calls when it creates a clinic. A module built without Deps.Staff
// returns one that refuses.
func (m *Module) Provisioner() ClinicProvisioner {
	if m.staff == nil {
		return noStaff{}
	}
	return m.staff
}

type noStaff struct{}

func (noStaff) ProvisionClinic(context.Context, ProvisionRequest) error { return ErrStaffSignInOff }

// Patients is patient sign-in. A module built without Deps.Patients returns one that refuses
// everything.
func (m *Module) Patients() PatientSignIn { return m.patients }

// off is patient sign-in that is not configured: it does nothing and says so, and it never accepts
// a cookie, so a process that forgot to turn sign-in on fails closed.
type off struct{}

func (off) RequestCode(context.Context, CodeRequest) (CodeSent, error) {
	return CodeSent{}, ErrPatientSignInOff
}
func (off) VerifyCode(context.Context, CodeCheck) (SignedIn, error) {
	return SignedIn{}, ErrPatientSignInOff
}
func (off) Authenticate(ctx context.Context, _ ids.ID, _ string, _ Activity) (context.Context, SessionView, error) {
	return ctx, SessionView{}, ErrNoSession
}
func (off) SignOut(context.Context) error                { return ErrPatientSignInOff }
func (off) VerifiedPhone(context.Context) (Phone, error) { return "", ErrPatientSignInOff }
func (off) DOBAttempt(context.Context) (bool, time.Duration, error) {
	return false, 0, ErrPatientSignInOff
}
func (off) BindPatient(context.Context, ids.ID) error            { return ErrPatientSignInOff }
func (off) EndSessionsFor(context.Context, ids.ID, string) error { return ErrPatientSignInOff }
