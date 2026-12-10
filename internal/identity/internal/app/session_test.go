package app_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// ---- T5: session rules ----

func TestASessionEndsAfterFifteenIdleMinutesButNotWhileThePatientIsActive(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")

	r.advance(10 * time.Minute)
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != nil { // typing extends it
		t.Fatal(err)
	}
	r.advance(14*time.Minute + 59*time.Second)
	if _, view, err := r.authenticate(in.Token, app.Background); err != nil { // a status poll does not
		t.Fatal(err)
	} else if want := start.Add(25 * time.Minute); view.IdleExpiresAt != want {
		t.Errorf("idle expiry %s, want %s", view.IdleExpiresAt.Sub(start), want.Sub(start))
	}
	r.advance(time.Second)
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != app.ErrNoSession {
		t.Fatalf("fifteen minutes after the last real activity: %v", err)
	}
	if s := r.store.Sessions()[0]; s.State != domain.Ended || s.EndReason != domain.EndIdle {
		t.Errorf("the session is %s, reason %q", s.State, s.EndReason)
	}
}

func TestBackgroundChecksDoNotKeepASessionAlive(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	for range 14 { // a payment-status poll every minute for fourteen minutes
		r.advance(time.Minute)
		if _, _, err := r.authenticate(in.Token, app.Background); err != nil {
			t.Fatal(err)
		}
	}
	r.advance(time.Minute)
	if _, _, err := r.authenticate(in.Token, app.Background); err != app.ErrNoSession {
		t.Errorf("a phone nobody touched for fifteen minutes stayed signed in: %v", err)
	}
}

func TestASessionEndsAtTwoHoursHoweverBusy(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	for range 11 { // busy every ten minutes for 110 minutes
		r.advance(10 * time.Minute)
		if _, _, err := r.authenticate(in.Token, app.UserAction); err != nil {
			t.Fatalf("at %s: %v", r.clock.Now().Sub(start), err)
		}
	}
	r.advance(10*time.Minute - time.Nanosecond)
	if _, view, err := r.authenticate(in.Token, app.UserAction); err != nil || view.ExpiresAt != start.Add(2*time.Hour) {
		t.Fatalf("a moment before the limit: %v, %+v", err, view)
	}
	r.advance(time.Nanosecond)
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != app.ErrNoSession {
		t.Fatalf("at the limit: %v", err)
	}
	if s := r.store.Sessions()[0]; s.EndReason != domain.EndExpired {
		t.Errorf("reason %q", s.EndReason)
	}
}

func TestSigningOutEndsTheSessionAtOnce(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, _, err := r.authenticate(in.Token, app.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.svc.SignOut(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != app.ErrNoSession {
		t.Errorf("after signing out: %v", err)
	}
	if s := r.store.Sessions()[0]; s.EndReason != domain.EndSignOut {
		t.Errorf("reason %q", s.EndReason)
	}
	// Signing out needs a session to sign out of.
	if err := r.svc.SignOut(t.Context()); !errors.Is(err, app.ErrNotPatient) {
		t.Errorf("signing out of nothing: %v", err)
	}
}

func TestEveryUnusableCookieGetsTheSameAnswer(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	otherClinic := ids.New()
	r.clinics.Open(otherClinic, domain.CodeBudget{})
	for name, tc := range map[string]struct {
		clinic ids.ID
		token  string
	}{
		"no cookie":              {r.clinic, ""},
		"a guess":                {r.clinic, strings.Repeat("a", 43)},
		"a huge value":           {r.clinic, strings.Repeat("a", 10_000)},
		"another clinic's page":  {otherClinic, in.Token},
		"no clinic":              {ids.ID{}, in.Token},
		"the cookie, modified":   {r.clinic, in.Token[:42] + "x"},
		"the hash of the cookie": {r.clinic, hex.EncodeToString(r.store.Sessions()[0].TokenHash)},
	} {
		if _, _, err := r.svc.Authenticate(r.ctx("10.9.9.9"), tc.clinic, tc.token, app.UserAction); err != app.ErrNoSession {
			t.Errorf("%s: %v", name, err)
		}
	}
	// And the real one still works, so none of those attempts ended it.
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != nil {
		t.Errorf("the real cookie: %v", err)
	}
}

func TestOnlyTheHashOfTheCookieIsKept(t *testing.T) {
	r := newRig(t, defaultBudget)
	a := r.signIn(phoneA, "10.0.0.1")
	b := r.signIn(phoneB, "10.0.0.2")
	if a.Token == b.Token {
		t.Fatal("two sessions share a cookie")
	}
	for _, s := range r.store.Sessions() {
		if len(s.TokenHash) != 32 || strings.Contains(string(s.TokenHash), a.Token) || strings.Contains(string(s.TokenHash), b.Token) {
			t.Errorf("the stored token is %x", s.TokenHash)
		}
	}
}

func TestTheActorOfASessionIsPhoneVerifiedUntilBound(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, view, err := r.authenticate(in.Token, app.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	sess := r.store.Sessions()[0]
	a, ok := authz.From(ctx)
	if !ok || a.Kind != principal.Patient || a.ID != sess.ID || a.SessionID != sess.ID || a.Clinic != r.clinic || a.Bound {
		t.Errorf("actor %+v", a)
	}
	if p, _ := principal.From(ctx); p.Kind != principal.Patient || p.ID != sess.ID || p.Clinic != r.clinic {
		t.Errorf("principal %+v", p)
	}
	if view.State != domain.PhoneVerified {
		t.Errorf("state %s", view.State)
	}
}

// ---- T6: binding ----

func TestBindingAPatientOpensTheirRecordsOnTheNextRequest(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	patient := ids.New()
	ctx, _, _ := r.authenticate(in.Token, app.UserAction)
	if err := r.svc.BindPatient(ctx, patient); err != nil {
		t.Fatal(err)
	}
	ctx, view, err := r.authenticate(in.Token, app.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := authz.From(ctx)
	if !a.Bound || a.ID != patient || a.SessionID != r.store.Sessions()[0].ID || view.State != domain.Bound {
		t.Errorf("actor %+v, state %s", a, view.State)
	}
	// Again for the same patient is nothing to do; for another patient is refused.
	if err := r.svc.BindPatient(ctx, patient); err != nil {
		t.Errorf("binding twice: %v", err)
	}
	if err := r.svc.BindPatient(ctx, ids.New()); !errors.Is(err, app.ErrAlreadyBound) {
		t.Errorf("binding to a second patient: %v", err)
	}
	if err := r.svc.BindPatient(ctx, ids.ID{}); !errors.Is(err, app.ErrBadInput) {
		t.Errorf("binding to nobody: %v", err)
	}
}

func TestAnEndedOrForeignSessionCannotBeBound(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, _, _ := r.authenticate(in.Token, app.UserAction)
	r.advance(16 * time.Minute) // the session idles out under the request that holds ctx
	if err := r.svc.BindPatient(ctx, ids.New()); !errors.Is(err, app.ErrNoSession) {
		t.Errorf("binding an idle session: %v", err)
	}
	// With no patient session in the context there is nothing to bind.
	if err := r.svc.BindPatient(principal.With(t.Context(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: r.clinic}), ids.New()); !errors.Is(err, app.ErrNotPatient) {
		t.Errorf("binding with no session: %v", err)
	}
	if len(r.store.Sessions()) != 1 || !r.store.Sessions()[0].Patient.IsZero() {
		t.Error("a session was bound after all")
	}
}

func TestTheVerifiedPhoneIsReadBackFromTheSealedCopy(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, _, _ := r.authenticate(in.Token, app.UserAction)
	phone, err := r.svc.VerifiedPhone(ctx)
	if err != nil || phone != "+254712345678" {
		t.Fatalf("%q, %v", phone, err)
	}
	sess := r.store.Sessions()[0]
	if strings.Contains(string(sess.PhoneEnc), "712345678") || strings.Contains(string(sess.PhoneEnc), "+254") {
		t.Error("the phone number is in the session in the clear")
	}
	// The sealed copy opens only with this clinic's key.
	if _, err := r.seal.Open(t.Context(), ids.New(), sess.PhoneEnc); err == nil {
		t.Error("another clinic could open the sealed phone number")
	}
	// A session that has ended tells nobody the number.
	_ = r.svc.SignOut(ctx)
	if _, err := r.svc.VerifiedPhone(ctx); !errors.Is(err, app.ErrNoSession) {
		t.Errorf("after sign-out: %v", err)
	}
}

// ---- date-of-birth tries ----

func TestFiveDatesOfBirthAnHourThenTheLookupPauses(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, _, _ := r.authenticate(in.Token, app.UserAction)
	for i := range 5 {
		if ok, _, err := r.svc.DOBAttempt(ctx); err != nil || !ok {
			t.Fatalf("try %d: %v, %v", i+1, ok, err)
		}
		r.advance(time.Minute)
	}
	for range 3 { // the sixth and every one after it
		ok, wait, err := r.svc.DOBAttempt(ctx)
		if err != nil || ok || wait != time.Hour-5*time.Minute-0 && wait <= 0 {
			t.Fatalf("beyond five: %v, %s, %v", ok, wait, err)
		}
		r.advance(time.Minute)
	}
	// The admin is told once, however many more tries are made, and the platform is told too.
	if got := len(r.events.OfType(ports.EventDOBLocked)); got != 1 {
		t.Errorf("%d dob_locked events", got)
	}
	if got := len(r.events.OfType(ports.EventAuthAnomaly)); got != 1 {
		t.Errorf("%d anomaly events", got)
	}
	if got := r.audit.Count(ports.FactRateLimitTrip); got != 1 {
		t.Errorf("%d limit entries", got)
	}
	if ev := r.events.OfType(ports.EventDOBLocked)[0]; ev.Clinic != r.clinic {
		t.Errorf("event for clinic %v", ev.Clinic)
	}

	// A new sign-in with the same phone does not get a fresh five.
	r.advance(11 * time.Minute) // past the session's idle time, so a new session is needed
	in2 := r.signIn(phoneA, "10.0.0.1")
	ctx2, _, _ := r.authenticate(in2.Token, app.UserAction)
	if ok, _, _ := r.svc.DOBAttempt(ctx2); ok {
		t.Error("signing in again gave the phone a fresh five tries")
	}
	// An hour after the first tries, they are allowed again.
	r.advance(time.Hour)
	ctx3, _, _ := r.authenticate(r.signIn(phoneA, "10.0.0.1").Token, app.UserAction)
	if ok, _, err := r.svc.DOBAttempt(ctx3); err != nil || !ok {
		t.Errorf("an hour later: %v, %v", ok, err)
	}
}

func TestDateOfBirthTriesAreCountedPerPhoneNotPerSession(t *testing.T) {
	r := newRig(t, defaultBudget)
	a, _, _ := r.authenticate(r.signIn(phoneA, "10.0.0.1").Token, app.UserAction)
	b, _, _ := r.authenticate(r.signIn(phoneB, "10.0.0.2").Token, app.UserAction)
	for range 5 {
		_, _, _ = r.svc.DOBAttempt(a)
	}
	if ok, _, _ := r.svc.DOBAttempt(a); ok {
		t.Error("phone A has a sixth try")
	}
	if ok, _, err := r.svc.DOBAttempt(b); err != nil || !ok {
		t.Errorf("phone B was held up by phone A: %v, %v", ok, err)
	}
	if _, _, err := r.svc.DOBAttempt(t.Context()); !errors.Is(err, app.ErrNotPatient) {
		t.Errorf("a date of birth with no session: %v", err)
	}
}

// ---- ending sessions from outside ----

func TestAnAdminEndsAPatientsSessionsAndItIsRecorded(t *testing.T) {
	r := newRig(t, defaultBudget)
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, _, _ := r.authenticate(in.Token, app.UserAction)
	patient := ids.New()
	if err := r.svc.BindPatient(ctx, patient); err != nil {
		t.Fatal(err)
	}
	other := r.signIn(phoneB, "10.0.0.2") // someone else, who stays signed in
	octx, _, _ := r.authenticate(other.Token, app.UserAction)
	_ = r.svc.BindPatient(octx, ids.New())

	admin := ids.New()
	actx := principal.With(t.Context(), principal.Principal{Kind: principal.Staff, ID: admin, Role: "admin", Clinic: r.clinic})
	if err := r.svc.EndSessionsFor(actx, patient, "PHONE_CHANGED"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != app.ErrNoSession {
		t.Errorf("the patient's session survived: %v", err)
	}
	if _, _, err := r.authenticate(other.Token, app.UserAction); err != nil {
		t.Errorf("someone else's session was ended: %v", err)
	}
	rows := r.audit.Rows()
	last := rows[len(rows)-1]
	if last.Fact != ports.FactSessionRevoked || last.ActorID != admin || last.ActorKind != principal.Staff || last.Reason != "PHONE_CHANGED" || last.Subject.ID != patient {
		t.Errorf("recorded %+v", last)
	}
	ended, live := 0, 0
	for _, s := range r.store.Sessions() {
		switch {
		case s.State == domain.Ended && s.EndReason == domain.EndPhoneChanged && s.Patient == patient:
			ended++
		case s.State == domain.Bound:
			live++
		}
	}
	if ended != 1 || live != 1 {
		t.Errorf("%d of the patient's sessions ended with the reason and %d other bound sessions are still live; want 1 and 1", ended, live)
	}

	// Nothing to end is not an entry in the trail.
	before := r.audit.Count(ports.FactSessionRevoked)
	if err := r.svc.EndSessionsFor(actx, patient, "MERGED"); err != nil || r.audit.Count(ports.FactSessionRevoked) != before {
		t.Errorf("ending nothing: %v, %d entries", err, r.audit.Count(ports.FactSessionRevoked)-before)
	}
}

func TestOnlyTheRightReasonsAndTheRightContextEndSessions(t *testing.T) {
	r := newRig(t, defaultBudget)
	patient := ids.New()
	staff := principal.With(t.Context(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Role: "admin", Clinic: r.clinic})
	for _, why := range []string{"SIGN_OUT", "IDLE", "EXPIRED", "", "whatever I like"} {
		if err := r.svc.EndSessionsFor(staff, patient, why); !errors.Is(err, app.ErrBadReason) {
			t.Errorf("%q: %v", why, err)
		}
	}
	if err := r.svc.EndSessionsFor(t.Context(), patient, "MERGED"); !errors.Is(err, app.ErrNoClinic) {
		t.Errorf("no principal: %v", err)
	}
	platform := principal.With(t.Context(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
	if err := r.svc.EndSessionsFor(platform, patient, "MERGED"); !errors.Is(err, app.ErrNoClinic) {
		t.Errorf("no clinic: %v", err)
	}
}

func TestASessionOfOneClinicIsNotAnotherClinics(t *testing.T) {
	r := newRig(t, defaultBudget)
	other := ids.New()
	r.clinics.Open(other, domain.CodeBudget{})
	patient := ids.New()
	in := r.signIn(phoneA, "10.0.0.1")
	ctx, _, _ := r.authenticate(in.Token, app.UserAction)
	_ = r.svc.BindPatient(ctx, patient)

	// The same patient id at another clinic: ending their sessions there touches nothing here.
	otherAdmin := principal.With(t.Context(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Role: "admin", Clinic: other})
	if err := r.svc.EndSessionsFor(otherAdmin, patient, "ADMIN_REVOKED"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.authenticate(in.Token, app.UserAction); err != nil {
		t.Errorf("another clinic's admin ended this clinic's session: %v", err)
	}
}

// ---- T14: nothing secret is written down ----

func TestNoCodeCookieOrPhoneNumberIsLoggedRecordedOrRaised(t *testing.T) {
	r := newRig(t, domain.CodeBudget{Daily: 1000, ReservedPercent: 20})
	r.msg.FailSend = nil
	var secrets []string
	for i := range 3 {
		in := r.signIn(phoneN(10+i), ipN(i))
		code := r.msg.Sent()[len(r.msg.Sent())-1].Code
		secrets = append(secrets, in.Token, code)
	}
	// Failure paths too: a wrong code, a send failure, a limit running out, a failed date of birth.
	_, _ = r.verify(phoneN(10), "999999", ipN(0))
	r.msg.FailSend = errors.New("provider down")
	_, _ = r.ask(phoneN(50), ipN(50))
	r.msg.FailSend = nil
	for range 3 {
		_, _ = r.ask(phoneN(10), ipN(0))
	}
	ctx, _, _ := r.authenticate(secrets[0], app.UserAction)
	for range 7 {
		_, _, _ = r.svc.DOBAttempt(ctx)
	}
	_ = r.svc.BindPatient(ctx, ids.New())
	_ = r.svc.SignOut(ctx)

	phones := []string{"712345678", "0712345678", "254712345678", "+254712345678"}
	for i := range 3 {
		n := phoneN(10 + i) // 0700000010 and so on
		phones = append(phones, n, n[1:], "254"+n[1:])
	}

	var seen strings.Builder
	seen.WriteString(r.logs.String())
	for _, row := range r.audit.Rows() {
		fmt.Fprintf(&seen, "%+v\n", row)
	}
	for _, ev := range r.events.All() {
		b, _ := json.Marshal(ev)
		seen.Write(b)
	}
	for _, k := range r.rates.Keys {
		seen.WriteString(hex.EncodeToString(k))
	}
	for _, c := range r.store.Challenges() {
		fmt.Fprintf(&seen, "%x %x %x %q", c.PhoneHash, c.CodeHash, c.IPHash, c.ReturnTo)
	}
	for _, s := range r.store.Sessions() {
		fmt.Fprintf(&seen, "%x %x %x %x %x", s.TokenHash, s.PhoneHash, s.PhoneEnc, s.UAHash, s.IPHash)
	}
	text := seen.String()
	for _, s := range append(secrets, phones...) {
		if strings.Contains(text, s) {
			t.Errorf("%q appears where nothing secret may", s)
		}
	}
	if !strings.Contains(r.logs.String(), "provider down") {
		t.Error("the log scrape saw no log lines at all, so it proves nothing")
	}
	for _, raw := range []string{"10.0.0.1", "Mozilla"} {
		if strings.Contains(text, raw) {
			t.Errorf("the address or browser %q is stored in the clear", raw)
		}
	}
}

func TestTheStoreHoldsHashesOfTheRightShape(t *testing.T) {
	r := newRig(t, defaultBudget)
	r.signIn(phoneA, "10.0.0.1")
	c, s := r.store.Challenges()[0], r.store.Sessions()[0]
	for name, h := range map[string][]byte{"phone": c.PhoneHash, "code": c.CodeHash, "ip": c.IPHash, "session token": s.TokenHash, "session phone": s.PhoneHash, "ua": s.UAHash, "session ip": s.IPHash} {
		if len(h) != 32 {
			t.Errorf("%s hash has %d bytes", name, len(h))
		}
	}
	if string(c.PhoneHash) != string(s.PhoneHash) {
		t.Error("the same phone hashed two ways")
	}
	if app.Equal(c.PhoneHash, c.CodeHash) || app.Equal(c.PhoneHash, c.IPHash) {
		t.Error("different things hash alike")
	}
}
