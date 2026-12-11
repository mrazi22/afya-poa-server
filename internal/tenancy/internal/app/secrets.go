package app

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Hasher makes keyed hashes. The platform's *crypto.KeyedHasher is one.
type Hasher interface {
	Hash(purpose, data string) []byte
}

// Secrets makes the random tokens and keyed hashes of the console: a cookie or a state is only ever
// stored as the hash below, so a database leak does not reveal a usable cookie.
type Secrets struct {
	Hasher Hasher
	// Random is where randomness comes from. Nil means crypto/rand; tests pass a fixed reader.
	Random io.Reader
}

var _ ports.Secrets = Secrets{}

// NewToken returns an unguessable value for a cookie or a state: 256 random bits, URL-safe.
func (s Secrets) NewToken() (string, error) {
	r := s.Random
	if r == nil {
		r = rand.Reader
	}
	b := make([]byte, 32)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", fmt.Errorf("tenancy: make a token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken is the keyed hash a token is stored as. The purpose is mixed in, so the same text hashed
// for two purposes gives two unrelated values.
func (s Secrets) HashToken(purpose, token string) []byte { return s.Hasher.Hash(purpose, token) }
