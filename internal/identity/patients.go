package identity

// This file is the public contract of patient sign-in (Identity S1): a phone code opens a session,
// and the session is bound to one patient once their date of birth matches. The HTTP layer calls
// PatientSignIn; Intake reaches it through its own ports, which internal/wiring satisfies. What
// patient sign-in needs from other modules (Messaging to send a code, Tenancy to know whether a
// clinic is open, Intake or Consultation to know who has a booking, the clinic keys to seal a
// phone number) is described here as small interfaces for wiring to satisfy.

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// PatientSignIn is the use cases of patient sign-in. Every method needs the request in ctx
// (internal/platform/principal), which is where the network address for the limits comes from.
type PatientSignIn interface {
	// RequestCode sends a code to a phone. Every refusal is an error to match with errors.Is:
	// ErrBadPhone, ErrBadInput, ErrClinicUnavailable, ErrTooManyTries (read the wait with
	// errors.As to *TooManyTriesError), ErrBudgetUsedUp, ErrChallengeRequired (solve the challenge
	// in *ChallengeRequiredError and ask again with it) and ErrSendFailed. It never says whether
	// the phone is known to the system.
	RequestCode(ctx context.Context, in CodeRequest) (CodeSent, error)
	// VerifyCode checks a code and opens a phone-verified session. Everything that can go wrong
	// with a code is the single error ErrInvalidCode, apart from a clinic that is closed and a
	// limit that has run out.
	VerifyCode(ctx context.Context, in CodeCheck) (SignedIn, error)
	// Authenticate turns a session cookie into the actor of a request. It returns a context that
	// carries the actor and the principal (what the audit trail records). Every cookie that cannot
	// be used is the one error ErrNoSession.
	Authenticate(ctx context.Context, clinic ids.ID, token string, activity Activity) (context.Context, SessionView, error)
	// SignOut ends the session in ctx at once.
	SignOut(ctx context.Context) error

	// For Intake, once the patient has typed a date of birth:

	// VerifiedPhone is the phone number this session proved, in +254 form, read back from its
	// sealed copy. It is how Intake finds the patients that may be bound to the session.
	VerifiedPhone(ctx context.Context) (Phone, error)
	// DOBAttempt counts one try at a date of birth against the phone's five an hour. When it says
	// no, the lookup must not be done and the wait is the patient's.
	DOBAttempt(ctx context.Context) (allowed bool, retryAfter time.Duration, err error)
	// BindPatient ties the session to the patient whose date of birth matched. The patient's own
	// records open on the next request.
	BindPatient(ctx context.Context, patient ids.ID) error

	// For modules that change who a person is:

	// EndSessionsFor ends every session of a patient at the clinic in ctx and records why. The reason
	// is one of the closed list in SessionEndReasons.
	EndSessionsFor(ctx context.Context, patient ids.ID, reason string) error
}

// What a request for a code, a check of a code and a session look like.
type (
	CodeRequest = app.CodeRequest
	Proof       = app.Proof
	CodeSent    = app.CodeSent
	CodeCheck   = app.CodeCheck
	SignedIn    = app.SignedIn
	SessionView = app.SessionView
	// ProofChallenge is the puzzle the browser is asked to solve before a code is sent.
	ProofChallenge = app.Challenge
	// Activity says whether a request is the patient doing something (which extends an idle
	// session) or the page checking in the background (which does not).
	Activity = app.Activity
	// Tuning holds the limits and the thresholds of sign-in. Zero fields take the defaults.
	Tuning = app.Tuning
)

// The two kinds of request to Authenticate.
const (
	Background = app.Background
	UserAction = app.UserAction
)

// A Limit allows at most Max attempts in any period of length Window. Tuning is made of them.
type Limit = domain.Limit

// DefaultTuning returns the numbers in use unless a module is given others.
func DefaultTuning() Tuning { return app.DefaultTuning() }

// What a caller may be told. Match with errors.Is; TooManyTriesError and ChallengeRequiredError
// carry detail, read with errors.As.
var (
	ErrNoRequest         = app.ErrNoRequest
	ErrBadPhone          = app.ErrBadPhone
	ErrBadInput          = app.ErrBadInput
	ErrClinicUnavailable = app.ErrClinicUnavailable
	ErrBudgetUsedUp      = app.ErrBudgetUsedUp
	ErrSendFailed        = app.ErrSendFailed
	ErrInvalidCode       = app.ErrInvalidCode
	ErrNoSession         = app.ErrNoSession
	ErrNotPatient        = app.ErrNotPatient
	ErrAlreadyBound      = app.ErrAlreadyBound
	ErrBadReason         = app.ErrBadReason
	ErrNoClinic          = app.ErrNoClinic
	ErrTooManyTries      = app.ErrTooManyTries
	ErrChallengeRequired = app.ErrChallengeRequired
)

type (
	// TooManyTriesError says how long until a limit lets the next try through.
	TooManyTriesError = app.TooManyTriesError
	// ChallengeRequiredError carries the puzzle to solve.
	ChallengeRequiredError = app.ChallengeRequiredError
)

// SessionEndReasons are the reasons another module may give to EndSessionsFor.
func SessionEndReasons() []string {
	out := make([]string, len(domain.RevokeReasons))
	for i, r := range domain.RevokeReasons {
		out[i] = string(r)
	}
	return out
}

// Phone is a Kenyan mobile number in +254 form.
type Phone = domain.Phone

// Language is the language a patient reads the page in, and so the language of their code message.
type Language = domain.Language

// The languages.
const (
	English = domain.English
	Swahili = domain.Swahili
)

// A CodeBudget is how many codes a clinic may send in a Nairobi day, and the share of them kept for
// patients who have a booking.
type CodeBudget = domain.CodeBudget

// DefaultCodeBudget is what a clinic that has not chosen gets.
var DefaultCodeBudget = domain.DefaultCodeBudget

// What patient sign-in needs from the rest of the system. internal/wiring satisfies each.
type (
	// Messenger delivers a code at once and hears when a login completed through one of Messaging's
	// links.
	Messenger = ports.Messenger
	// CodeMessage is a code to deliver.
	CodeMessage = ports.CodeMessage
	// Sealer encrypts with a clinic's own key what must be read back (the phone number).
	Sealer = ports.Sealer
	// Clinics says whether a clinic is open to patients, and its budget of codes.
	Clinics = ports.Clinics
	// ClinicPolicy is the answer.
	ClinicPolicy = ports.ClinicPolicy
	// Bookings says whether a phone has an open consult or an appointment in the next 24 hours.
	Bookings = ports.Bookings
	// FactRecorder writes the audit entries of sign-in. internal/wiring maps each Fact to an action
	// of the audit catalogue, and a test there keeps the two lists equal.
	FactRecorder = ports.Audit
	// Fact is something sign-in records.
	Fact = ports.Fact
	// FactSubject is what a fact was about: a kind and an id, never a name or a number.
	FactSubject = ports.Subject
)

// The facts sign-in records, all SECURITY entries.
const (
	FactOTPRequested   = ports.FactOTPRequested
	FactLoginSucceeded = ports.FactLoginSucceeded
	FactLoginFailed    = ports.FactLoginFailed
	FactSessionRevoked = ports.FactSessionRevoked
	FactRateLimitTrip  = ports.FactRateLimitTrip
)

// The facts staff sign-in and the team's management record. The first three are SECURITY entries,
// the rest ADMIN ones.
const (
	FactStaffLoginSucceeded = ports.FactStaffLoginSucceeded
	FactStaffLoginFailed    = ports.FactStaffLoginFailed
	FactStaffSessionRevoked = ports.FactStaffSessionRevoked
	FactStaffInvited        = ports.FactStaffInvited
	FactStaffJoined         = ports.FactStaffJoined
	FactStaffRolesChanged   = ports.FactStaffRolesChanged
	FactStaffRemoved        = ports.FactStaffRemoved
)

// Facts lists every fact.
func Facts() []Fact { return append([]Fact(nil), ports.Facts...) }

// PatientDeps is what patient sign-in needs from outside.
type PatientDeps struct {
	// Pool is the API's connection pool, logged in as a member of app_role.
	Pool db.Beginner
	// Hasher makes the keyed hashes of codes, cookies, phone numbers and addresses. The platform's
	// *crypto.KeyedHasher is one.
	Hasher Hasher
	// Messenger, Sealer, Clinics, Bookings and Facts are all required: sign-in that could not send
	// a code, seal a number, know a clinic is closed or be audited must not start.
	Messenger Messenger
	Sealer    Sealer
	Clinics   Clinics
	Bookings  Bookings
	Facts     FactRecorder
	// Tuning overrides the defaults. Tests use it for a puzzle that solves quickly.
	Tuning Tuning
}

// Hasher makes keyed hashes of a purpose and some data. The platform's *crypto.KeyedHasher is one.
type Hasher = ports.Hasher
