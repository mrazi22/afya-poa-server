package ports

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// Store keeps the phone codes and the patient sessions. Every transaction belongs to one clinic: it
// sees that clinic's rows and no others (row-level security in the database, the same filter in
// the fake), so a session made in one clinic does not exist in another.
type Store interface {
	// InTx runs fn in one transaction for the clinic, committing if fn returns nil and rolling back
	// if it returns an error.
	InTx(ctx context.Context, clinic ids.ID, fn func(Tx) error) error
}

// Tx is one transaction of the Store.
type Tx interface {
	// DB is the transaction itself, for the writes that must commit with it: the audit entry and
	// the outbox event of the action.
	DB() db.DBTX

	InsertChallenge(ctx context.Context, c domain.Challenge) error
	// LatestChallenge returns the newest code made for a phone, open or not, and locks its row
	// until the transaction ends, so two attempts at one code are counted one after the other.
	// Only the newest code can be tried: asking again replaces the one before.
	LatestChallenge(ctx context.Context, phoneHash []byte) (domain.Challenge, bool, error)
	// SaveChallenge writes a challenge's tries and the time it was used, and nothing else.
	SaveChallenge(ctx context.Context, c domain.Challenge) error

	InsertSession(ctx context.Context, s domain.Session) error
	SessionByToken(ctx context.Context, tokenHash []byte) (domain.Session, bool, error)
	SessionByID(ctx context.Context, id ids.ID) (domain.Session, bool, error)
	// TouchSession records that the patient did something at the given time.
	TouchSession(ctx context.Context, id ids.ID, at time.Time) error
	// EndSession ends a session that is not already over, and says whether it did.
	EndSession(ctx context.Context, id ids.ID, at time.Time, why domain.EndReason) (bool, error)
	// BindSession ties a session that is not over to a patient. It says whether the session is
	// now bound to that patient: false when it is over or bound to somebody else.
	BindSession(ctx context.Context, id, patient ids.ID) (bool, error)
	// EndPatientSessions ends every session of the patient that is not over and returns their ids.
	EndPatientSessions(ctx context.Context, patient ids.ID, at time.Time, why domain.EndReason) ([]ids.ID, error)
}

// A CodeMessage is a one-time code for Messaging to deliver at once (SendNow, the priority lane:
// no quiet hours, no batching). Messaging owns the wording and the channels; Identity owns the code.
type CodeMessage struct {
	Clinic    ids.ID
	Challenge ids.ID
	Phone     domain.Phone
	Code      string
	Language  domain.Language
}

// Messenger is what Identity needs from Messaging.
type Messenger interface {
	// SendCode delivers a code. An error means it could not be sent, and the patient is told so.
	SendCode(ctx context.Context, m CodeMessage) error
	// LinkUsed tells Messaging that a login completed through one of its links (MS6).
	LinkUsed(ctx context.Context, clinic, link ids.ID) error
}

// Sealer encrypts what Identity must be able to read back (the phone number of a session) with the
// clinic's own key, so that one clinic's data cannot be opened with another's. A sealed value only
// opens for the clinic it was sealed for.
type Sealer interface {
	Seal(ctx context.Context, clinic ids.ID, plain []byte) ([]byte, error)
	Open(ctx context.Context, clinic ids.ID, sealed []byte) ([]byte, error)
}

// ClinicPolicy is what patient sign-in needs to know about a clinic.
type ClinicPolicy struct {
	// SignInOpen is false for a clinic that does not exist, is archived or is otherwise closed to
	// patients. Staff sign-in is unaffected.
	SignInOpen bool
	Budget     domain.CodeBudget
}

// Clinics is what Identity asks of Tenancy. A clinic it has never heard of is closed, not an error.
type Clinics interface {
	SignInPolicy(ctx context.Context, clinic ids.ID) (ClinicPolicy, error)
}

// Bookings tells whether a phone number has an open consult, or an appointment in the next 24
// hours, at a clinic: the patients whose codes the reserved share of the budget is for (UX-P2-7).
type Bookings interface {
	HasBooking(ctx context.Context, clinic ids.ID, phone domain.Phone) (bool, error)
}

// A Fact is something Identity records in the audit trail. The audit module owns the catalogue of
// actions; internal/wiring maps each fact to its key and a test keeps the two lists equal.
type Fact string

// The facts of patient sign-in. All are SECURITY entries.
const (
	FactOTPRequested   Fact = "otp.requested"
	FactLoginSucceeded Fact = "login.succeeded"
	FactLoginFailed    Fact = "login.failed"
	FactSessionRevoked Fact = "session.revoked"
	FactRateLimitTrip  Fact = "rate_limit.tripped"
)

// The facts of staff sign-in and of who may do what at a clinic (Identity S2).
const (
	FactStaffLoginSucceeded Fact = "staff.login.succeeded"
	FactStaffLoginFailed    Fact = "staff.login.failed"
	FactStaffSessionRevoked Fact = "staff.session.revoked"
	FactStaffInvited        Fact = "staff.invited"
	FactStaffJoined         Fact = "staff.joined"
	FactStaffRolesChanged   Fact = "staff.roles_changed"
	FactStaffRemoved        Fact = "staff.removed"
)

// Facts lists every fact.
var Facts = []Fact{
	FactOTPRequested, FactLoginSucceeded, FactLoginFailed, FactSessionRevoked, FactRateLimitTrip,
	FactStaffLoginSucceeded, FactStaffLoginFailed, FactStaffSessionRevoked, FactStaffInvited,
	FactStaffJoined, FactStaffRolesChanged, FactStaffRemoved,
}

// A Subject is what a fact was about: a kind and an id, never a name or a number.
type Subject struct {
	Kind string // "challenge", "session", "patient", "user" or "invitation"
	ID   ids.ID
}

// Audit records facts. The principal and the request come from ctx; the entry commits with tx.
type Audit interface {
	Record(ctx context.Context, tx db.DBTX, f Fact, subject Subject, reason string) error
}

// An Event is something to announce to other modules through the outbox. It carries ids and times
// only (ADR 0003).
type Event struct {
	Type    string
	Clinic  ids.ID
	Payload any
}

// The events patient sign-in raises.
const (
	EventCodeBudgetThreshold = "identity.code_budget_threshold"
	EventDOBLocked           = "identity.dob_locked"
	EventAuthAnomaly         = "auth.anomaly"
)

// Events announces events, in the transaction of the change they describe.
type Events interface {
	Raise(ctx context.Context, tx db.DBTX, e Event) error
}
