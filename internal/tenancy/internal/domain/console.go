package domain

import (
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// How long a console session lasts. The operator is one person with a great deal of power, so the
// limits are tighter than a clinic's staff: a short idle time, a working day at most, and for the
// sensitive actions a second factor given in the last quarter of an hour (design section 8).
const (
	ConsoleIdleLimit     = 20 * time.Minute
	ConsoleAbsoluteLimit = 8 * time.Hour
	StepUpWindow         = 15 * time.Minute
	ConsoleLoginLifetime = 10 * time.Minute
)

// OperatorRole is the role the operator acts in. There is one: the platform has a sole operator.
const OperatorRole = "operator"

// An OperatorStatus says whether a person may use the console.
type OperatorStatus string

// The statuses.
const (
	OperatorActive   OperatorStatus = "ACTIVE"
	OperatorDisabled OperatorStatus = "DISABLED"
)

// An Operator is a person allowed to operate the platform. Keycloak says who they are; this row says
// they may.
type Operator struct {
	ID          ids.ID
	Subject     string // the "sub" of their Keycloak account
	DisplayName string
	Status      OperatorStatus
	CreatedAt   time.Time
	LastLoginAt time.Time
}

// ConsoleSession is a signed-in operator's session. Only the keyed hash of its cookie is stored.
type ConsoleSession struct {
	ID         ids.ID
	OperatorID ids.ID
	TokenHash  []byte
	AuthTime   time.Time // when the operator last gave a second factor at Keycloak
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time // the absolute limit
	RevokedAt  time.Time // zero while the session lives
}

// Usable reports whether the session may still be used at now: not revoked, inside the absolute
// limit and not idle for longer than the idle limit.
func (s ConsoleSession) Usable(now time.Time) bool {
	return s.RevokedAt.IsZero() && now.Before(s.ExpiresAt) && now.Sub(s.LastSeenAt) < ConsoleIdleLimit
}

// Fresh reports whether the operator gave a second factor recently enough for a sensitive action.
// A time in the future (a clock that disagrees with Keycloak's) is not fresh.
func (s ConsoleSession) Fresh(now time.Time) bool {
	age := now.Sub(s.AuthTime)
	return age >= -time.Minute && age <= StepUpWindow
}

// ConsoleLogin is a sign-in in flight, between the redirect to Keycloak and the browser's return.
type ConsoleLogin struct {
	StateHash []byte
	Nonce     string
	Verifier  string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Claims are what Keycloak vouched for in a verified ID token.
type Claims struct {
	Subject  string
	Name     string
	AuthTime time.Time
	MFA      bool
}

// CleanName makes a display name safe to keep and show: trimmed, without control characters and cut to
// 120 runes. It returns "" when nothing is left.
func CleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120])
	}
	return strings.TrimSpace(s)
}

// ClinicSummary is a clinic as the console's list shows it: statuses and names, never a patient's data
// or the owner's address.
type ClinicSummary struct {
	ID          ids.ID
	Slug        Slug
	Kind        Kind
	Status      Status
	Reason      Reason
	LegalName   string
	DisplayName string
	Country     string
	CreatedAt   time.Time
	SetupFailed bool // a creation step is FAILED
}

// StatusChange is one row of a clinic's history.
type StatusChange struct {
	From   Status
	To     Status
	Reason string
	// Note is what the operator wrote when they suspended or reinstated the clinic.
	Note  string
	Actor string
	At    time.Time
}

// ClinicDetail is one clinic as the console shows it: the summary, its details, where its setup stands
// and what happened to its status. The owner's address is never in it.
type ClinicDetail struct {
	ClinicSummary
	Timezone     string
	PublicPhone  string
	ContactEmail string
	Address      string
	FacilityReg  string
	TaxPIN       string
	Steps        []StepState
	History      []StatusChange
	KeyVersion   int // the active key's version, 0 when there is none
}

// ListFilter narrows the clinic list. The zero value lists every clinic, newest first.
type ListFilter struct {
	Status Status // empty means any
	Kind   Kind   // empty means any
	// After is the cursor: the last clinic of the previous page, as the list returned it. The zero
	// value starts at the newest.
	After Cursor
	Limit int // 0 means 50; at most 200
}

// Cursor is where a page of the list stopped: the creation time and id of its last clinic. The list is
// ordered by both, newest first, so a clinic created while someone pages is never shown twice or lost.
type Cursor struct {
	CreatedAt time.Time
	ID        ids.ID
}

// Health is the platform's picture in counts, with no names or content (design section 10). Demo
// clinics are counted apart and in no other figure.
type Health struct {
	At               time.Time
	ByStatus         map[Status]int // REAL clinics
	DemoClinics      int
	PendingOverLimit int // REAL clinics PENDING_SETUP longer than PendingLimit
	FailedSteps      int // creation steps that are FAILED, over REAL clinics
	StuckSetups      int // REAL clinics with a step that is not done and not failed, for over a day
	Operators        int // ACTIVE operators
	LiveSessions     int // console sessions in use
}

// PendingLimit is how long a clinic may stay PENDING_SETUP before the console counts it.
const PendingLimit = 30 * 24 * time.Hour

// StuckLimit is how long a creation step may stay pending before it counts as stuck.
const StuckLimit = 24 * time.Hour
