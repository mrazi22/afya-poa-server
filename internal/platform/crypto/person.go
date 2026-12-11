package crypto

import (
	"context"
	"errors"
	"fmt"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// StaticKeys is a KeySource for data that belongs to the platform and not to a clinic, such as the
// address of a staff member who may work at several clinics: one key per version, held in memory,
// the same for every id it is asked about. A value sealed with it is still bound to the id it was
// sealed for, so a clinic's value does not open as the platform's or the reverse.
type StaticKeys struct {
	current int
	keys    map[int][]byte
}

var _ KeySource = (*StaticKeys)(nil)

// NewStaticKeys returns the source. current is the version new data is sealed with and must be one
// of keys; every key must be 32 bytes. The caller keeps no other reference to the key bytes.
func NewStaticKeys(current int, keys map[int][]byte) (*StaticKeys, error) {
	if current < 1 {
		return nil, errors.New("crypto: the current key version must be 1 or more")
	}
	if _, ok := keys[current]; !ok {
		return nil, fmt.Errorf("crypto: no key for the current version %d", current)
	}
	own := make(map[int][]byte, len(keys))
	for v, k := range keys {
		if v < 1 || len(k) != 32 {
			return nil, fmt.Errorf("crypto: key version %d must be a version of 1 or more with 32 bytes", v)
		}
		own[v] = append([]byte(nil), k...)
	}
	return &StaticKeys{current: current, keys: own}, nil
}

// Current implements KeySource.
func (s *StaticKeys) Current(context.Context, ids.ID) (int, []byte, error) {
	return s.current, s.keys[s.current], nil
}

// Version implements KeySource.
func (s *StaticKeys) Version(_ context.Context, _ ids.ID, version int) ([]byte, error) {
	k, ok := s.keys[version]
	if !ok {
		return nil, fmt.Errorf("crypto: no platform key of version %d", version)
	}
	return k, nil
}

// PersonSealer seals what belongs to a person rather than to a clinic, with the platform's key. It is
// a Sealer fixed to the zero clinic id, which no clinic has.
type PersonSealer struct {
	Keys KeySource
}

// Seal encrypts plain with the current platform key.
func (p PersonSealer) Seal(ctx context.Context, plain []byte) ([]byte, error) {
	return Sealer{Keys: p.Keys}.Seal(ctx, ids.ID{}, plain)
}

// Open decrypts a value sealed by Seal.
func (p PersonSealer) Open(ctx context.Context, sealed []byte) ([]byte, error) {
	return Sealer{Keys: p.Keys}.Open(ctx, ids.ID{}, sealed)
}
