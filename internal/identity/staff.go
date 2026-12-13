package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/keycloak"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	identityhttp "github.com/mrazi22/afya-poa-server/internal/identity/internal/http"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// What staff sign-in asks of the world outside Identity.
type (
	// OIDC is Keycloak as a sign-in provider. adapters/keycloak builds the real one inside this module's
	// wiring; the type is public so a process can hand in its own configuration.
	OIDC = ports.OIDC
	// Directory is Keycloak's admin side: an organisation per clinic and switching a person off.
	Directory = ports.Directory
	// StaffMailer delivers an invitation to join a clinic. Messaging provides it.
	StaffMailer = ports.StaffMailer
	// InvitationMessage is an invitation for the mailer to deliver at once.
	InvitationMessage = ports.InvitationMessage
	// StaffClinics is what Identity asks of Tenancy about a clinic for staff.
	StaffClinics = ports.StaffClinics
	// StaffClinic is the answer.
	StaffClinic = ports.StaffClinic
	// Claims are what Keycloak vouched for in a verified ID token.
	Claims = domain.Claims
	// AuthRequest is what the redirect to Keycloak carries.
	AuthRequest = ports.AuthRequest
	// PersonSealer seals what belongs to a person and not to a clinic, with the platform's key.
	PersonSealer = ports.PersonSealer
)

// KeycloakConfig is how to reach one realm of Keycloak as a sign-in provider (issuer, client,
// redirect address, the claims that mean a second factor).
type KeycloakConfig = keycloak.Config

// NewKeycloak returns Keycloak as a sign-in provider for one realm and client. Identity uses it for
// staff and, with the platform's own realm, the process that serves the console uses it for the
// operator: the verification of the ID token is the same, so it is written once.
func NewKeycloak(cfg KeycloakConfig) (OIDC, error) {
	o, err := keycloak.New(cfg)
	if err != nil {
		return nil, err
	}
	return o, nil
}

// StaffDeps turns staff sign-in and the team's management on. Every field is required: sign-in that
// could not check a token, find a clinic, seal an address, send an invitation or be audited must not
// start.
type StaffDeps struct {
	// Pool is the API's connection pool, logged in as a member of app_role.
	Pool   db.Beginner
	Hasher Hasher
	OIDC   OIDC
	// Directory mirrors people and clinics into Keycloak.
	Directory Directory
	Mailer    StaffMailer
	Clinics   StaffClinics
	// Sealer seals an invitation's address with the clinic's key; People seals a staff member's
	// address with the platform's.
	Sealer Sealer
	People PersonSealer
	// Facts writes the audit entries of sign-in and of the team's changes.
	Facts FactRecorder
	// WebBase is the web app's address, https with no path (http for localhost): where the browser is
	// sent after sign-in, where invitation links point, and the only Origin that may change anything.
	WebBase string
}

// ProvisionRequest is what Tenancy gives Identity when it creates a clinic.
type ProvisionRequest = app.ProvisionRequest

// ErrStaffSignInOff is what a module built without Deps.Staff answers.
var ErrStaffSignInOff = errors.New("identity: staff sign-in is not configured in this process")

// ClinicProvisioner sets a clinic up on the Identity side: its organisation in Keycloak and the
// owner's invitation. Only the platform operator's context may call it.
type ClinicProvisioner interface {
	ProvisionClinic(ctx context.Context, r ProvisionRequest) error
}

func newStaff(d StaffDeps, a *authz.Authz, clk clock.Clock, log *slog.Logger) (*app.Staff, []httpx.Route, func(http.Handler) http.Handler, error) {
	if d.Pool == nil || d.Hasher == nil || d.OIDC == nil || d.Directory == nil || d.Mailer == nil || d.Clinics == nil ||
		d.Sealer == nil || d.People == nil || d.Facts == nil {
		return nil, nil, nil, errors.New("identity: StaffDeps needs a Pool, Hasher, OIDC, Directory, Mailer, Clinics, Sealer, People and Facts")
	}
	if clk == nil {
		clk = clock.System{}
	}
	svc, err := app.NewStaff(app.Staff{
		Store: &postgres.StaffStore{Pool: d.Pool}, OIDC: d.OIDC, Directory: d.Directory, Mailer: d.Mailer, Clinics: d.Clinics,
		Sealer: d.Sealer, People: d.People, Secrets: app.Secrets{Hasher: d.Hasher}, Clock: clk, Audit: d.Facts,
		Authz: a, Manage: StaffManage, Log: log, WebBase: d.WebBase,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	cfg := identityhttp.Config{WebBase: d.WebBase, Log: log, Clock: clk}
	routes, err := identityhttp.Routes(svc, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	guard, err := identityhttp.Guard(svc, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	return svc, routes, guard, nil
}

// KeycloakAdminConfig is how to administer one realm of Keycloak: a service-account client with the
// rights to manage organisations and users.
type KeycloakAdminConfig = keycloak.AdminConfig

// NewKeycloakAdmin returns Keycloak's admin side for one realm: an organisation per clinic and
// switching a person off.
func NewKeycloakAdmin(cfg KeycloakAdminConfig) (Directory, error) {
	a, err := keycloak.NewAdmin(cfg)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// ProvisionerDeps is what the console process gives to set clinics up in Identity without a staff
// sign-in of its own.
type ProvisionerDeps struct {
	// Pool is the console's pool, logged in as a member of console_role. It reaches Identity through
	// identity.invite_first_owner and nothing else.
	Pool      db.DBTX
	Hasher    Hasher
	Directory Directory
	// Mailer delivers the owner's invitation. Nil means it is not mailed: SetUpClinic returns the link
	// and the console shows it to the operator (ADR 0012).
	Mailer StaffMailer
	// Sealer seals the invitation's address with the clinic's key.
	Sealer  Sealer
	WebBase string
	Clock   clock.Clock
}

// OwnerInvitation is a link for a clinic's first owner. It is returned once and cannot be read back.
type OwnerInvitation = app.OwnerInvitation

// ReissueRequest is what a fresh link for a clinic's first owner needs.
type ReissueRequest = app.ReissueRequest

// OwnerState is where a clinic's first owner stands; OwnerStatus is its word.
type (
	OwnerState  = ports.OwnerState
	OwnerStatus = ports.OwnerStatus
)

// The owner's statuses.
const (
	OwnerNone    = ports.OwnerNone
	OwnerWaiting = ports.OwnerWaiting
	OwnerExpired = ports.OwnerExpired
	OwnerJoined  = ports.OwnerJoined
)

// ErrNoOwnerInvitation is a reissue for a clinic that never had an owner invitation.
var ErrNoOwnerInvitation = ports.ErrNoOwnerInvitation

// ClinicSetup is what the console process asks of Identity for a clinic: set it up and get the owner's
// link, get a fresh link, and see whether the owner has joined. Only the platform operator's context
// may call it.
type ClinicSetup interface {
	SetUpClinic(ctx context.Context, r ProvisionRequest) (OwnerInvitation, error)
	ReissueOwnerInvitation(ctx context.Context, r ReissueRequest) (OwnerInvitation, error)
	OwnerState(ctx context.Context, clinic ids.ID) (OwnerState, error)
}

// NewProvisioner returns what Tenancy's creation saga calls from the console process: the clinic's
// Keycloak organisation and the invitation of its first owner. It is the console-side counterpart of
// Module.Provisioner, which needs the API's pool and a staff sign-in (ADR 0011).
func NewProvisioner(d ProvisionerDeps) (ClinicSetup, error) {
	if d.Pool == nil {
		return nil, errors.New("identity: ProvisionerDeps needs a Pool")
	}
	p, err := app.NewProvisioning(app.Provisioning{
		Invites: &postgres.OwnerInvites{Pool: d.Pool}, Directory: d.Directory, Mailer: d.Mailer, Sealer: d.Sealer,
		Secrets: app.Secrets{Hasher: d.Hasher}, Clock: d.Clock, WebBase: d.WebBase,
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}
