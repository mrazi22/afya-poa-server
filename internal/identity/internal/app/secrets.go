// Package app holds Identity's use cases and the small helpers they share.
package app

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The purposes mixed into every hash Identity makes. The same text hashed for two purposes gives
// two unrelated values, so a leaked phone hash cannot be matched against session tokens, and a
// hash from another module's purpose (audit.ip) never equals one of these.
const (
	PurposePhone      = "identity.phone"
	PurposeEmail      = "identity.email"
	PurposeCode       = "identity.otp"
	PurposeSession    = "identity.session"
	PurposeInvitation = "identity.invitation"
	purposeRate       = "identity.rate." // plus the scope
)

const (
	codeDigits = 6
	tokenBytes = 32
)

// ErrBadEmail is returned for an address that is not worth hashing.
var ErrBadEmail = errors.New("identity: not an email address")

// Secrets makes the random codes and tokens and the keyed hashes that stand in for them in the
// database. A code, a cookie value, an invitation token, a phone number and an email address are
// only ever stored as the hashes below (design section 8: a database leak must not reveal a usable
// code, cookie, invitation or link).
type Secrets struct {
	Hasher ports.Hasher
	// Random is where randomness comes from. Nil means crypto/rand; tests pass a fixed reader.
	Random io.Reader
}

func (s Secrets) random() io.Reader {
	if s.Random != nil {
		return s.Random
	}
	return rand.Reader
}

// NewCode returns a one-time code: six digits, each position uniform, leading zeros kept.
func (s Secrets) NewCode() (string, error) {
	n, err := rand.Int(s.random(), big.NewInt(1_000_000))
	if err != nil {
		return "", fmt.Errorf("identity: make a code: %w", err)
	}
	return fmt.Sprintf("%0*d", codeDigits, n.Int64()), nil
}

// NewToken returns an unguessable value for a cookie or a link: 256 random bits, URL-safe.
func (s Secrets) NewToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := io.ReadFull(s.random(), b); err != nil {
		return "", fmt.Errorf("identity: make a token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashPhone hashes a normalised phone number for lookup and for the per-phone limits.
func (s Secrets) HashPhone(p domain.Phone) []byte { return s.Hasher.Hash(PurposePhone, p.String()) }

// HashEmail hashes an address for lookup. The address is trimmed and lowercased first, so a person
// is the same person however the invitation was typed.
func (s Secrets) HashEmail(email string) ([]byte, error) {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.IndexByte(e, '@')
	if at < 1 || at == len(e)-1 || strings.ContainsAny(e, " \t\r\n") || strings.Count(e, "@") != 1 {
		return nil, ErrBadEmail
	}
	return s.Hasher.Hash(PurposeEmail, e), nil
}

// HashCode hashes a code for one challenge. The challenge id is part of what is hashed, so the
// same six digits in two challenges give two hashes, and a hash lifted from one row is no use in
// another. Without the platform's key the million possible codes cannot be tried against it.
func (s Secrets) HashCode(challenge ids.ID, code string) []byte {
	return s.Hasher.Hash(PurposeCode, challenge.String()+":"+code)
}

// HashSessionToken hashes a patient session's cookie value.
func (s Secrets) HashSessionToken(token string) []byte { return s.Hasher.Hash(PurposeSession, token) }

// HashInvitationToken hashes the token in an invitation link.
func (s Secrets) HashInvitationToken(token string) []byte {
	return s.Hasher.Hash(PurposeInvitation, token)
}

// RateKey hashes the key of a rate-limit bucket (a phone, an address, a clinic id), with the scope
// as its purpose so the same address counted for two scopes gives two keys.
func (s Secrets) RateKey(scope domain.Scope, key string) []byte {
	return s.Hasher.Hash(purposeRate+string(scope), key)
}

// Equal compares two hashes in constant time, so the time a check takes says nothing about how
// much of a guess was right. Hashes of different lengths are never equal, and neither are two
// empty ones: a missing hash (a nil from a hasher that was given no purpose) must never match
// another missing hash.
func Equal(a, b []byte) bool {
	return len(a) > 0 && len(b) > 0 && subtle.ConstantTimeCompare(a, b) == 1
}

// The purposes of staff sign-in's hashes, apart from the patient ones above so a cookie or a state
// from one can never match a row of the other.
const (
	PurposeStaffSession = "identity.staff.session"
	PurposeStaffState   = "identity.staff.state"
)

// HashStaffToken hashes a staff cookie value for lookup.
func (s Secrets) HashStaffToken(token string) []byte {
	return s.Hasher.Hash(PurposeStaffSession, token)
}

// HashStaffState hashes the state of a sign-in in flight for lookup.
func (s Secrets) HashStaffState(state string) []byte { return s.Hasher.Hash(PurposeStaffState, state) }
