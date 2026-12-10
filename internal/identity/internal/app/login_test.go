package app_test

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

var defaultBudget = domain.DefaultCodeBudget

// ---- T2: the life of a code ----

func TestARightCodeStartsAPhoneVerifiedSession(t *testing.T) {
	r := newRig(t, defaultBudget)
	sent, err := r.ask(phoneA, "10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if sent.ResendAfter != 30*time.Second || sent.ExpiresAt != start.Add(10*time.Minute) {
		t.Errorf("resend after %s, expires %s", sent.ResendAfter, sent.ExpiresAt.Sub(start))
	}
	msg, _ := r.msg.Last()
	if msg.Phone != "+254712345678" || msg.Clinic != r.clinic || msg.Language != domain.English || len(msg.Code) != 6 {
		t.Errorf("the message: %+v", msg)
	}

	in, err := r.verify("+254 712 345 678", msg.Code, "10.0.0.1") // typed differently, still the same phone
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Token) != 43 || in.ExpiresAt != start.Add(2*time.Hour) {
		t.Errorf("token of %d characters, expires %s", len(in.Token), in.ExpiresAt.Sub(start))
	}
	sessions := r.store.Sessions()
	if len(sessions) != 1 || sessions[0].State != domain.PhoneVerified || !sessions[0].Patient.IsZero() {
		t.Fatalf("sessions: %+v", sessions)
	}
	if got := r.audit.Count(ports.FactOTPRequested); got != 1 {
		t.Errorf("%d otp.requested entries", got)
	}
	last := r.audit.Rows()[len(r.audit.Rows())-1]
	if last.Fact != ports.FactLoginSucceeded || last.Session != sessions[0].ID || last.Subject.ID != sessions[0].ID {
		t.Errorf("the sign-in is recorded as %+v", last)
	}
}

func TestACodeWorksOnce(t *testing.T) {
	r := newRig(t, defaultBudget)
	if _, err := r.ask(phoneA, "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	code := r.lastCode()
	if _, err := r.verify(phoneA, code, "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.verify(phoneA, code, "10.0.0.1"); !errors.Is(err, app.ErrInvalidCode) {
		t.Errorf("the code worked twice: %v", err)
	}
	if n := len(r.store.Sessions()); n != 1 {
		t.Errorf("%d sessions from one code", n)
	}
}

func TestAChallengeTakesFiveTries(t *testing.T) {
	t.Run("the fifth may be right", func(t *testing.T) {
		r := newRig(t, defaultBudget)
		_, _ = r.ask(phoneA, "10.0.0.1")
		code := r.lastCode()
		for range 4 {
			if _, err := r.verify(phoneA, wrong(code), "10.0.0.1"); !errors.Is(err, app.ErrInvalidCode) {
				t.Fatal(err)
			}
		}
		if _, err := r.verify(phoneA, code, "10.0.0.1"); err != nil {
			t.Errorf("the fifth try with the right code: %v", err)
		}
	})
	t.Run("after five wrong ones even the right code is too late", func(t *testing.T) {
		r := newRig(t, defaultBudget)
		_, _ = r.ask(phoneA, "10.0.0.1")
		code := r.lastCode()
		for range 5 {
			_, _ = r.verify(phoneA, wrong(code), "10.0.0.1")
		}
		if _, err := r.verify(phoneA, code, "10.0.0.1"); !errors.Is(err, app.ErrInvalidCode) {
			t.Errorf("the right code after five wrong ones: %v", err)
		}
		if c := r.store.Challenges()[0]; c.Attempts != 5 {
			t.Errorf("%d tries recorded", c.Attempts)
		}
		if len(r.store.Sessions()) != 0 {
			t.Error("a session was made")
		}
	})
}

// wrong returns six digits that are not code.
func wrong(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

func TestACodeExpiresAtTenMinutes(t *testing.T) {
	for _, tc := range []struct {
		after time.Duration
		ok    bool
	}{
		{10*time.Minute - time.Second, true},
		{10 * time.Minute, false},
		{time.Hour, false},
	} {
		r := newRig(t, defaultBudget)
		_, _ = r.ask(phoneA, "10.0.0.1")
		code := r.lastCode()
		r.advance(tc.after)
		_, err := r.verify(phoneA, code, "10.0.0.1")
		if (err == nil) != tc.ok {
			t.Errorf("after %s: %v, want ok=%v", tc.after, err, tc.ok)
		}
	}
}

func TestAskingAgainReplacesTheEarlierCode(t *testing.T) {
	r := newRig(t, defaultBudget)
	_, _ = r.ask(phoneA, "10.0.0.1")
	first := r.lastCode()
	r.advance(31 * time.Second)
	if _, err := r.ask(phoneA, "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	second := r.lastCode()
	if first == second {
		t.Skip("two random codes were equal") // one in a million
	}
	if _, err := r.verify(phoneA, first, "10.0.0.1"); !errors.Is(err, app.ErrInvalidCode) {
		t.Errorf("the earlier code still worked: %v", err)
	}
	if _, err := r.verify(phoneA, second, "10.0.0.1"); err != nil {
		t.Errorf("the newer code: %v", err)
	}
}

func TestACodeIsOnlyForItsPhoneAndItsClinic(t *testing.T) {
	r := newRig(t, defaultBudget)
	other := ids.New()
	r.clinics.Open(other, domain.CodeBudget{})
	_, _ = r.ask(phoneA, "10.0.0.1")
	code := r.lastCode()
	if _, err := r.verify(phoneB, code, "10.0.0.1"); !errors.Is(err, app.ErrInvalidCode) {
		t.Errorf("another phone: %v", err)
	}
	if _, err := r.svc.VerifyCode(r.ctx("10.0.0.1"), app.CodeCheck{Clinic: other, Phone: phoneA, Code: code}); !errors.Is(err, app.ErrInvalidCode) {
		t.Errorf("another clinic: %v", err)
	}
}

func TestOnlyOneOfManyConcurrentRightCodesGetsIn(t *testing.T) {
	r := newRig(t, defaultBudget)
	_, _ = r.ask(phoneA, "10.0.0.1")
	code := r.lastCode()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners int
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.verify(phoneA, code, "10.0.0.1"); err == nil {
				mu.Lock()
				winners++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if winners != 1 || len(r.store.Sessions()) != 1 {
		t.Errorf("%d winners, %d sessions", winners, len(r.store.Sessions()))
	}
}

// ---- T3: one answer for every failure ----

func TestEveryFailedCodeGivesTheSameAnswer(t *testing.T) {
	r := newRig(t, defaultBudget)
	_, _ = r.ask(phoneA, "10.0.0.1")
	code := r.lastCode()
	_, _ = r.ask(phoneB, "10.0.0.2")
	r.advance(11 * time.Minute) // both codes have expired now
	usedUp := newRig(t, defaultBudget)
	_, _ = usedUp.ask(phoneA, "10.0.0.1")
	usedCode := usedUp.lastCode()
	_, _ = usedUp.verify(phoneA, usedCode, "10.0.0.1")

	cases := map[string]error{}
	_, cases["wrong"] = newRigWithCode(t).verify(phoneA, "123456", "10.0.0.1")
	_, cases["expired"] = r.verify(phoneA, code, "10.0.0.1")
	_, cases["already used"] = usedUp.verify(phoneA, usedCode, "10.0.0.1")
	_, cases["never asked for"] = newRig(t, defaultBudget).verify(phoneA, "123456", "10.0.0.1")
	_, cases["malformed code"] = r.verify(phoneA, "12345", "10.0.0.1")
	_, cases["letters"] = r.verify(phoneA, "12345a", "10.0.0.1")
	_, cases["malformed phone"] = r.verify("not a phone", "123456", "10.0.0.1")
	_, cases["a landline"] = r.verify("0202 345 678", "123456", "10.0.0.1")
	for name, err := range cases {
		if err != app.ErrInvalidCode { // the very same error, not one wrapping detail
			t.Errorf("%s: %v", name, err)
		}
	}
}

// newRigWithCode is a rig where phoneA has asked for a code, whose value the caller does not need.
func newRigWithCode(t *testing.T) *rig {
	r := newRig(t, defaultBudget)
	if _, err := r.ask(phoneA, "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAskingForACodeLooksTheSameForEveryPhone(t *testing.T) {
	r := newRig(t, defaultBudget)
	r.signIn(phoneA, "10.0.0.1") // phoneA is known to the system now; phoneB is not
	r.advance(time.Minute)
	known, errK := r.ask(phoneA, "10.0.0.2")
	unknown, errU := r.ask(phoneB, "10.0.0.3")
	if errK != nil || errU != nil {
		t.Fatal(errK, errU)
	}
	if known.ResendAfter != unknown.ResendAfter || known.ExpiresAt.Sub(r.clock.Now()) != unknown.ExpiresAt.Sub(r.clock.Now()) {
		t.Errorf("known %+v, unknown %+v", known, unknown)
	}
	rows := r.audit.Rows()
	a, b := rows[len(rows)-2], rows[len(rows)-1]
	if a.Fact != b.Fact || a.ActorKind != b.ActorKind || a.Subject.Kind != b.Subject.Kind {
		t.Errorf("recorded differently: %+v and %+v", a, b)
	}
}

func TestBadRequestsAreRefusedBeforeAnythingIsSpent(t *testing.T) {
	r := newRig(t, defaultBudget)
	for name, tc := range map[string]struct {
		in   app.CodeRequest
		want error
	}{
		"a landline":          {app.CodeRequest{Clinic: r.clinic, Phone: "0202 345 678"}, app.ErrBadPhone},
		"a foreign number":    {app.CodeRequest{Clinic: r.clinic, Phone: "+44 7911 123456"}, app.ErrBadPhone},
		"letters":             {app.CodeRequest{Clinic: r.clinic, Phone: "call me"}, app.ErrBadPhone},
		"nothing":             {app.CodeRequest{Clinic: r.clinic}, app.ErrBadPhone},
		"an unknown language": {app.CodeRequest{Clinic: r.clinic, Phone: phoneA, Language: "fr"}, app.ErrBadInput},
		"an open redirect":    {app.CodeRequest{Clinic: r.clinic, Phone: phoneA, ReturnTo: "//evil.example/x"}, app.ErrBadInput},
		"a full address":      {app.CodeRequest{Clinic: r.clinic, Phone: phoneA, ReturnTo: "https://evil.example"}, app.ErrBadInput},
		"no clinic":           {app.CodeRequest{Phone: phoneA}, app.ErrClinicUnavailable},
		"an unknown clinic":   {app.CodeRequest{Clinic: ids.New(), Phone: phoneA}, app.ErrClinicUnavailable},
	} {
		if _, err := r.svc.RequestCode(r.ctx("10.0.0.1"), tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if len(r.rates.Keys) != 0 || len(r.msg.Sent()) != 0 || len(r.store.Challenges()) != 0 || len(r.audit.Rows()) != 0 {
		t.Error("a refused request still counted, sent, stored or recorded something")
	}
}

func TestAClosedClinicTakesNoCodesAndGivesNoSessions(t *testing.T) {
	r := newRig(t, defaultBudget)
	code := func() string { _, _ = r.ask(phoneA, "10.0.0.1"); return r.lastCode() }()
	r.clinics.Close(r.clinic)
	if _, err := r.ask(phoneA, "10.0.0.1"); !errors.Is(err, app.ErrClinicUnavailable) {
		t.Errorf("asking: %v", err)
	}
	if _, err := r.verify(phoneA, code, "10.0.0.1"); !errors.Is(err, app.ErrClinicUnavailable) {
		t.Errorf("verifying: %v", err)
	}
}

func TestAContextWithNoRequestIsABug(t *testing.T) {
	r := newRig(t, defaultBudget)
	if _, err := r.svc.RequestCode(t.Context(), app.CodeRequest{Clinic: r.clinic, Phone: phoneA}); !errors.Is(err, app.ErrNoRequest) {
		t.Errorf("RequestCode: %v", err)
	}
	if _, err := r.svc.VerifyCode(t.Context(), app.CodeCheck{Clinic: r.clinic, Phone: phoneA, Code: "123456"}); !errors.Is(err, app.ErrNoRequest) {
		t.Errorf("VerifyCode: %v", err)
	}
}

func TestACodeThatCannotBeSentSaysSo(t *testing.T) {
	r := newRig(t, defaultBudget)
	r.msg.FailSend = errors.New("the provider is down")
	if _, err := r.ask(phoneA, "10.0.0.1"); !errors.Is(err, app.ErrSendFailed) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(r.logs.String(), "the provider is down") == false {
		t.Error("the failure was not logged for the operator")
	}
	if len(r.store.Challenges()) != 1 {
		t.Error("the code was not kept, so nobody can see that it was made")
	}
}

// ---- T4: limits and budgets ----

func TestAPhoneGetsFiveCodesAnHourAndTenADayWithAPauseBetween(t *testing.T) {
	r := newRig(t, domain.CodeBudget{Daily: 1000, ReservedPercent: 20})
	ask := func() error { _, err := r.ask(phoneA, "10.0.0.1"); return err }
	tooMany := func(want time.Duration) {
		t.Helper()
		var e *app.TooManyTriesError
		if err := ask(); !errors.As(err, &e) || e.RetryAfter != want {
			t.Fatalf("got %v, want a wait of %s", err, want)
		}
	}

	if err := ask(); err != nil {
		t.Fatal(err)
	}
	r.advance(10 * time.Second)
	tooMany(20 * time.Second) // the pause before "Send again"
	r.advance(20 * time.Second)
	for range 4 { // codes 2 to 5, 30 seconds apart
		if err := ask(); err != nil {
			t.Fatal(err)
		}
		r.advance(30 * time.Second)
	}
	// Five codes in the last two and a half minutes: the sixth waits until the first is an hour old.
	tooMany(time.Hour - 2*time.Minute - 30*time.Second)

	// Two hours on, the hour is clear: five more codes make ten inside the day.
	r.advance(2 * time.Hour)
	for i := range 5 {
		if err := ask(); err != nil {
			t.Fatalf("code %d: %v", i+6, err)
		}
		r.advance(30 * time.Second)
	}
	r.advance(time.Hour + time.Minute) // clear of the hour again, not of the day
	// An eleventh waits until the first of the ten is a day old.
	tooMany(24*time.Hour - r.clock.Now().Sub(start))
	r.advance(24 * time.Hour)
	if err := ask(); err != nil {
		t.Errorf("a day later: %v", err)
	}
}

func TestOnePhoneWrittenThreeWaysIsOnePhone(t *testing.T) {
	r := newRig(t, defaultBudget)
	if _, err := r.ask("0712 345 678", "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"712345678", "+254712345678", "254-712-345-678", "00254 712 345 678"} {
		if _, err := r.ask(other, "10.0.0.2"); !errors.Is(err, app.ErrTooManyTries) {
			t.Errorf("%s dodged the pause: %v", other, err)
		}
	}
}

func TestARefusalOnOneLimitSpendsNothingOnTheOthers(t *testing.T) {
	r := newRig(t, domain.CodeBudget{Daily: 1000, ReservedPercent: 20})
	for i := range 60 { // one address, sixty phones: its hour is full
		if _, err := r.ask(phoneN(i), "10.0.0.1"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if _, err := r.ask(phoneB, "10.0.0.1"); !errors.Is(err, app.ErrTooManyTries) {
		t.Fatalf("the sixty-first from one address: %v", err)
	}
	sentBefore := len(r.msg.Sent())
	// The phone that was refused is untouched: from another address it asks at once, with no pause.
	if _, err := r.ask(phoneB, "10.0.0.2"); err != nil {
		t.Errorf("the refusal used up phone B's allowance: %v", err)
	}
	if len(r.msg.Sent()) != sentBefore+1 {
		t.Error("no code was sent")
	}
}

func TestTheClinicsDayOfCodesHasAReservedShare(t *testing.T) {
	r := newRig(t, domain.CodeBudget{Daily: 10, ReservedPercent: 20}) // 8 for anyone, 2 more for bookings
	for i := range 8 {
		if _, err := r.ask(phoneN(i), ipN(i)); err != nil {
			t.Fatalf("code %d: %v", i+1, err)
		}
	}
	// The ninth patient with no booking is turned away, and told it is the clinic's day, not theirs.
	var tooMany *app.TooManyTriesError
	err := func() error { _, err := r.ask(phoneN(100), ipN(100)); return err }()
	if !errors.Is(err, app.ErrBudgetUsedUp) || errors.As(err, &tooMany) {
		t.Fatalf("the ninth code: %v", err)
	}
	// A patient with a booking still gets in, twice, then the day is truly over for everyone.
	for i := 200; i < 202; i++ {
		ph, _ := domain.NormalisePhone(phoneN(i))
		r.bookings.Add(r.clinic, ph)
		if _, err := r.ask(phoneN(i), ipN(i)); err != nil {
			t.Fatalf("a booked patient was turned away: %v", err)
		}
	}
	ph, _ := domain.NormalisePhone(phoneN(300))
	r.bookings.Add(r.clinic, ph)
	if _, err := r.ask(phoneN(300), ipN(300)); !errors.Is(err, app.ErrBudgetUsedUp) {
		t.Errorf("a booked patient after the whole budget: %v", err)
	}
	if got := len(r.msg.Sent()); got != 10 {
		t.Errorf("%d codes sent against a budget of 10", got)
	}

	// The admin hears at 80 percent of what patients can use (7 of 8) and when it is used up (8),
	// once each, however many are turned away afterwards.
	thresholds := r.events.OfType(ports.EventCodeBudgetThreshold)
	if len(thresholds) != 2 {
		t.Fatalf("%d threshold events", len(thresholds))
	}
	for i, want := range []domain.CodeBudgetThreshold{{Percent: 80, Day: "2026-12-10", Used: 7, Limit: 8}, {Percent: 100, Day: "2026-12-10", Used: 8, Limit: 8}} {
		if thresholds[i].Payload != want || thresholds[i].Clinic != r.clinic {
			t.Errorf("event %d: %+v", i, thresholds[i])
		}
	}
	if got := len(r.events.OfType(ports.EventAuthAnomaly)); got != 1 {
		t.Errorf("%d anomaly events for the clinic's day running out; want 1 for the hour", got)
	}
	if r.audit.Count(ports.FactRateLimitTrip) != 1 {
		t.Errorf("%d limit-reached entries, want 1", r.audit.Count(ports.FactRateLimitTrip))
	}

	// Midnight in Nairobi: a new day.
	r.advance(15 * time.Hour)
	if _, err := r.ask(phoneN(500), ipN(500)); err != nil {
		t.Errorf("the next day: %v", err)
	}
}

func TestAPumpingAttackStopsAtTheBudget(t *testing.T) {
	r := newRig(t, defaultBudget) // 200 a day, 160 for anyone
	sent, refused := 0, 0
	for i := range 600 { // 600 different phones from 600 different addresses
		_, err := r.ask(phoneN(i), ipN(i))
		switch {
		case err == nil:
			sent++
		case errors.Is(err, app.ErrBudgetUsedUp):
			refused++
		default:
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if sent != 160 || refused != 440 || len(r.msg.Sent()) != 160 {
		t.Errorf("sent %d, refused %d, messages %d", sent, refused, len(r.msg.Sent()))
	}
	if r.solved == 0 {
		t.Error("the clinic ran past half its day without anyone being asked for a proof of work")
	}
	if got := len(r.events.OfType(ports.EventCodeBudgetThreshold)); got != 2 {
		t.Errorf("%d alerts", got)
	}
}

func TestAddressesAreLimitedAcrossPhones(t *testing.T) {
	r := newRig(t, domain.CodeBudget{Daily: 1000, ReservedPercent: 20})
	var tooMany *app.TooManyTriesError
	for i := range 60 {
		if _, err := r.ask(phoneN(i), "10.0.0.1"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	_, err := r.ask(phoneN(61), "10.0.0.1")
	if !errors.As(err, &tooMany) || tooMany.RetryAfter <= 0 {
		t.Fatalf("got %v", err)
	}
	if len(r.events.OfType(ports.EventAuthAnomaly)) != 1 {
		t.Error("an address running out of requests did not raise an anomaly")
	}
	r.advance(time.Hour + time.Second)
	if _, err := r.ask(phoneN(62), "10.0.0.1"); err != nil {
		t.Errorf("an hour later: %v", err)
	}
}

// ---- the bot challenge ----

func TestAProofOfWorkIsAskedForWhenAPhoneAsksAgainAndNotBefore(t *testing.T) {
	r := newRig(t, defaultBudget)
	request := func(in app.CodeRequest) error {
		in.Clinic, in.Phone = r.clinic, phoneA
		_, err := r.svc.RequestCode(r.ctx("10.0.0.1"), in)
		return err
	}
	for i := range 2 {
		if err := request(app.CodeRequest{}); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		r.advance(31 * time.Second)
	}
	if r.solved != 0 {
		t.Fatal("a proof was asked for before the phone had asked twice")
	}

	// The third is where the page starts to ask the browser for work.
	var need *app.ChallengeRequiredError
	err := request(app.CodeRequest{})
	if !errors.As(err, &need) || !errors.Is(err, app.ErrChallengeRequired) {
		t.Fatalf("the third request: %v", err)
	}
	c := need.Challenge
	if c.Bits != 8 || c.ExpiresAt != r.clock.Now().Add(2*time.Minute).Truncate(time.Second) {
		t.Errorf("challenge: %d bits, expires in %s", c.Bits, c.ExpiresAt.Sub(r.clock.Now()))
	}
	sent := len(r.msg.Sent())

	// None of these is an answer.
	flipped := []byte(c.Token)
	flipped[len(flipped)-3] ^= 1
	// A genuine challenge, signed with the same key, but made for another clinic.
	pow := app.ProofOfWork{Secrets: app.Secrets{Hasher: hasher(t)}, Clock: r.clock, Bits: 8, Lifetime: 2 * time.Minute}
	elsewhere, _ := pow.Issue(ids.New(), "+254712345678")
	good := solve(c)
	for name, p := range map[string]*app.Proof{
		"a wrong answer":             {Token: c.Token, Solution: "not-an-answer"},
		"no answer":                  {Token: c.Token},
		"a changed token":            {Token: string(flipped), Solution: solve(app.Challenge{Token: string(flipped), Bits: 8})},
		"no token":                   {Solution: good},
		"a token from nowhere":       {Token: "x.y", Solution: good},
		"a token for another clinic": {Token: elsewhere.Token, Solution: solve(elsewhere)},
	} {
		if err := request(app.CodeRequest{Proof: p}); !errors.Is(err, app.ErrChallengeRequired) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(r.msg.Sent()) != sent {
		t.Fatal("a code was sent for a wrong proof")
	}

	// Late is too late.
	r.advance(2*time.Minute + time.Second)
	if err := request(app.CodeRequest{Proof: &app.Proof{Token: c.Token, Solution: good}}); !errors.Is(err, app.ErrChallengeRequired) {
		t.Errorf("an expired challenge: %v", err)
	}

	// The right answer to a fresh one works.
	err = request(app.CodeRequest{})
	if !errors.As(err, &need) {
		t.Fatal(err)
	}
	if err := request(app.CodeRequest{Proof: &app.Proof{Token: need.Challenge.Token, Solution: solve(need.Challenge)}}); err != nil {
		t.Fatalf("the right proof: %v", err)
	}
	if len(r.msg.Sent()) != sent+1 {
		t.Error("the code was not sent")
	}
}

func TestAProofIsForOneClinicAndOnePhone(t *testing.T) {
	r := newRig(t, defaultBudget)
	pow := app.ProofOfWork{Secrets: app.Secrets{Hasher: hasher(t)}, Clock: r.clock, Bits: 8, Lifetime: 2 * time.Minute}
	phone, _ := domain.NormalisePhone(phoneA)
	otherPhone, _ := domain.NormalisePhone(phoneB)
	c, err := pow.Issue(r.clinic, phone)
	if err != nil {
		t.Fatal(err)
	}
	sol := solve(c)
	if !pow.Check(r.clinic, phone, c.Token, sol) {
		t.Fatal("the right answer was refused")
	}
	if pow.Check(r.clinic, otherPhone, c.Token, sol) {
		t.Error("another phone's proof was accepted")
	}
	if pow.Check(ids.New(), phone, c.Token, sol) {
		t.Error("another clinic's proof was accepted")
	}
	harder := pow
	harder.Bits = 12
	if harder.Check(r.clinic, phone, c.Token, sol) {
		t.Error("a proof easier than the service now asks for was accepted")
	}
	r.advance(2*time.Minute - time.Second)
	if !pow.Check(r.clinic, phone, c.Token, sol) {
		t.Error("the proof was refused a second before it expired")
	}
	r.advance(time.Second)
	if pow.Check(r.clinic, phone, c.Token, sol) {
		t.Error("the proof was accepted at its expiry")
	}
	// Tokens are not all alike, and not guessable from the clinic and phone.
	c2, _ := pow.Issue(r.clinic, phone)
	if c.Token == c2.Token {
		t.Error("two challenges had the same token")
	}
	if strings.Contains(c.Token, "712345678") || bytes.Contains([]byte(c.Token), []byte(phone.String())) {
		t.Error("the token carries the phone number")
	}
}

// ---- return-to ----

func TestTheReturnAddressComesBackWithTheSession(t *testing.T) {
	r := newRig(t, defaultBudget)
	if _, err := r.svc.RequestCode(r.ctx("10.0.0.1"), app.CodeRequest{Clinic: r.clinic, Phone: phoneA, ReturnTo: "/shifa/health-history?step=2"}); err != nil {
		t.Fatal(err)
	}
	in, err := r.verify(phoneA, r.lastCode(), "10.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if in.ReturnTo != "/shifa/health-history?step=2" {
		t.Errorf("return to %q", in.ReturnTo)
	}
	// Without one, there is none.
	r.advance(time.Minute)
	_, _ = r.ask(phoneA, "10.0.0.1")
	if in, err = r.verify(phoneA, r.lastCode(), "10.0.0.1"); err != nil || in.ReturnTo != "" {
		t.Errorf("return to %q, %v", in.ReturnTo, err)
	}
}

func TestSwahiliAndTheLinkTravelThrough(t *testing.T) {
	r := newRig(t, defaultBudget)
	if _, err := r.svc.RequestCode(r.ctx("10.0.0.1"), app.CodeRequest{Clinic: r.clinic, Phone: phoneA, Language: "sw"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := r.msg.Last(); m.Language != domain.Swahili {
		t.Errorf("the code went out in %q", m.Language)
	}
	link := ids.New()
	if _, err := r.svc.VerifyCode(r.ctx("10.0.0.1"), app.CodeCheck{Clinic: r.clinic, Phone: phoneA, Code: r.lastCode(), Link: link}); err != nil {
		t.Fatal(err)
	}
	if got := r.msg.LinksUsed(); len(got) != 1 || got[0] != link || r.store.Sessions()[0].ViaLink != link {
		t.Errorf("links used %v, session via %v", got, r.store.Sessions()[0].ViaLink)
	}
	// Messaging failing to hear about the link never fails the sign-in.
	r.advance(time.Minute)
	r.msg.FailLink = errors.New("messaging is down")
	_, _ = r.ask(phoneA, "10.0.0.1")
	if _, err := r.svc.VerifyCode(r.ctx("10.0.0.1"), app.CodeCheck{Clinic: r.clinic, Phone: phoneA, Code: r.lastCode(), Link: ids.New()}); err != nil {
		t.Errorf("a link that could not be reported failed the sign-in: %v", err)
	}
}

// ---- trying codes is limited too ----

func TestCodesCanOnlyBeTriedSoOftenFromOneAddress(t *testing.T) {
	r := newRig(t, defaultBudget)
	var tooMany *app.TooManyTriesError
	for i := range 120 {
		if _, err := r.verify(phoneN(i), "123456", "10.0.0.1"); err != app.ErrInvalidCode {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if _, err := r.verify(phoneA, "123456", "10.0.0.1"); !errors.As(err, &tooMany) {
		t.Fatalf("the 121st try: %v", err)
	}
	if len(r.events.OfType(ports.EventAuthAnomaly)) != 1 {
		t.Error("no anomaly was raised for guessing from one address")
	}
	// Another address is not affected, and the right code from it still works.
	_, _ = r.ask(phoneA, "10.0.0.2")
	if _, err := r.verify(phoneA, r.lastCode(), "10.0.0.2"); err != nil {
		t.Errorf("another address: %v", err)
	}
}
