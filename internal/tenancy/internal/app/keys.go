package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// KeySize is the length of a clinic key in bytes: AES-256.
const KeySize = 32

// A Key is one version of a clinic's key. Its material opens the clinic's data, so it is never
// printed: String and GoString show the version only, and the material is a copy the caller may keep.
type Key struct {
	Version  int
	Material []byte
}

// String shows the version and never the material, so a key that reaches a log line or a test
// failure message reveals nothing.
func (k Key) String() string { return fmt.Sprintf("clinic key v%d", k.Version) }

// GoString is what %#v prints.
func (k Key) GoString() string { return k.String() }

type keyRef struct {
	clinic  ids.ID
	version int
}

type cachedKey struct {
	material []byte
	until    time.Time
}

// CurrentKey returns the key new data for the clinic is sealed with.
func (r *Registry) CurrentKey(ctx context.Context, clinic ids.ID) (Key, error) {
	records, err := r.Reader.Keys(ctx, clinic)
	if err != nil {
		return Key{}, fmt.Errorf("tenancy: list the clinic's keys: %w", err)
	}
	for _, rec := range records {
		if rec.Status == "ACTIVE" {
			return r.material(ctx, clinic, rec.Version)
		}
	}
	return Key{}, ErrNoKey
}

// KeyVersion returns one version of the clinic's key, to open data sealed with it. A destroyed
// version, or one that never existed, is ErrNoKey.
func (r *Registry) KeyVersion(ctx context.Context, clinic ids.ID, version int) (Key, error) {
	records, err := r.Reader.Keys(ctx, clinic)
	if err != nil {
		return Key{}, fmt.Errorf("tenancy: list the clinic's keys: %w", err)
	}
	for _, rec := range records {
		if rec.Version == version && rec.Status != "DESTROYED" {
			return r.material(ctx, clinic, version)
		}
	}
	return Key{}, ErrNoKey
}

// material fetches a key from the secrets store, or from memory if it was fetched within KeyTTL. The
// registry's own record of the version is checked first by the callers on every call, so a key that
// has been destroyed stops working at once whatever is in memory.
func (r *Registry) material(ctx context.Context, clinic ids.ID, version int) (Key, error) {
	ref := keyRef{clinic, version}
	now := r.Clock.Now()

	r.mu.Lock()
	hit, ok := r.cache[ref]
	r.mu.Unlock()
	if ok && now.Before(hit.until) {
		return Key{Version: version, Material: slices.Clone(hit.material)}, nil
	}

	material, err := r.Vault.Get(ctx, clinic, version)
	if err != nil {
		return Key{}, fmt.Errorf("tenancy: read the clinic's key from the secrets store: %w", err)
	}
	if len(material) != KeySize {
		return Key{}, fmt.Errorf("tenancy: the clinic's key has %d bytes, want %d", len(material), KeySize)
	}
	r.mu.Lock()
	r.cache[ref] = cachedKey{material: slices.Clone(material), until: now.Add(r.KeyTTL)}
	r.mu.Unlock()
	return Key{Version: version, Material: material}, nil
}
