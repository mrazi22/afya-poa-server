package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// CodeRequest is a patient asking for a code. The clinic is the one whose page they are on, found
// by the HTTP layer from the address; the rest is what they typed.
type CodeRequest struct {
	Clinic   ids.ID
	Phone    string // as typed: 0712 345 678, 712345678, +254712345678
	Language string // "en" or "sw"; empty is English
	// ReturnTo is the page to come back to after signing in again (UX-X-3): a path on this site.
	ReturnTo string
	// Proof answers a challenge from an earlier ChallengeRequiredError.
	Proof *Proof
}

// Proof is the browser's answer to a proof-of-work challenge.
type Proof struct{ Token, Solution string }

// CodeSent is the answer to a code request that was accepted. It is the same for every phone
// number: Identity does not know which numbers belong to patients.
type CodeSent struct {
	ExpiresAt   time.Time
	ResendAfter time.Duration // the pause the page counts down before "Send again"
}

// RequestCode makes a code and sends it (design section 6.1). The order is the point: the cheap
// refusals come first and cost nothing (a malformed number, a closed clinic), then the proof of
// work when things look risky, then the limits (which record the attempt only if every one of
// them has room), and only then is a code made and paid for.
func (s *Service) RequestCode(ctx context.Context, in CodeRequest) (CodeSent, error) {
	req := principal.RequestFrom(ctx)
	if req.IP == "" {
		return CodeSent{}, ErrNoRequest
	}
	phone, ok := domain.NormalisePhone(in.Phone)
	if !ok {
		return CodeSent{}, ErrBadPhone
	}
	lang, ok := domain.ParseLanguage(in.Language)
	if !ok {
		return CodeSent{}, ErrBadInput
	}
	returnTo, ok := domain.ParseReturnTo(in.ReturnTo)
	if !ok {
		return CodeSent{}, ErrBadInput
	}
	budget, err := s.openClinic(ctx, in.Clinic)
	if err != nil {
		return CodeSent{}, err
	}

	now := s.Clock.Now()
	buckets := s.codeBuckets(in.Clinic, phone, req.IP, budget, s.hasBooking(ctx, in.Clinic, phone), now)

	if risky, err := s.risky(ctx, buckets, budget); err != nil {
		return CodeSent{}, err
	} else if risky && (in.Proof == nil || !s.proof.Check(in.Clinic, phone, in.Proof.Token, in.Proof.Solution)) {
		c, err := s.proof.Issue(in.Clinic, phone)
		if err != nil {
			return CodeSent{}, err
		}
		return CodeSent{}, &ChallengeRequiredError{Challenge: c}
	}

	verdict, err := s.limiter.Take(ctx, buckets...)
	if err != nil {
		return CodeSent{}, err
	}
	if !verdict.Allowed {
		return CodeSent{}, s.refused(ctx, in.Clinic, verdict, buckets)
	}

	code, err := s.Secrets.NewCode()
	if err != nil {
		return CodeSent{}, err
	}
	id := ids.New()
	ch := domain.NewChallenge(id, in.Clinic, s.Secrets.HashPhone(phone), s.Secrets.HashCode(id, code), s.hashIP(req.IP), returnTo, now)
	err = s.Store.InTx(ctx, in.Clinic, func(tx ports.Tx) error {
		if err := tx.InsertChallenge(ctx, ch); err != nil {
			return err
		}
		if err := s.Audit.Record(s.visitor(ctx, in.Clinic, id), tx.DB(), ports.FactOTPRequested, ports.Subject{Kind: "challenge", ID: id}, ""); err != nil {
			return err
		}
		return s.raiseBudgetEvents(ctx, tx, in.Clinic, budget, verdict, now)
	})
	if err != nil {
		return CodeSent{}, fmt.Errorf("identity: save the code: %w", err)
	}

	// The code is sent after it is saved and never inside the transaction: a transaction that waits
	// for an SMS provider holds a connection for as long as the provider takes.
	if err := s.Messenger.SendCode(ctx, ports.CodeMessage{Clinic: in.Clinic, Challenge: id, Phone: phone, Code: code, Language: lang}); err != nil {
		s.Log.Error("identity: could not hand a code to messaging", "challenge", id, "clinic", in.Clinic, "error", err)
		return CodeSent{}, ErrSendFailed
	}
	return CodeSent{ExpiresAt: ch.ExpiresAt, ResendAfter: s.resendAfter()}, nil
}

// resendAfter is the shortest pause among the phone limits: the wait before "Send again".
func (s *Service) resendAfter() time.Duration {
	pause := s.Tuning.PhoneLimits[0].Window
	for _, l := range s.Tuning.PhoneLimits {
		if l.Max == 1 {
			pause = min(pause, l.Window)
		}
	}
	return pause
}

// openClinic returns the clinic's code budget, or ErrClinicUnavailable when patients cannot sign in
// there.
func (s *Service) openClinic(ctx context.Context, clinic ids.ID) (domain.CodeBudget, error) {
	if clinic.IsZero() {
		return domain.CodeBudget{}, ErrClinicUnavailable
	}
	p, err := s.Clinics.SignInPolicy(ctx, clinic)
	if err != nil {
		return domain.CodeBudget{}, fmt.Errorf("identity: read the clinic's sign-in policy: %w", err)
	}
	if !p.SignInOpen {
		return domain.CodeBudget{}, ErrClinicUnavailable
	}
	if p.Budget == (domain.CodeBudget{}) {
		return domain.DefaultCodeBudget, nil
	}
	if err := p.Budget.Validate(); err != nil {
		return domain.CodeBudget{}, err
	}
	return p.Budget, nil
}

// hasBooking says whether the phone has an open consult or an appointment soon. When that cannot be
// found out the patient is treated as having none: the reserved share is a kindness, and a failure
// to read it must not become a failure to sign in.
func (s *Service) hasBooking(ctx context.Context, clinic ids.ID, phone domain.Phone) bool {
	ok, err := s.Bookings.HasBooking(ctx, clinic, phone)
	if err != nil {
		s.Log.Warn("identity: could not tell whether a phone has a booking", "clinic", clinic, "error", err)
		return false
	}
	return ok
}

// Positions of the buckets codeBuckets returns.
const (
	bucketPhone = iota
	bucketIP
	bucketClinic
)

// codeBuckets are the three things a code request is counted against. The clinic's bucket is for
// the Nairobi day: its limit is the whole budget for a patient with a booking and the budget less
// the reserved share for everyone else, counting the same codes.
func (s *Service) codeBuckets(clinic ids.ID, phone domain.Phone, ip string, b domain.CodeBudget, booked bool, now time.Time) []domain.Bucket {
	limit := b.GeneralMax()
	if booked {
		limit = b.Daily
	}
	return []domain.Bucket{
		bucketPhone:  {Scope: domain.ScopeOTPPhone, Key: phone.String(), Limits: s.Tuning.PhoneLimits},
		bucketIP:     {Scope: domain.ScopeOTPIP, Key: ip, Limits: s.Tuning.IPLimits},
		bucketClinic: {Scope: domain.ScopeOTPClinic, Key: clinic.String() + "/" + domain.BudgetDay(now), Limits: []domain.Limit{{Window: 24 * time.Hour, Max: limit}}},
	}
}

// risky reports whether this request looks like something to make pay: an address, a phone or a
// clinic that has already had a lot of codes lately (ID3: "an invisible bot challenge when risk
// rises"). It reads the counters without recording anything.
func (s *Service) risky(ctx context.Context, buckets []domain.Bucket, b domain.CodeBudget) (bool, error) {
	readings, err := s.limiter.Peek(ctx, buckets...)
	if err != nil {
		return false, err
	}
	t := s.Tuning
	used := func(rs []domain.Reading, window time.Duration) int {
		for _, r := range rs {
			if r.Limit.Window == window {
				return r.Used
			}
		}
		return 0
	}
	switch {
	case used(readings[bucketIP], t.RiskWindow) >= t.RiskIPCodes:
		return true, nil
	case used(readings[bucketPhone], t.RiskWindow) >= t.RiskPhoneCodes:
		return true, nil
	case readings[bucketClinic][0].Used*100 >= b.GeneralMax()*t.RiskBudgetPercent:
		return true, nil
	}
	return false, nil
}

// refused turns a refusal by the limits into the error a patient's page needs. A phone or address
// that has tried too often is told to wait, and for how long; a clinic whose day of codes is used up
// is a different message ("We can't send new codes right now"), shown only when the patient's own
// limits are not what stopped them. Every limit that ran out is noted, once an hour.
func (s *Service) refused(ctx context.Context, clinic ids.ID, v Verdict, buckets []domain.Bucket) error {
	var wait time.Duration
	personal, clinicFull := false, false
	for _, t := range v.Trips {
		switch t.Scope {
		case domain.ScopeOTPClinic:
			clinicFull = true
		default:
			personal = true
			wait = max(wait, t.RetryAfter)
		}
	}
	for _, b := range buckets {
		for _, t := range v.Trips {
			if t.Scope == b.Scope {
				s.noteTrip(ctx, clinic, b.Scope, b.Key)
				break
			}
		}
	}
	if personal || !clinicFull {
		return &TooManyTriesError{RetryAfter: wait}
	}
	return ErrBudgetUsedUp
}

// raiseBudgetEvents announces the two moments the clinic's admin needs to hear about: 80 percent of
// the day's codes used, and all of them used so that new patients are turned away (ID3, UX-P2-7).
// The attempt that was just allowed is the one that reached the number, so each is raised once.
func (s *Service) raiseBudgetEvents(ctx context.Context, tx ports.Tx, clinic ids.ID, b domain.CodeBudget, v Verdict, now time.Time) error {
	for _, u := range v.Usage {
		if u.Scope != domain.ScopeOTPClinic {
			continue
		}
		var percent int
		switch u.Used {
		case b.GeneralMax():
			percent = 100
		case b.AlertAt():
			percent = 80
		default:
			continue
		}
		err := s.Events.Raise(ctx, tx.DB(), ports.Event{Type: ports.EventCodeBudgetThreshold, Clinic: clinic, Payload: domain.CodeBudgetThreshold{
			Percent: percent, Day: domain.BudgetDay(now), Used: u.Used, Limit: b.GeneralMax(),
		}})
		if err != nil {
			return err
		}
	}
	return nil
}

// CodeCheck is a patient typing the code they were sent.
type CodeCheck struct {
	Clinic ids.ID
	Phone  string // as typed
	Code   string // as typed: six digits, spaces allowed
	// Link is the message link the patient arrived by, if any; Messaging is told when it works (MS6).
	Link ids.ID
}

// SignedIn is a session just made. Token is the cookie value, shown once; only its hash is kept.
type SignedIn struct {
	Token     string
	ExpiresAt time.Time // the absolute limit: the cookie need not outlive it
	ReturnTo  string    // the page to go to, already checked; empty when there is none
}

// VerifyCode checks a code and, if it is right, starts a session that is PHONE VERIFIED (design
// section 6.1). Every failure is ErrInvalidCode, and the answer takes the same steps whether or
// not a code was ever sent to the phone, so nothing says which phones have asked for one.
func (s *Service) VerifyCode(ctx context.Context, in CodeCheck) (SignedIn, error) {
	req := principal.RequestFrom(ctx)
	if req.IP == "" {
		return SignedIn{}, ErrNoRequest
	}
	phone, okPhone := domain.NormalisePhone(in.Phone)
	code, okCode := cleanCode(in.Code)
	if !okPhone || !okCode {
		return SignedIn{}, ErrInvalidCode // not an attempt at any code, so it spends nothing and is not recorded
	}
	if _, err := s.openClinic(ctx, in.Clinic); err != nil {
		return SignedIn{}, err
	}

	ipBucket := domain.Bucket{Scope: domain.ScopeLoginIP, Key: req.IP, Limits: s.Tuning.VerifyIPLimits}
	verdict, err := s.limiter.Take(ctx, ipBucket)
	if err != nil {
		return SignedIn{}, err
	}
	if !verdict.Allowed {
		s.noteTrip(ctx, in.Clinic, domain.ScopeLoginIP, req.IP)
		return SignedIn{}, &TooManyTriesError{RetryAfter: verdict.RetryAfter()}
	}

	now := s.Clock.Now()
	var signedIn SignedIn
	var linked bool
	err = s.Store.InTx(ctx, in.Clinic, func(tx ports.Tx) error {
		ch, found, err := tx.LatestChallenge(ctx, s.Secrets.HashPhone(phone))
		if err != nil {
			return err
		}
		// Hash and compare whether or not there is a challenge, so a phone nobody sent a code to
		// takes the same work as one that was.
		if !found {
			Equal(s.Secrets.HashCode(ids.ID{}, code), make([]byte, 32))
			return s.fail(ctx, tx, in.Clinic, ids.ID{})
		}
		next, result := ch.Try(now, Equal(s.Secrets.HashCode(ch.ID, code), ch.CodeHash))
		switch result {
		case domain.CodeClosed:
			return s.fail(ctx, tx, in.Clinic, ch.ID)
		case domain.CodeWrong:
			if err := tx.SaveChallenge(ctx, next); err != nil {
				return err
			}
			return s.fail(ctx, tx, in.Clinic, ch.ID)
		}

		// Accepted: the code is used and a session starts, or neither happens.
		if err := tx.SaveChallenge(ctx, next); err != nil {
			return err
		}
		token, err := s.Secrets.NewToken()
		if err != nil {
			return err
		}
		sealed, err := s.Sealer.Seal(ctx, in.Clinic, []byte(phone))
		if err != nil {
			return fmt.Errorf("seal the phone number: %w", err)
		}
		sess := domain.NewSession(ids.New(), in.Clinic, s.Secrets.HashSessionToken(token), s.Secrets.HashPhone(phone), sealed,
			s.hashUA(req.UserAgent), s.hashIP(req.IP), in.Link, now)
		if err := tx.InsertSession(ctx, sess); err != nil {
			return err
		}
		sctx := authz.With(ctx, actorOf(sess))
		if err := s.Audit.Record(sctx, tx.DB(), ports.FactLoginSucceeded, ports.Subject{Kind: "session", ID: sess.ID}, ""); err != nil {
			return err
		}
		signedIn = SignedIn{Token: token, ExpiresAt: sess.ExpiresAt, ReturnTo: string(ch.ReturnTo)}
		linked = !in.Link.IsZero()
		return nil
	})
	if err != nil {
		return SignedIn{}, fmt.Errorf("identity: check the code: %w", err)
	}
	if signedIn.Token == "" {
		return SignedIn{}, ErrInvalidCode
	}
	if linked {
		if err := s.Messenger.LinkUsed(ctx, in.Clinic, in.Link); err != nil {
			s.Log.Warn("identity: could not tell messaging that a link was used", "clinic", in.Clinic, "error", err)
		}
	}
	return signedIn, nil
}

// fail records a failed attempt at a code and commits what the transaction did before it (the try
// that was spent), by returning nil: the caller sees no token and answers ErrInvalidCode.
func (s *Service) fail(ctx context.Context, tx ports.Tx, clinic, challenge ids.ID) error {
	subject := ports.Subject{}
	if !challenge.IsZero() {
		subject = ports.Subject{Kind: "challenge", ID: challenge}
	}
	return s.Audit.Record(s.visitor(ctx, clinic, challenge), tx.DB(), ports.FactLoginFailed, subject, "")
}

// cleanCode accepts the six digits with spaces or hyphens between them, as people type and as some
// keyboards offer them, and refuses anything else.
func cleanCode(raw string) (string, bool) {
	code := strings.NewReplacer(" ", "", "-", "").Replace(raw)
	if len(code) != domain.CodeDigits {
		return "", false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return "", false
		}
	}
	return code, true
}
