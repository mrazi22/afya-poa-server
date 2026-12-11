package domain

import (
	"errors"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The lifetimes of staff sign-in (design decisions ID5 and ID11).
const (
	// StaffIdleTimeout ends a session nobody has used for half an hour.
	StaffIdleTimeout = 30 * time.Minute
	// StaffAbsoluteLimit ends a session ten hours after it began, however busy.
	StaffAbsoluteLimit = 10 * time.Hour
	// LoginLifetime is how long a visit to Keycloak may take before the callback is refused.
	LoginLifetime = 10 * time.Minute
	// InvitationLifetime is how long an invitation link works.
	InvitationLifetime = 7 * 24 * time.Hour
)

// A StaffEnd says why a staff session ended. It is stored, so it is a closed list.
type StaffEnd string

// The reasons.
const (
	StaffSignedOut      StaffEnd = "SIGNED_OUT"
	StaffRoleChanged    StaffEnd = "ROLE_CHANGED"
	StaffRemoved        StaffEnd = "REMOVED"
	StaffDeactivated    StaffEnd = "DEACTIVATED"
	StaffRevokedByAdmin StaffEnd = "REVOKED_BY_ADMIN"
)

// A StaffStatus is where a person stands with the platform.
type StaffStatus string

// The statuses of a staff user.
const (
	StaffInvited    StaffStatus = "INVITED"
	StaffActive     StaffStatus = "ACTIVE"
	StaffDeactivate StaffStatus = "DEACTIVATED"
)

// A StaffUser is a person who works at one or more clinics. Keycloak says who they are (Subject); the
// memberships say what they may do.
type StaffUser struct {
	ID          ids.ID
	Subject     string // Keycloak's id for the person
	Email       string // lower case; empty when it is not being shown
	DisplayName string
	Status      StaffStatus
	LastLoginAt time.Time
}

// A StaffSession is a person's sign-in on one browser. It is found by the hash of a random cookie
// value and checked on every request, so ending it takes effect at once.
type StaffSession struct {
	ID           ids.ID
	UserID       ids.ID
	TokenHash    []byte
	ActiveClinic ids.ID // zero until the person chooses (ID8)

	CreatedAt       time.Time
	LastSeenAt      time.Time
	ExpiresAt       time.Time
	AuthenticatedAt time.Time // when Keycloak says they last proved who they are
	MFA             bool      // whether that used a second factor
	Ended           bool
}

// NewStaffSession starts a session now for a person who signed in at the given time.
func NewStaffSession(id, user ids.ID, tokenHash []byte, now, authenticated time.Time, mfa bool) StaffSession {
	return StaffSession{
		ID: id, UserID: user, TokenHash: tokenHash,
		CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(StaffAbsoluteLimit),
		AuthenticatedAt: authenticated, MFA: mfa,
	}
}

// Usable reports whether the session may be used at now: not ended, inside its absolute limit, and
// used within the idle timeout.
func (s StaffSession) Usable(now time.Time) bool {
	return !s.Ended && now.Before(s.ExpiresAt) && now.Sub(s.LastSeenAt) < StaffIdleTimeout
}

// MFAAt is when the person last signed in with a second factor; the zero time when they have not.
func (s StaffSession) MFAAt() time.Time {
	if !s.MFA {
		return time.Time{}
	}
	return s.AuthenticatedAt
}

// A StaffLogin is one visit to Keycloak in flight.
type StaffLogin struct {
	ID        ids.ID
	StateHash []byte
	Nonce     string
	Verifier  string
	ReturnTo  string
	// InviteClinic and InvitationID are set when the visit is to accept an invitation.
	InviteClinic ids.ID
	InvitationID ids.ID
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// Fresh reports whether the visit may still be completed.
func (l StaffLogin) Fresh(now time.Time) bool { return now.Before(l.ExpiresAt) }

// Claims are the facts about a person that Keycloak vouched for in a verified ID token. MFA is the
// adapter's reading of how Keycloak says a second factor was used.
type Claims struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	AuthTime      time.Time
	MFA           bool
}

// A Membership is what one person may do at one clinic: the roles they hold (additive) and the two
// switches the clinic may turn on (ID10).
type Membership struct {
	User               ids.ID
	Roles              []Role
	ClinicalAccess     bool // nurses
	ClinicWideClinical bool // doctors
}

// Has reports whether the membership includes the role.
func (m Membership) Has(r Role) bool { return slices.Contains(m.Roles, r) }

// A ClinicRoles is a clinic where a person holds roles.
type ClinicRoles struct {
	Clinic ids.ID
	Roles  []Role
}

// A Member is a person as the team page shows them.
type Member struct {
	User       StaffUser
	Membership Membership
}

// An Invitation is an offer to join a clinic in a role. Only the hash of its token is stored.
type Invitation struct {
	ID         ids.ID
	Clinic     ids.ID
	EmailHash  []byte
	Role       Role
	TokenHash  []byte
	InvitedBy  ids.ID
	CreatedAt  time.Time
	ExpiresAt  time.Time
	AcceptedAt time.Time
}

// NewInvitation makes an invitation that lasts InvitationLifetime from now.
func NewInvitation(id, clinic ids.ID, emailHash []byte, role Role, tokenHash []byte, by ids.ID, now time.Time) Invitation {
	return Invitation{ID: id, Clinic: clinic, EmailHash: emailHash, Role: role, TokenHash: tokenHash, InvitedBy: by, CreatedAt: now, ExpiresAt: now.Add(InvitationLifetime)}
}

// Usable reports whether the invitation can still be accepted: not used, not past its time.
func (i Invitation) Usable(now time.Time) bool {
	return i.AcceptedAt.IsZero() && now.Before(i.ExpiresAt)
}

// Errors of the staff rules.
var (
	// ErrBadEmail is an address that is not worth inviting.
	ErrBadEmail = errors.New("identity: not an email address")
	// ErrBadRoles is a set of roles that cannot be held together, or a switch on the wrong role.
	ErrBadRoles = errors.New("identity: that set of roles is not allowed")
	// ErrLastOwner means the change would leave a clinic with no active owner.
	ErrLastOwner = errors.New("identity: a clinic must keep at least one active owner")
)

// NormalizeEmail lower-cases and trims an address and checks it looks like one. It does not check
// that the mailbox exists.
func NormalizeEmail(raw string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(raw))
	if e == "" || len(e) > 254 || strings.ContainsAny(e, " \t\r\n<>,;") {
		return "", ErrBadEmail
	}
	a, err := mail.ParseAddress(e)
	if err != nil || a.Address != e || !strings.Contains(e[strings.LastIndex(e, "@"):], ".") {
		return "", ErrBadEmail
	}
	return e, nil
}

// A RoleChange is the whole set of roles and switches a member should have at a clinic. An empty
// set removes them from the clinic.
type RoleChange struct {
	Roles              []Role
	ClinicalAccess     bool
	ClinicWideClinical bool
}

// Validate reports whether the change is allowed: known roles, none twice, a nurse switch only for
// a nurse and a doctor switch only for a doctor (the database holds the same lines).
func (c RoleChange) Validate() error {
	seen := map[Role]bool{}
	for _, r := range c.Roles {
		if !r.Valid() || seen[r] {
			return ErrBadRoles
		}
		seen[r] = true
	}
	if (c.ClinicalAccess && !seen[Nurse]) || (c.ClinicWideClinical && !seen[Doctor]) {
		return ErrBadRoles
	}
	return nil
}

// OwnerSurvives reports whether a clinic still has an active owner if the person's roles become
// newRoles. owners are the people who hold the owner role now.
func OwnerSurvives(owners []ids.ID, person ids.ID, newRoles []Role) bool {
	for _, o := range owners {
		if o != person {
			return true
		}
	}
	return slices.Contains(newRoles, Owner)
}
