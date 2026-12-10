package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// What a caller can be told. The messages are for logs: a patient sees the page's own words.
var (
	// ErrNoRequest means the context carries no request, so there is no address to limit. The HTTP
	// layer always sets one; seeing this is a bug, not a patient's mistake.
	ErrNoRequest = errors.New("identity: the context carries no request address")
	// ErrBadPhone is a number that is not a Kenyan mobile number (UX-P2-3). It says nothing about
	// whether the number is known.
	ErrBadPhone = errors.New("identity: not a Kenyan mobile number")
	// ErrBadInput is a request that is malformed: an unknown language, a return address that is not
	// a path on this site.
	ErrBadInput = errors.New("identity: the request is malformed")
	// ErrClinicUnavailable is a clinic that is closed to patients, or that does not exist.
	ErrClinicUnavailable = errors.New("identity: patient sign-in is not open at this clinic")
	// ErrBudgetUsedUp is the clinic's day of codes used up for patients without a booking
	// (UX-P2-7: "We can't send new codes right now").
	ErrBudgetUsedUp = errors.New("identity: the clinic's codes for today are used up")
	// ErrSendFailed is a code that could not be handed to Messaging (failure mode 2: "We could not
	// send the code"). It does not depend on the number, so it reveals nothing about it.
	ErrSendFailed = errors.New("identity: the code could not be sent")
	// ErrInvalidCode is the one answer to every failed check of a code: wrong, expired, used, out
	// of tries, never asked for, malformed. A patient is never told which.
	ErrInvalidCode = errors.New("identity: that code did not work")
	// ErrNoSession is the one answer to every session that cannot be used: no cookie, unknown,
	// idle, past its limit, ended, or from another clinic.
	ErrNoSession = errors.New("identity: no usable patient session")
	// ErrNotPatient means the call needs a patient session in the context and found none.
	ErrNotPatient = errors.New("identity: this needs a patient session")
	// ErrAlreadyBound means the session already belongs to a different patient.
	ErrAlreadyBound = errors.New("identity: the session is already bound to another patient")
	// ErrBadReason is a reason for ending sessions that another module may not give.
	ErrBadReason = errors.New("identity: not a reason another module may end sessions for")
	// ErrNoClinic means the context carries no clinic to work in.
	ErrNoClinic = errors.New("identity: the context carries no clinic")

	// ErrTooManyTries and ErrChallengeRequired are the kinds of error with detail; match them with
	// errors.Is and read the detail with errors.As.
	ErrTooManyTries      = errors.New("identity: too many tries")
	ErrChallengeRequired = errors.New("identity: a proof of work is needed first")
)

// TooManyTriesError is a limit that has run out: a phone, an address or a date of birth tried too
// often. RetryAfter is when the longest of the limits that refused would allow another try.
type TooManyTriesError struct{ RetryAfter time.Duration }

func (e *TooManyTriesError) Error() string {
	return fmt.Sprintf("%s (try again in %s)", ErrTooManyTries.Error(), e.RetryAfter.Round(time.Second))
}

// Is lets errors.Is(err, ErrTooManyTries) match.
func (e *TooManyTriesError) Is(target error) bool { return target == ErrTooManyTries }

// ChallengeRequiredError says the browser must solve Challenge and ask again with the answer.
type ChallengeRequiredError struct{ Challenge Challenge }

func (e *ChallengeRequiredError) Error() string { return ErrChallengeRequired.Error() }

// Is lets errors.Is(err, ErrChallengeRequired) match.
func (e *ChallengeRequiredError) Is(target error) bool { return target == ErrChallengeRequired }

// Tuning holds the numbers that are decisions of the design where the design gives them (ID2: per
// phone 5 an hour, 10 a day, a 30-second pause) and proposals where it does not (the address
// limits, when a proof of work is needed, how hard it is). Zero fields take the defaults.
type Tuning struct {
	PhoneLimits []domain.Limit
	IPLimits    []domain.Limit
	// VerifyIPLimits are the tries at a code allowed from one address, across all phones.
	VerifyIPLimits []domain.Limit
	// DOBLimits are the date-of-birth tries allowed for one phone (IF2: five an hour).
	DOBLimits []domain.Limit

	// A proof of work is asked for when, in the last RiskWindow, this address has asked for
	// RiskIPCodes codes or more, this phone for RiskPhoneCodes or more, or when the clinic has used
	// RiskBudgetPercent percent of what its patients can use of the day's codes.
	RiskWindow        time.Duration
	RiskIPCodes       int
	RiskPhoneCodes    int
	RiskBudgetPercent int

	ProofBits     int
	ProofLifetime time.Duration
	// TripNote is how often one limit running out is written to the trail and announced.
	TripNote time.Duration
}

// DefaultTuning returns the numbers in use unless a service is given others.
func DefaultTuning() Tuning {
	return Tuning{
		PhoneLimits: []domain.Limit{
			{Window: 30 * time.Second, Max: 1}, // the pause before "Send again"
			{Window: time.Hour, Max: 5},
			{Window: 24 * time.Hour, Max: 10},
		},
		// Many patients share one address behind a mobile network's gateway, so these are generous.
		IPLimits:       []domain.Limit{{Window: time.Hour, Max: 60}, {Window: 24 * time.Hour, Max: 300}},
		VerifyIPLimits: []domain.Limit{{Window: time.Hour, Max: 120}},
		DOBLimits:      []domain.Limit{{Window: time.Hour, Max: 5}},

		RiskWindow: time.Hour, RiskIPCodes: 10, RiskPhoneCodes: 2, RiskBudgetPercent: 50,
		ProofBits: 18, ProofLifetime: 2 * time.Minute,
		TripNote: time.Hour,
	}
}

func (t Tuning) withDefaults() Tuning {
	d := DefaultTuning()
	if t.PhoneLimits == nil {
		t.PhoneLimits = d.PhoneLimits
	}
	if t.IPLimits == nil {
		t.IPLimits = d.IPLimits
	}
	if t.VerifyIPLimits == nil {
		t.VerifyIPLimits = d.VerifyIPLimits
	}
	if t.DOBLimits == nil {
		t.DOBLimits = d.DOBLimits
	}
	if t.RiskWindow == 0 {
		t.RiskWindow = d.RiskWindow
	}
	if t.RiskIPCodes == 0 {
		t.RiskIPCodes = d.RiskIPCodes
	}
	if t.RiskPhoneCodes == 0 {
		t.RiskPhoneCodes = d.RiskPhoneCodes
	}
	if t.RiskBudgetPercent == 0 {
		t.RiskBudgetPercent = d.RiskBudgetPercent
	}
	if t.ProofBits == 0 {
		t.ProofBits = d.ProofBits
	}
	if t.ProofLifetime == 0 {
		t.ProofLifetime = d.ProofLifetime
	}
	if t.TripNote == 0 {
		t.TripNote = d.TripNote
	}
	return t
}

// Service is patient sign-in: the code, the session and the limits around them. Build it with New.
type Service struct {
	Store     ports.Store
	Rates     ports.RateStore
	Secrets   Secrets
	Clock     clock.Clock
	Messenger ports.Messenger
	Sealer    ports.Sealer
	Clinics   ports.Clinics
	Bookings  ports.Bookings
	Audit     ports.Audit
	Events    ports.Events
	Log       *slog.Logger
	Tuning    Tuning

	limiter *Limiter
	proof   ProofOfWork
}

// New checks that the service has everything it needs and fills in the defaults.
func New(s Service) (*Service, error) {
	switch {
	case s.Store == nil, s.Rates == nil, s.Secrets.Hasher == nil, s.Messenger == nil, s.Sealer == nil,
		s.Clinics == nil, s.Bookings == nil, s.Audit == nil, s.Events == nil:
		return nil, errors.New("identity: the patient sign-in service needs a store, rate store, hasher, messenger, sealer, clinics, bookings, audit and events")
	}
	if s.Clock == nil {
		s.Clock = clock.System{}
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	s.Tuning = s.Tuning.withDefaults()
	for _, set := range [][]domain.Limit{s.Tuning.PhoneLimits, s.Tuning.IPLimits, s.Tuning.VerifyIPLimits, s.Tuning.DOBLimits} {
		for _, l := range set {
			if err := l.Validate(); err != nil {
				return nil, err
			}
		}
	}
	s.limiter = &Limiter{Store: s.Rates, Secrets: s.Secrets, Clock: s.Clock}
	s.proof = ProofOfWork{Secrets: s.Secrets, Clock: s.Clock, Bits: s.Tuning.ProofBits, Lifetime: s.Tuning.ProofLifetime}
	return &s, nil
}

// visitor returns a context for a request that has no session yet. The audit trail needs someone
// to name, and the audit module's kinds of actor have no "visitor", so the visitor is a PATIENT
// whose id is the code's challenge when there is one and the request otherwise: the id says which
// attempt it was and claims no more. (Nobody is identified before the code is right.)
func (s *Service) visitor(ctx context.Context, clinic, id ids.ID) context.Context {
	if id.IsZero() {
		id = principal.RequestFrom(ctx).ID
	}
	if id.IsZero() {
		id = ids.New()
	}
	return principal.With(ctx, principal.Principal{Kind: principal.Patient, ID: id, Clinic: clinic})
}

// actorOf is who a session is: the session itself until it is bound to a patient, then the patient.
func actorOf(sess domain.Session) authz.Actor {
	a := authz.Actor{Kind: principal.Patient, ID: sess.ID, Clinic: sess.Clinic, SessionID: sess.ID}
	if sess.State == domain.Bound {
		a.ID, a.Bound = sess.Patient, true
	}
	return a
}

func (s *Service) hashIP(ip string) []byte {
	if ip == "" {
		return nil
	}
	return s.Secrets.Hasher.Hash("identity.ip", ip)
}

func (s *Service) hashUA(ua string) []byte {
	if ua == "" {
		return nil
	}
	return s.Secrets.Hasher.Hash("identity.ua", ua)
}

// noteTrip writes down, once an hour for each limit and key, that the limit ran out: an audit entry
// for the trail and, for the kinds that look like an attack or a guessing game, an event for the
// platform's alerts and the clinic's admin. A flood of refused requests is therefore one entry, not
// thousands. It is best effort: a failure here is logged and never changes the answer.
func (s *Service) noteTrip(ctx context.Context, clinic ids.ID, scope domain.Scope, key string) {
	note := domain.Bucket{
		Scope: domain.ScopeTripNote, Key: string(scope) + "/" + key,
		Limits: []domain.Limit{{Window: s.Tuning.TripNote, Max: 1}},
	}
	v, err := s.limiter.Take(ctx, note)
	if err != nil {
		s.Log.Error("identity: could not note that a limit ran out", "scope", scope, "error", err)
		return
	}
	if !v.Allowed {
		return // already noted this hour
	}
	now := s.Clock.Now()
	err = s.Store.InTx(ctx, clinic, func(tx ports.Tx) error {
		if err := s.Audit.Record(s.visitor(ctx, clinic, ids.ID{}), tx.DB(), ports.FactRateLimitTrip, ports.Subject{}, string(scope)); err != nil {
			return err
		}
		switch scope {
		case domain.ScopeDOBPhone:
			if err := s.Events.Raise(ctx, tx.DB(), ports.Event{Type: ports.EventDOBLocked, Clinic: clinic, Payload: domain.DOBLocked{At: now}}); err != nil {
				return err
			}
			fallthrough
		case domain.ScopeOTPIP, domain.ScopeOTPClinic, domain.ScopeLoginIP:
			return s.Events.Raise(ctx, tx.DB(), ports.Event{Type: ports.EventAuthAnomaly, Clinic: clinic, Payload: domain.AuthAnomaly{Signal: string(scope), At: now}})
		}
		return nil
	})
	if err != nil {
		s.Log.Error("identity: could not record that a limit ran out", "scope", scope, "error", err)
	}
}
