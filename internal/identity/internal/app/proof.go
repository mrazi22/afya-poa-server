package app

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// purposeProof is mixed into the signature of a proof-of-work challenge.
const purposeProof = "identity.proof"

// ProofOfWork is the bot challenge (UX-P2-6): a small puzzle the patient's browser solves before a
// code is sent, about a second of work, with nothing from any third party. The server keeps no state
// for it. A challenge is a signed token naming the clinic, the expiry, the difficulty and a nonce;
// the signature also covers the phone number it was issued for, so a solution for one phone is no
// use for another, and the phone is not in the token. The client answers with a number that, hashed
// with the token, gives enough leading zero bits (domain.SolvesWork).
//
// A solution can be used again for the same phone until the challenge expires. That is no loss:
// a phone gets one code in thirty seconds whatever it has solved, and the point is to make a script
// that spreads requests over many phones pay for each.
type ProofOfWork struct {
	Secrets  Secrets
	Clock    clock.Clock
	Bits     int           // the difficulty: about 2^Bits hashes to solve
	Lifetime time.Duration // how long a challenge can be answered
}

// Challenge is what the client is asked to solve.
type Challenge struct {
	Token     string
	Bits      int
	ExpiresAt time.Time
}

// Issue makes a challenge for one clinic and phone.
func (p ProofOfWork) Issue(clinic ids.ID, phone domain.Phone) (Challenge, error) {
	nonce := make([]byte, 8)
	if _, err := io.ReadFull(p.Secrets.random(), nonce); err != nil {
		return Challenge{}, fmt.Errorf("identity: make a challenge: %w", err)
	}
	expires := p.Clock.Now().Add(p.Lifetime)
	payload := fmt.Sprintf("1|%s|%d|%d|%s", clinic, expires.Unix(), p.Bits, hex.EncodeToString(nonce))
	token := base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(p.sign(payload, phone))
	return Challenge{Token: token, Bits: p.Bits, ExpiresAt: time.Unix(expires.Unix(), 0).UTC()}, nil
}

func (p ProofOfWork) sign(payload string, phone domain.Phone) []byte {
	return p.Secrets.Hasher.Hash(purposeProof, payload+"|"+phone.String())
}

// Check reports whether solution answers token, a challenge issued for this clinic and phone, that
// has not expired and is at least as hard as the service asks for now.
func (p ProofOfWork) Check(clinic ids.ID, phone domain.Phone, token, solution string) bool {
	body, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 256 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return false
	}
	payload := string(raw)
	if !Equal(gotSig, p.sign(payload, phone)) {
		return false
	}
	parts := strings.Split(payload, "|")
	if len(parts) != 5 || parts[0] != "1" || parts[1] != clinic.String() {
		return false
	}
	expires, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || !p.Clock.Now().Before(time.Unix(expires, 0)) {
		return false
	}
	bits, err := strconv.Atoi(parts[3])
	if err != nil || bits < p.Bits {
		return false
	}
	return domain.SolvesWork(token, solution, bits)
}
