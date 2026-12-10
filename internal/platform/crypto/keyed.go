package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
)

// MinKeyBytes is the shortest key NewKeyedHasher accepts.
const MinKeyBytes = 32

// KeyedHasher makes keyed hashes (HMAC-SHA256) of values that must be comparable but not readable:
// an IP address or a device string on an audit entry, a phone number used for rate limiting. The
// same value and purpose always give the same hash, so patterns show, but without the key (a
// platform secret held in Infisical) the value cannot be recovered by trying every address.
type KeyedHasher struct {
	key []byte
}

// NewKeyedHasher returns a hasher for key, which must be at least MinKeyBytes long.
func NewKeyedHasher(key []byte) (*KeyedHasher, error) {
	if len(key) < MinKeyBytes {
		return nil, fmt.Errorf("crypto: the hashing key is %d bytes, want at least %d", len(key), MinKeyBytes)
	}
	return &KeyedHasher{key: append([]byte(nil), key...)}, nil
}

// Hash returns the 32-byte keyed hash of data for the given purpose. The purpose is mixed in, so
// the hash of an address made for the audit trail differs from the hash of the same address made
// for rate limiting and the two cannot be matched against each other. An empty purpose is a
// programming error and returns nil.
func (h *KeyedHasher) Hash(purpose, data string) []byte {
	if purpose == "" {
		return nil
	}
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte(purpose))
	mac.Write([]byte{0}) // a purpose cannot run into the data
	mac.Write([]byte(data))
	return mac.Sum(nil)
}
