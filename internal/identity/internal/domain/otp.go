package domain

import (
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The rules of a phone code (design decision ID2): six digits, ten minutes, single use, five tries.
const (
	CodeDigits   = 6
	CodeLifetime = 10 * time.Minute
	MaxCodeTries = 5
)

// A Language is the language a patient reads the page in, and so the language of their code message
// (UX-P2-12). The code text itself is Messaging's; Identity only passes the language along.
type Language string

// The languages.
const (
	English Language = "en"
	Swahili Language = "sw"
)

// ParseLanguage returns the language named by s. An empty s means English; anything unknown is
// refused.
func ParseLanguage(s string) (Language, bool) {
	switch Language(s) {
	case "", English:
		return English, true
	case Swahili:
		return Swahili, true
	}
	return "", false
}

// A Challenge is a code that has been sent: what the database holds about it. The code itself is
// never here, only a keyed hash of it that is bound to the challenge's id.
type Challenge struct {
	ID        ids.ID
	Clinic    ids.ID
	PhoneHash []byte
	CodeHash  []byte
	// ReturnTo is the page the patient was on when they had to sign in again. It is checked when the
	// challenge is made, so the page that finishes the sign-in can redirect to it without asking
	// whether the client can be trusted.
	ReturnTo ReturnTo
	// IPHash is a keyed hash of the address the request came from.
	IPHash      []byte
	Attempts    int
	MaxAttempts int
	CreatedAt   time.Time
	ExpiresAt   time.Time
	ConsumedAt  time.Time // the zero time while the code is unused
}

// NewChallenge returns the challenge for a code asked for at now.
func NewChallenge(id, clinic ids.ID, phoneHash, codeHash, ipHash []byte, returnTo ReturnTo, now time.Time) Challenge {
	return Challenge{
		ID: id, Clinic: clinic, PhoneHash: phoneHash, CodeHash: codeHash, IPHash: ipHash, ReturnTo: returnTo,
		MaxAttempts: MaxCodeTries, CreatedAt: now, ExpiresAt: now.Add(CodeLifetime),
	}
}

// Open reports whether a code can still be tried: not used, not expired and with tries left. The
// moment of expiry itself is already too late.
func (c Challenge) Open(now time.Time) bool {
	return c.ConsumedAt.IsZero() && now.Before(c.ExpiresAt) && c.Attempts < c.MaxAttempts
}

// A CodeResult is what trying a code came to.
type CodeResult int

// The results.
const (
	CodeWrong    CodeResult = iota // an open challenge, and the code did not match: one try spent
	CodeAccepted                   // an open challenge, and the code matched: it is now used
	CodeClosed                     // not open: expired, used or out of tries; nothing changes
)

// Try applies one attempt with a code. matched says whether the code the patient typed hashes to the
// challenge's code hash; the caller computes it for every attempt, open or not, so the time taken
// does not say which. A closed challenge is returned unchanged. A wrong code spends a try, and the
// fifth wrong one closes the challenge for good. A right code is accepted only once.
func (c Challenge) Try(now time.Time, matched bool) (Challenge, CodeResult) {
	if !c.Open(now) {
		return c, CodeClosed
	}
	c.Attempts++
	if matched {
		c.ConsumedAt = now
		return c, CodeAccepted
	}
	return c, CodeWrong
}
