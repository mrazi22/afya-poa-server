package domain

import (
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The lifetimes of a patient session (design decision ID4). No persistent login in v1: shared
// phones are common.
const (
	IdleTimeout   = 15 * time.Minute
	AbsoluteLimit = 2 * time.Hour
)

// A SessionState is where a patient session stands (design diagram D4).
type SessionState string

// The states. PHONE_VERIFIED proves a phone and nothing else: it opens no record. BOUND is a
// verified phone and a patient whose date of birth matched.
const (
	PhoneVerified SessionState = "PHONE_VERIFIED"
	Bound         SessionState = "BOUND"
	Ended         SessionState = "ENDED"
)

// An EndReason says why a session ended. It is stored, so it is a closed list.
type EndReason string

// The reasons.
const (
	EndSignOut        EndReason = "SIGN_OUT"
	EndIdle           EndReason = "IDLE"
	EndExpired        EndReason = "EXPIRED"
	EndPhoneChanged   EndReason = "PHONE_CHANGED"
	EndMerged         EndReason = "MERGED"
	EndAdminRevoked   EndReason = "ADMIN_REVOKED"
	EndSupportRevoked EndReason = "SUPPORT_REVOKED"
)

// RevokeReasons are the reasons another module may give when it ends someone's sessions. Sign-out,
// idle time and the absolute limit are Identity's own.
var RevokeReasons = []EndReason{EndPhoneChanged, EndMerged, EndAdminRevoked, EndSupportRevoked}

// ParseRevokeReason returns r when another module may give it as the reason for ending sessions.
func ParseRevokeReason(r string) (EndReason, bool) {
	for _, ok := range RevokeReasons {
		if string(ok) == r {
			return ok, true
		}
	}
	return "", false
}

// A Session is one patient's proof that a phone, and then a person, is present. The cookie value is
// never stored, only its keyed hash.
type Session struct {
	ID        ids.ID
	Clinic    ids.ID
	TokenHash []byte
	State     SessionState
	PhoneHash []byte
	PhoneEnc  []byte // the phone number, encrypted with the clinic's key
	Patient   ids.ID // zero until the session is bound
	ViaLink   ids.ID // the message link the patient arrived by, if any
	UAHash    []byte
	IPHash    []byte

	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time // the absolute limit
	EndedAt    time.Time
	EndReason  EndReason
}

// NewSession returns a phone-verified session starting at now.
func NewSession(id, clinic ids.ID, tokenHash, phoneHash, phoneEnc, uaHash, ipHash []byte, via ids.ID, now time.Time) Session {
	return Session{
		ID: id, Clinic: clinic, TokenHash: tokenHash, State: PhoneVerified,
		PhoneHash: phoneHash, PhoneEnc: phoneEnc, UAHash: uaHash, IPHash: ipHash, ViaLink: via,
		CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(AbsoluteLimit),
	}
}

// A Standing says whether a session can still be used.
type Standing int

// The standings.
const (
	Live     Standing = iota // in use
	IdledOut                 // fifteen minutes without the patient doing anything
	TimedOut                 // past its two-hour limit, however busy
	Over                     // ended already
)

// ReasonEnded is the reason to store when a session found past its time is ended.
func (s Standing) ReasonEnded() EndReason {
	if s == IdledOut {
		return EndIdle
	}
	return EndExpired
}

// Standing reports whether the session can be used at now. Both limits end a session at the moment
// they are reached, not after it. The absolute limit wins when both have passed.
func (s Session) Standing(now time.Time) Standing {
	switch {
	case s.State == Ended:
		return Over
	case !now.Before(s.ExpiresAt):
		return TimedOut
	case now.Sub(s.LastSeenAt) >= IdleTimeout:
		return IdledOut
	}
	return Live
}

// IdleExpiresAt is when the session ends if the patient does nothing more, never later than the
// absolute limit.
func (s Session) IdleExpiresAt() time.Time {
	at := s.LastSeenAt.Add(IdleTimeout)
	if at.After(s.ExpiresAt) {
		return s.ExpiresAt
	}
	return at
}

// A ReturnTo is a page of the patient app to come back to after signing in again (UX-X-3). It is a
// path on this site and nothing else, so a link cannot be made to send a patient who has just
// proved their phone to another site.
type ReturnTo string

// MaxReturnTo is the longest path accepted.
const MaxReturnTo = 200

// ParseReturnTo accepts an empty value (nothing to return to) or a path that starts with one slash,
// is plain printable ASCII (anything else must be percent-encoded) and holds no backslash. A path
// starting with two slashes, or with a slash and a backslash, is how a browser is sent to another
// host, so those are refused, as is anything that looks like a scheme.
func ParseReturnTo(raw string) (ReturnTo, bool) {
	if raw == "" {
		return "", true
	}
	if len(raw) > MaxReturnTo || raw[0] != '/' {
		return "", false
	}
	if len(raw) > 1 && (raw[1] == '/' || raw[1] == '\\') {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c < 0x21 || c > 0x7e || c == '\\' {
			return "", false
		}
	}
	if strings.Contains(raw, "://") {
		return "", false
	}
	return ReturnTo(raw), true
}
