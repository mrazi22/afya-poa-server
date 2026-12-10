package crypto

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// KeySource gives a clinic's keys. Tenancy implements it (the keys live in the secrets store, the
// registry says which version is current), and wiring connects the two; this package knows neither.
type KeySource interface {
	// Current returns the version new data is sealed with and its key (32 bytes).
	Current(ctx context.Context, clinic ids.ID) (version int, key []byte, err error)
	// Version returns the key of one version, to open data sealed with it.
	Version(ctx context.Context, clinic ids.ID, version int) ([]byte, error)
}

// ErrCannotOpen is returned for a sealed value that does not open: damaged, cut short, sealed for
// another clinic, or sealed with a key that is gone. It says no more than that, so it cannot be used
// to tell the causes apart.
var ErrCannotOpen = errors.New("crypto: the sealed value cannot be opened")

// sealFormat is the first byte of every sealed value. A value from a future layout is refused.
const sealFormat byte = 1

// headerLen is the format byte and the four-byte key version that start a sealed value.
const headerLen = 5

// Sealer encrypts small values with a clinic's own key, so that a value sealed for one clinic cannot
// be opened as another's even by code holding both keys. It is AES-256-GCM with a fresh random nonce
// for every value.
//
// A sealed value is: format (1 byte) | key version (4 bytes, big endian) | nonce (12) | ciphertext and
// tag. The header and the clinic's id are authenticated but not secret. The version in the header is
// what lets a key be rotated without re-sealing at once: data sealed with version 1 still opens
// after version 2 becomes current.
type Sealer struct {
	Keys KeySource
}

// Seal encrypts plain for the clinic with its current key.
func (s Sealer) Seal(ctx context.Context, clinic ids.ID, plain []byte) ([]byte, error) {
	version, key, err := s.Keys.Current(ctx, clinic)
	if err != nil {
		return nil, fmt.Errorf("crypto: get the clinic's current key: %w", err)
	}
	if version < 1 {
		return nil, errors.New("crypto: the clinic's key has no version")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, headerLen, headerLen+aead.NonceSize()+len(plain)+aead.Overhead())
	out[0] = sealFormat
	binary.BigEndian.PutUint32(out[1:], uint32(version))
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("crypto: make a nonce: %w", err)
	}
	out = append(out, nonce...)
	return aead.Seal(out, nonce, plain, additionalData(out[:headerLen], clinic)), nil
}

// Open decrypts a value sealed for this clinic. Anything that goes wrong in the value itself is
// ErrCannotOpen; a failure to reach a key is its own error, so a caller can tell an outage from a
// bad value.
func (s Sealer) Open(ctx context.Context, clinic ids.ID, sealed []byte) ([]byte, error) {
	if len(sealed) < headerLen || sealed[0] != sealFormat {
		return nil, ErrCannotOpen
	}
	version := int(binary.BigEndian.Uint32(sealed[1:headerLen]))
	if version < 1 {
		return nil, ErrCannotOpen
	}
	key, err := s.Keys.Version(ctx, clinic, version)
	if err != nil {
		return nil, fmt.Errorf("crypto: get the clinic's key version %d: %w", version, err)
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	rest := sealed[headerLen:]
	if len(rest) < aead.NonceSize()+aead.Overhead() {
		return nil, ErrCannotOpen
	}
	nonce, body := rest[:aead.NonceSize()], rest[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, body, additionalData(sealed[:headerLen], clinic))
	if err != nil {
		return nil, ErrCannotOpen
	}
	return plain, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("crypto: a clinic key must be 32 bytes, this one has %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: set up the cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// additionalData is what the tag also covers: the header and the clinic. Flipping a bit of either,
// or moving a value to another clinic's row, fails the tag.
func additionalData(header []byte, clinic ids.ID) []byte {
	ad := make([]byte, 0, len(header)+len(clinic))
	ad = append(ad, header...)
	return append(ad, clinic[:]...)
}
