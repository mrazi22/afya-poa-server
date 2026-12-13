package ports

import (
	"context"
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// StaffStore keeps staff, their sessions, their memberships and the invitations.
type StaffStore interface {
	// InTx runs fn in one transaction, committing if fn returns nil. A non-zero clinic makes it the
	// clinic of the transaction: the clinic's rows are visible and no other clinic's are. The zero
	// clinic means no clinic: only the tables that belong to people, and ClinicsOf, work.
	InTx(ctx context.Context, clinic ids.ID, fn func(StaffTx) error) error
}

// StaffTx is one transaction of the StaffStore.
type StaffTx interface {
	// DB is the transaction itself, for the audit entry that must commit with the action.
	DB() db.DBTX

	// A sign-in in flight.
	InsertLogin(ctx context.Context, l domain.StaffLogin) error
	// TakeLogin deletes the sign-in with this state and returns it; false when there is none or it has
	// expired (an expired one is deleted too). A state can be used once.
	TakeLogin(ctx context.Context, stateHash []byte, now time.Time) (domain.StaffLogin, bool, error)

	// People. The email address is not part of the person's row here: it is stored sealed.
	UserBySubject(ctx context.Context, subject string) (domain.StaffUser, bool, error)
	UserByID(ctx context.Context, id ids.ID) (domain.StaffUser, bool, error)
	// SaveUser adds the person or updates the one with this id: name, status, last sign-in, and the
	// hash and sealed copy of the address.
	SaveUser(ctx context.Context, u domain.StaffUser, emailHash, emailSealed []byte) error

	// Sessions.
	InsertSession(ctx context.Context, s domain.StaffSession) error
	SessionByToken(ctx context.Context, tokenHash []byte) (domain.StaffSession, bool, error)
	TouchSession(ctx context.Context, id ids.ID, at time.Time) error
	ChooseClinic(ctx context.Context, id, clinic ids.ID) error
	// EndSession ends a session that is not over and says whether it did.
	EndSession(ctx context.Context, id ids.ID, at time.Time, why domain.StaffEnd) (bool, error)
	// EndUserSessions ends the person's sessions that are not over: those working in the clinic, or all
	// of them when clinic is zero. It returns how many it ended.
	EndUserSessions(ctx context.Context, user, clinic ids.ID, at time.Time, why domain.StaffEnd) (int, error)

	// ClinicsOf lists where the person holds a role. It needs no clinic.
	ClinicsOf(ctx context.Context, user ids.ID) ([]domain.ClinicRoles, error)

	// The calls below belong to the transaction's clinic and need one.
	MembershipOf(ctx context.Context, user ids.ID) (domain.Membership, bool, error)
	// Members lists the people who hold a role at the clinic, with their sealed addresses.
	Members(ctx context.Context) ([]MemberRow, error)
	// ActiveOwners returns the people who hold the owner role, and locks their rows until the
	// transaction ends, so two changes that would each leave one owner cannot both go through.
	ActiveOwners(ctx context.Context) ([]ids.ID, error)
	// PutMembership makes the person's roles and switches exactly m: it adds or restores the roles in
	// m, revokes the others, and sets the switches. An empty set revokes them all.
	PutMembership(ctx context.Context, m domain.Membership, by ids.ID, at time.Time) error

	InsertInvitation(ctx context.Context, i domain.Invitation, emailSealed []byte) error
	InvitationByID(ctx context.Context, id ids.ID) (domain.Invitation, bool, error)
	InvitationByTokenHash(ctx context.Context, tokenHash []byte) (domain.Invitation, bool, error)
	// OpenInvitationFor returns an invitation of this role to this address that can still be used.
	OpenInvitationFor(ctx context.Context, emailHash []byte, role domain.Role, now time.Time) (domain.Invitation, bool, error)
	// AcceptInvitation marks the invitation used if it is not used and has not expired, and says
	// whether it did: of two people who race for one link, one gets true.
	AcceptInvitation(ctx context.Context, id ids.ID, at time.Time) (bool, error)
}

// A MemberRow is a member with the address still sealed.
type MemberRow struct {
	User        domain.StaffUser
	Membership  domain.Membership
	EmailSealed []byte
}

// AuthRequest is what the redirect to Keycloak carries.
type AuthRequest struct {
	State, Nonce, Challenge string
	// LoginHint is the invited address, so the form opens on it. A hint only: the token's own
	// verified address is what is compared.
	LoginHint string
}

// OIDC is Keycloak as a sign-in provider: the authorisation-code flow with PKCE (ID5).
type OIDC interface {
	// AuthURL is where to send the browser.
	AuthURL(a AuthRequest) string
	// Exchange trades the code for tokens, checks the ID token (signature, issuer, audience, expiry,
	// nonce) and returns what it vouches for. Every failure is an error; none says why to the person.
	Exchange(ctx context.Context, code, verifier, nonce string) (domain.Claims, error)
	// EndSessionURL is where to send the browser to end the Keycloak session too.
	EndSessionURL(postLogout string) string
}

// Directory is Keycloak's admin side: what Identity keeps in step there. The membership table stays
// the authority; this is a mirror (ID7).
type Directory interface {
	// EnsureOrganisation makes the clinic's organisation if it is not there.
	EnsureOrganisation(ctx context.Context, clinic ids.ID, alias, name string) error
	// SetEnabled turns a person's Keycloak account on or off.
	SetEnabled(ctx context.Context, subject string, enabled bool) error
}

// An InvitationMessage is a staff invitation for Messaging to deliver at once.
type InvitationMessage struct {
	Clinic     ids.ID
	Invitation ids.ID
	To         string
	Role       domain.Role
	ClinicName string
	Link       string
}

// OwnerInvites is the console process's one way into Identity: it writes the invitation of a new
// clinic's first owner and nothing else (ADR 0011). It reports false, writing nothing, when the clinic
// already has an active owner.
type OwnerInvites interface {
	InviteFirstOwner(ctx context.Context, inv domain.Invitation, emailSealed []byte) (bool, error)
	// ReinviteFirstOwner writes a fresh OWNER invitation that takes the sealed address of the clinic's
	// latest one. False, writing nothing, when the clinic has an active owner; ErrNoOwnerInvitation when
	// it never had an invitation to copy.
	ReinviteFirstOwner(ctx context.Context, inv domain.Invitation) (bool, error)
	// OwnerState says where the clinic's first owner stands.
	OwnerState(ctx context.Context, clinic ids.ID) (OwnerState, error)
}

// ErrNoOwnerInvitation is a reissue for a clinic that never had an OWNER invitation.
var ErrNoOwnerInvitation = errors.New("identity: the clinic has no owner invitation to issue again")

// OwnerStatus is where a clinic's first owner stands.
type OwnerStatus string

// The statuses.
const (
	// OwnerNone: no invitation was ever written.
	OwnerNone OwnerStatus = "none"
	// OwnerWaiting: a link is out and has not been used or run out.
	OwnerWaiting OwnerStatus = "waiting"
	// OwnerExpired: the latest link ran out (or was used and the owner was removed); a new one is needed.
	OwnerExpired OwnerStatus = "expired"
	// OwnerJoined: an owner has accepted and holds the role.
	OwnerJoined OwnerStatus = "joined"
)

// OwnerState is the owner's status and the time that goes with it: when they joined, or when the
// waiting link runs out or ran out. Zero for none.
type OwnerState struct {
	Status OwnerStatus
	At     time.Time
}

// StaffMailer is what Identity needs from Messaging to invite people.
type StaffMailer interface {
	SendInvitation(ctx context.Context, m InvitationMessage) error
}

// StaffClinic is what staff sign-in needs to know about a clinic.
type StaffClinic struct {
	Slug string
	Name string
	// Open is false for a clinic that does not exist or is deleted: nobody works there.
	Open bool
	// OwnerOnly is true while the clinic is sealed (archived): only the owner can sign in.
	OwnerOnly bool
	// Banner is the notice staff see above their pages ("" for none): a late invoice, a restricted mode,
	// a demo clinic. A code; the page has the words.
	Banner string
	// Locked is true when the clinic's mode does not allow its settings and team to be changed.
	Locked bool
}

// StaffClinics is what Identity asks of Tenancy for staff. A clinic it has never heard of is closed.
type StaffClinics interface {
	StaffClinic(ctx context.Context, clinic ids.ID) (StaffClinic, error)
	// BySlug finds a clinic from the address in a link; false when there is none.
	BySlug(ctx context.Context, slug string) (ids.ID, bool, error)
}

// PersonSealer seals the things that belong to a person and not to a clinic, such as the address
// of a staff member who may work at several. The key is the platform's.
type PersonSealer interface {
	Seal(ctx context.Context, plain []byte) ([]byte, error)
	Open(ctx context.Context, sealed []byte) ([]byte, error)
}
