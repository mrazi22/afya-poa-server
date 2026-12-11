package fake

import (
	"context"
	crand "crypto/rand"
	"errors"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ErrDown is what a fake neighbour returns when told to fail.
var ErrDown = errors.New("the neighbour is down")

type vaultRef struct {
	clinic  ids.ID
	version int
}

// Vault is an in-memory secrets store.
type Vault struct {
	mu    sync.Mutex
	keys  map[vaultRef][]byte
	fail  error
	gets  int
	makes int
}

var _ ports.Vault = (*Vault)(nil)

// NewVault returns an empty vault.
func NewVault() *Vault { return &Vault{keys: map[vaultRef][]byte{}} }

// Fail makes every call return err until it is called with nil.
func (v *Vault) Fail(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fail = err
}

// Gets returns how many times a key was read, and Makes how many keys were made.
func (v *Vault) Gets() int  { v.mu.Lock(); defer v.mu.Unlock(); return v.gets }
func (v *Vault) Makes() int { v.mu.Lock(); defer v.mu.Unlock(); return v.makes }

// Create implements ports.Vault.
func (v *Vault) Create(_ context.Context, clinic ids.ID, version int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.fail != nil {
		return v.fail
	}
	ref := vaultRef{clinic, version}
	if _, ok := v.keys[ref]; ok {
		return nil
	}
	k := make([]byte, 32)
	if _, err := crand.Read(k); err != nil {
		return err
	}
	v.keys[ref] = k
	v.makes++
	return nil
}

// Get implements ports.Vault.
func (v *Vault) Get(_ context.Context, clinic ids.ID, version int) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.fail != nil {
		return nil, v.fail
	}
	v.gets++
	k, ok := v.keys[vaultRef{clinic, version}]
	if !ok {
		return nil, ports.ErrKeyNotFound
	}
	return append([]byte(nil), k...), nil
}

// Identity is a fake Identity that remembers whom it was asked to set up.
type Identity struct {
	mu    sync.Mutex
	asked []ports.ProvisionRequest
	done  map[ids.ID]bool
	fail  error
}

var _ ports.Identity = (*Identity)(nil)

// NewIdentity returns a fake that succeeds.
func NewIdentity() *Identity { return &Identity{done: map[ids.ID]bool{}} }

// Fail makes every call return err until it is called with nil.
func (i *Identity) Fail(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.fail = err
}

// Asked returns every request it was given, including repeats.
func (i *Identity) Asked() []ports.ProvisionRequest {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]ports.ProvisionRequest(nil), i.asked...)
}

// Organisations returns how many distinct clinics were set up: a repeat must not make a second.
func (i *Identity) Organisations() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return len(i.done)
}

// ProvisionClinic implements ports.Identity.
func (i *Identity) ProvisionClinic(_ context.Context, r ports.ProvisionRequest) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.asked = append(i.asked, r)
	if i.fail != nil {
		return i.fail
	}
	i.done[r.Clinic] = true
	return nil
}
