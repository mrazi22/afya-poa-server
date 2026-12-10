package domain

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

var t0 = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

func newChallenge() Challenge {
	return NewChallenge(ids.New(), ids.New(), []byte("phone"), []byte("code"), nil, "", t0)
}

// The numbers of design decision ID2 are written out here, not read from the constants, so a change
// to them has to change a test too.
func TestAChallengeFollowsDecisionID2(t *testing.T) {
	c := newChallenge()
	if c.MaxAttempts != 5 || c.ExpiresAt != t0.Add(10*time.Minute) {
		t.Errorf("tries %d, expires %s", c.MaxAttempts, c.ExpiresAt.Sub(t0))
	}
	if CodeDigits != 6 {
		t.Errorf("a code has %d digits", CodeDigits)
	}
}

func TestACodeIsOpenUntilTheMomentItExpires(t *testing.T) {
	c := newChallenge()
	for _, tc := range []struct {
		at   time.Duration
		open bool
	}{
		{0, true},
		{10*time.Minute - time.Nanosecond, true},
		{10 * time.Minute, false}, // the moment of expiry is already too late
		{time.Hour, false},
		{-time.Second, true}, // a clock that stepped back must not close a fresh code
	} {
		if got := c.Open(t0.Add(tc.at)); got != tc.open {
			t.Errorf("open at %s: got %v, want %v", tc.at, got, tc.open)
		}
	}
}

func TestARightCodeWorksOnce(t *testing.T) {
	c := newChallenge()
	used, res := c.Try(t0.Add(time.Minute), true)
	if res != CodeAccepted || used.ConsumedAt != t0.Add(time.Minute) || used.Attempts != 1 {
		t.Fatalf("first try: %v, %+v", res, used)
	}
	again, res := used.Try(t0.Add(2*time.Minute), true)
	if res != CodeClosed || again.Attempts != 1 {
		t.Errorf("a used code worked again, or spent a try: %v, %+v", res, again)
	}
}

func TestTheFifthWrongCodeClosesTheChallengeForGood(t *testing.T) {
	c := newChallenge()
	for i := 1; i <= 5; i++ {
		var res CodeResult
		c, res = c.Try(t0.Add(time.Duration(i)*time.Second), false)
		if res != CodeWrong || c.Attempts != i {
			t.Fatalf("wrong try %d: %v, attempts %d", i, res, c.Attempts)
		}
	}
	// The right code now is too late, and spends nothing.
	closed, res := c.Try(t0.Add(time.Minute), true)
	if res != CodeClosed || closed.Attempts != 5 || !closed.ConsumedAt.IsZero() {
		t.Errorf("after five wrong tries: %v, %+v", res, closed)
	}
}

func TestTheFifthTryMayStillBeRight(t *testing.T) {
	c := newChallenge()
	for i := 0; i < 4; i++ {
		c, _ = c.Try(t0, false)
	}
	if _, res := c.Try(t0, true); res != CodeAccepted {
		t.Errorf("the fifth try with the right code: %v", res)
	}
}

func TestAnExpiredCodeIsClosedWhateverIsTyped(t *testing.T) {
	c := newChallenge()
	for _, matched := range []bool{true, false} {
		got, res := c.Try(t0.Add(CodeLifetime), matched)
		if res != CodeClosed || got.Attempts != 0 {
			t.Errorf("matched %v after expiry: %v, %+v", matched, res, got)
		}
	}
}

func TestLanguages(t *testing.T) {
	for in, want := range map[string]Language{"": English, "en": English, "sw": Swahili} {
		if got, ok := ParseLanguage(in); !ok || got != want {
			t.Errorf("%q: %q, %v", in, got, ok)
		}
	}
	for _, bad := range []string{"EN", "fr", "en ", "english"} {
		if _, ok := ParseLanguage(bad); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func newSession() Session {
	return NewSession(ids.New(), ids.New(), []byte("tok"), []byte("ph"), []byte("enc"), nil, nil, ids.ID{}, t0)
}

// The numbers of design decision ID4, written out.
func TestASessionFollowsDecisionID4(t *testing.T) {
	s := newSession()
	if s.State != PhoneVerified || !s.Patient.IsZero() {
		t.Errorf("a new session is %s with patient %v", s.State, s.Patient)
	}
	if s.ExpiresAt != t0.Add(2*time.Hour) || IdleTimeout != 15*time.Minute {
		t.Errorf("absolute %s, idle %s", s.ExpiresAt.Sub(t0), IdleTimeout)
	}
}

func TestASessionEndsAtItsLimitsNotAfter(t *testing.T) {
	s := newSession()
	for _, tc := range []struct {
		name string
		at   time.Duration
		want Standing
	}{
		{"just made", 0, Live},
		{"a moment before the idle limit", 15*time.Minute - time.Nanosecond, Live},
		{"at the idle limit", 15 * time.Minute, IdledOut},
		{"long idle", time.Hour, IdledOut},
		{"a moment before the absolute limit", 2*time.Hour - time.Nanosecond, IdledOut}, // nothing touched it
		{"at the absolute limit", 2 * time.Hour, TimedOut},
	} {
		if got := s.Standing(t0.Add(tc.at)); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestABusySessionStillEndsAtTheAbsoluteLimit(t *testing.T) {
	s := newSession()
	s.LastSeenAt = t0.Add(2*time.Hour - time.Minute) // active until a minute ago
	if got := s.Standing(t0.Add(2*time.Hour - time.Second)); got != Live {
		t.Errorf("a busy session a second before the limit: %d", got)
	}
	if got := s.Standing(t0.Add(2 * time.Hour)); got != TimedOut {
		t.Errorf("a busy session at the limit: %d", got)
	}
	if s.IdleExpiresAt() != t0.Add(2*time.Hour) {
		t.Errorf("the idle time ran past the absolute limit: %s", s.IdleExpiresAt().Sub(t0))
	}
}

func TestAnEndedSessionIsOverAndTheReasonsAreChosenByTheCause(t *testing.T) {
	s := newSession()
	s.State = Ended
	if s.Standing(t0) != Over {
		t.Error("an ended session was live")
	}
	if IdledOut.ReasonEnded() != EndIdle || TimedOut.ReasonEnded() != EndExpired {
		t.Error("the reason recorded for running out of time is wrong")
	}
}

func TestOnlyTheRevocationReasonsOtherModulesMayGive(t *testing.T) {
	for _, ok := range []string{"PHONE_CHANGED", "MERGED", "ADMIN_REVOKED", "SUPPORT_REVOKED"} {
		if _, got := ParseRevokeReason(ok); !got {
			t.Errorf("%s refused", ok)
		}
	}
	// Identity's own reasons, and anything else, are not for another module to claim.
	for _, bad := range []string{"SIGN_OUT", "IDLE", "EXPIRED", "", "merged", "because I said so"} {
		if _, got := ParseRevokeReason(bad); got {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestReturnTo(t *testing.T) {
	for _, ok := range []string{
		"", "/", "/a", "/shifa-clinic/health-history", "/c/p5?step=2&x=a%20b#top", "/c/pay/receipt-123",
		"/a//b", // doubled slashes inside the path are not a host
		"/" + strings.Repeat("a", MaxReturnTo-1),
	} {
		if got, good := ParseReturnTo(ok); !good || string(got) != ok {
			t.Errorf("%q: %q, %v", ok, got, good)
		}
	}
	for _, bad := range []string{
		"//evil.example", "///evil.example", "/\\evil.example", "\\\\evil.example", "\\evil",
		"https://evil.example", "http://evil.example/a", "evil.example", "a/b", "javascript:alert(1)",
		"/a://b", "/redirect?to=https://evil.example",
		"/a b", "/a\tb", "/a\nb", "/a\r\nSet-Cookie: x=1", "/a\x00b", "/caf\u00e9", "/\u202eevil",
		"/" + strings.Repeat("a", MaxReturnTo), // one too long
	} {
		if got, good := ParseReturnTo(bad); good {
			t.Errorf("%q was accepted as %q", bad, got)
		}
	}
}

func TestACodeBudget(t *testing.T) {
	b := CodeBudget{Daily: 200, ReservedPercent: 20}
	if b.Reserved() != 40 || b.GeneralMax() != 160 || b.AlertAt() != 128 {
		t.Errorf("reserved %d, general %d, alert at %d", b.Reserved(), b.GeneralMax(), b.AlertAt())
	}
	for _, tc := range []struct {
		daily, pct, reserved, general, alert int
	}{
		{10, 20, 2, 8, 7}, // 80 percent of 8 is 6.4: the alert comes on the seventh code
		{7, 20, 1, 6, 5},  // 4.8 rounds up
		{1, 20, 0, 1, 1},  // nothing to reserve in a day of one
		{3, 50, 1, 2, 2},
		{100, 0, 0, 100, 80},
		{2, 50, 1, 1, 1},
	} {
		b := CodeBudget{Daily: tc.daily, ReservedPercent: tc.pct}
		if b.Reserved() != tc.reserved || b.GeneralMax() != tc.general || b.AlertAt() != tc.alert {
			t.Errorf("%+v: reserved %d, general %d, alert %d; want %d, %d, %d",
				b, b.Reserved(), b.GeneralMax(), b.AlertAt(), tc.reserved, tc.general, tc.alert)
		}
		if b.GeneralMax() > b.Daily || b.AlertAt() > b.GeneralMax() {
			t.Errorf("%+v: a limit above the budget itself", b)
		}
	}
	if err := DefaultCodeBudget.Validate(); err != nil {
		t.Errorf("the default budget is invalid: %v", err)
	}
	for _, bad := range []CodeBudget{{0, 20}, {-5, 20}, {100, -1}, {100, 51}} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestTheBudgetDayChangesAtMidnightInNairobi(t *testing.T) {
	for _, tc := range []struct {
		utc  time.Time
		want string
	}{
		{time.Date(2026, 12, 10, 20, 59, 59, 0, time.UTC), "2026-12-10"}, // 23:59:59 in Nairobi
		{time.Date(2026, 12, 10, 21, 0, 0, 0, time.UTC), "2026-12-11"},   // midnight in Nairobi
		{time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), "2026-12-10"},
	} {
		if got := BudgetDay(tc.utc); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.utc, got, tc.want)
		}
	}
}

func TestLeadingZeroBits(t *testing.T) {
	var sum [sha256.Size]byte
	if LeadingZeroBits(sum) != 256 {
		t.Errorf("all zero: %d", LeadingZeroBits(sum))
	}
	for _, tc := range []struct {
		first []byte
		want  int
	}{
		{[]byte{0xff}, 0}, {[]byte{0x80}, 0}, {[]byte{0x7f}, 1}, {[]byte{0x01}, 7},
		{[]byte{0x00, 0x80}, 8}, {[]byte{0x00, 0x0f}, 12}, {[]byte{0x00, 0x00, 0x01}, 23},
	} {
		var s [sha256.Size]byte
		copy(s[:], tc.first)
		if len(tc.first) < sha256.Size {
			s[len(tc.first)] = 0xff // end the run of zeros after the bytes under test
		}
		if got := LeadingZeroBits(s); got != tc.want {
			t.Errorf("%x: %d, want %d", tc.first, got, tc.want)
		}
	}
}

// solve is what the browser does: try 0, 1, 2 ... until the hash starts with enough zero bits.
func solve(token string, bits int) string {
	for i := 0; ; i++ {
		s := fmt.Sprint(i)
		if SolvesWork(token, s, bits) {
			return s
		}
	}
}

func TestProofOfWork(t *testing.T) {
	const token = "v1.abc.def"
	sol := solve(token, 10)
	if !SolvesWork(token, sol, 10) {
		t.Fatal("the solution found does not solve")
	}
	if SolvesWork(token+"x", sol, 10) && SolvesWork(token+"y", sol, 10) && SolvesWork(token+"z", sol, 10) {
		t.Error("one solution solved every other token: it does not depend on the token")
	}
	if SolvesWork(token, "", 10) || SolvesWork(token, sol, 0) || SolvesWork(token, sol, -3) {
		t.Error("an empty solution or no difficulty was accepted")
	}
	if SolvesWork(token, strings.Repeat("1", 33), 1) {
		t.Error("an over-long solution was accepted")
	}
	// A solution for few bits is not one for many. The token is fixed, so this is not a matter of luck.
	if easy := solve(token, 4); SolvesWork(token, easy, 24) {
		t.Errorf("the answer %q for 4 bits also passed for 24", easy)
	}
}
