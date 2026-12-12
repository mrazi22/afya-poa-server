package fake

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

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
	mu       sync.Mutex
	asked    []ports.ProvisionRequest
	reissued []ports.ReissueRequest
	done     map[ids.ID]bool
	state    map[ids.ID]ports.OwnerState
	links    int
	now      time.Time
	fail     error
}

var _ ports.Identity = (*Identity)(nil)

// NewIdentity returns a fake that succeeds.
func NewIdentity() *Identity {
	return &Identity{done: map[ids.ID]bool{}, state: map[ids.ID]ports.OwnerState{}, now: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)}
}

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

// ProvisionClinic implements ports.Identity. The link it returns is "link-<n>", numbered by call.
func (i *Identity) ProvisionClinic(_ context.Context, r ports.ProvisionRequest) (ports.OwnerInvitation, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.asked = append(i.asked, r)
	if i.fail != nil {
		return ports.OwnerInvitation{}, i.fail
	}
	i.done[r.Clinic] = true
	if i.state[r.Clinic].Status == ports.OwnerJoined {
		return ports.OwnerInvitation{}, nil
	}
	i.links++
	return ports.OwnerInvitation{Link: fmt.Sprintf("https://afya.test/c/%s/staff/accept?token=link-%d", r.Slug, i.links), ExpiresAt: i.now.Add(7 * 24 * time.Hour)}, nil
}

// ReissueOwnerInvitation implements ports.Identity.
func (i *Identity) ReissueOwnerInvitation(_ context.Context, r ports.ReissueRequest) (ports.OwnerInvitation, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.reissued = append(i.reissued, r)
	if i.fail != nil {
		return ports.OwnerInvitation{}, i.fail
	}
	if !i.done[r.Clinic] {
		return ports.OwnerInvitation{}, ports.ErrNoOwnerInvitation
	}
	if i.state[r.Clinic].Status == ports.OwnerJoined {
		return ports.OwnerInvitation{}, nil
	}
	i.links++
	return ports.OwnerInvitation{Link: fmt.Sprintf("https://afya.test/c/%s/staff/accept?token=link-%d", r.Slug, i.links), ExpiresAt: i.now.Add(7 * 24 * time.Hour)}, nil
}

// OwnerState implements ports.Identity.
func (i *Identity) OwnerState(_ context.Context, clinic ids.ID) (ports.OwnerState, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fail != nil {
		return ports.OwnerState{}, i.fail
	}
	if st, ok := i.state[clinic]; ok {
		return st, nil
	}
	if i.done[clinic] {
		return ports.OwnerState{Status: ports.OwnerWaiting, At: i.now.Add(7 * 24 * time.Hour)}, nil
	}
	return ports.OwnerState{Status: ports.OwnerNone}, nil
}

// SetOwner makes the fake's answer for a clinic's owner state, for a test of a joined or expired owner.
func (i *Identity) SetOwner(clinic ids.ID, st ports.OwnerState) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.state[clinic] = st
}

// Reissued returns every fresh-link request it was given.
func (i *Identity) Reissued() []ports.ReissueRequest {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]ports.ReissueRequest(nil), i.reissued...)
}
