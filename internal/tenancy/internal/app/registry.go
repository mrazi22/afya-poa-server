// Package app holds the tenancy use cases: finding a clinic from its address, what a clinic's
// patients may do now, the clinic keys, and the creation saga.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Errors the use cases return.
var (
	// ErrNotFound: there is no such clinic, or it is deleted. A caller shows one page for every
	// reason it was not found.
	ErrNotFound = errors.New("tenancy: no such clinic")
	// ErrNoKey: the clinic has no key that can be used (not provisioned yet, or destroyed).
	ErrNoKey = errors.New("tenancy: the clinic has no usable key")
	// ErrNotAllowed: the action is for the platform operator and the context has no one signed in as one.
	ErrNotAllowed = errors.New("tenancy: only the platform operator may do that")
	// ErrWrongState: the clinic is not in a state where this can be done.
	ErrWrongState = errors.New("tenancy: the clinic is not in a state where that can be done")
)

// Resolved is what a request needs to know about the clinic whose address it was sent to.
type Resolved struct {
	ID     ids.ID
	Status domain.Status
	Kind   domain.Kind
}

// Profile is the facts about a clinic that every module may read.
type Profile struct {
	ID           ids.ID
	Slug         string
	Kind         domain.Kind
	Status       domain.Status
	LegalName    string
	DisplayName  string
	Address      string
	PublicPhone  string
	ContactEmail string
	Country      string
	Timezone     string
	FacilityReg  string
	TaxPIN       string
}

// EntryPage is what the public page at a clinic's address says. For every address that is not a
// clinic a visitor may see it holds only State, so what it holds can say nothing
// about whether the address ever belonged to anyone.
type EntryPage struct {
	State domain.Entry
	Name  string
	Phone string
	Demo  bool
}

// Registry is what the API's processes use: finding a clinic, its mode, what its patients may do,
// and its keys. It never writes.
type Registry struct {
	Reader ports.Reader
	// Platform answers the platform-wide questions (Setting, OpenCountries, RequireSignoff). Without it
	// they fail rather than guess.
	Platform ports.PlatformReader
	Vault    ports.Vault
	Clock    clock.Clock
	BaseURL  string        // the platform's address, such as https://afyapoa.co.ke
	KeyTTL   time.Duration // how long a key read from the secrets store is kept in memory; 0 means ten minutes

	mu    sync.Mutex
	cache map[keyRef]cachedKey
}

// NewRegistry checks the dependencies and the base address.
func NewRegistry(r *Registry) (*Registry, error) {
	if r.Reader == nil || r.Vault == nil {
		return nil, errors.New("tenancy: a Registry needs a Reader and a Vault")
	}
	if r.Clock == nil {
		r.Clock = clock.System{}
	}
	u, err := url.Parse(r.BaseURL)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && isLocal(u.Hostname()))) || u.Host == "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("tenancy: the base address %q must be https://host (http only for localhost), with no path", r.BaseURL)
	}
	if r.KeyTTL == 0 {
		r.KeyTTL = 10 * time.Minute
	}
	r.cache = map[keyRef]cachedKey{}
	return r, nil
}

func isLocal(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasSuffix(host, ".localhost")
}

// ResolveSlug finds the clinic whose address a request was sent to. The address may be in any case.
// A malformed address, an unknown one and a deleted clinic all give ErrNotFound.
func (r *Registry) ResolveSlug(ctx context.Context, raw string) (Resolved, error) {
	found, ok, err := r.resolve(ctx, raw)
	if err != nil {
		return Resolved{}, err
	}
	if !ok {
		return Resolved{}, ErrNotFound
	}
	return Resolved{ID: found.ID, Status: found.Status, Kind: found.Kind}, nil
}

func (r *Registry) resolve(ctx context.Context, raw string) (ports.Resolved, bool, error) {
	slug, ok := domain.ParseRequestedSlug(raw)
	if !ok {
		return ports.Resolved{}, false, nil
	}
	found, ok, err := r.Reader.Resolve(ctx, slug)
	if err != nil {
		return ports.Resolved{}, false, fmt.Errorf("tenancy: resolve the address: %w", err)
	}
	if !ok || found.Status == domain.Deleted {
		return ports.Resolved{}, false, nil
	}
	return found, true, nil
}

// Entry says what the public page at this address shows. It never fails because an address is wrong:
// every address that is not a clinic a visitor may see is EntryUnavailable, identical to the others.
// It fails only when the registry cannot be read, so a broken database is never shown as "not available".
func (r *Registry) Entry(ctx context.Context, raw string) (EntryPage, error) {
	found, ok, err := r.resolve(ctx, raw)
	if err != nil {
		return EntryPage{}, err
	}
	state := domain.EntryUnavailable
	if ok {
		state = domain.EntryOf(found.Status)
	}
	if state == domain.EntryUnavailable {
		return EntryPage{State: domain.EntryUnavailable}, nil
	}
	return EntryPage{State: state, Name: found.DisplayName, Phone: found.PublicPhone, Demo: found.Kind == domain.Demo}, nil
}

func (r *Registry) clinic(ctx context.Context, id ids.ID) (domain.Clinic, error) {
	c, ok, err := r.Reader.Clinic(ctx, id)
	if err != nil {
		return domain.Clinic{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok || c.Status == domain.Deleted {
		return domain.Clinic{}, ErrNotFound
	}
	return c, nil
}

// Profile returns the clinic's profile.
func (r *Registry) Profile(ctx context.Context, id ids.ID) (Profile, error) {
	c, err := r.clinic(ctx, id)
	if err != nil {
		return Profile{}, err
	}
	return Profile{
		ID: c.ID, Slug: c.Slug.String(), Kind: c.Kind, Status: c.Status, LegalName: c.LegalName, DisplayName: c.DisplayName,
		Address: c.Address, PublicPhone: c.PublicPhone, ContactEmail: c.ContactEmail, Country: c.Country, Timezone: c.Timezone,
		FacilityReg: c.FacilityReg, TaxPIN: c.TaxPIN,
	}, nil
}

// Mode returns what commands the platform allows for the clinic now.
func (r *Registry) Mode(ctx context.Context, id ids.ID) (domain.Mode, error) {
	c, err := r.clinic(ctx, id)
	if err != nil {
		return "", err
	}
	return domain.ModeOf(c.Status, c.Reason)
}

// Banner returns the notice the clinic's staff see: its restricted mode, a late invoice, or the demo
// notice. It is a code; an empty banner is none.
func (r *Registry) Banner(ctx context.Context, id ids.ID) (domain.Banner, error) {
	c, err := r.clinic(ctx, id)
	if err != nil {
		return "", err
	}
	return domain.BannerOf(c.Kind, c.Status, c.Reason), nil
}

// Access returns what the clinic's patients may do now: sign in, and start a new consultation.
func (r *Registry) Access(ctx context.Context, id ids.ID) (domain.Access, error) {
	c, err := r.clinic(ctx, id)
	if err != nil {
		return domain.Access{}, err
	}
	return domain.AccessOf(c.Status), nil
}

// EntryLink returns the clinic's public address, such as https://afyapoa.co.ke/c/mercy-clinic.
func (r *Registry) EntryLink(ctx context.Context, id ids.ID) (string, error) {
	c, err := r.clinic(ctx, id)
	if err != nil {
		return "", err
	}
	return r.BaseURL + "/c/" + c.Slug.String(), nil
}

var errNoPlatformReader = errors.New("tenancy: the platform's settings are not available in this process")

// Setting returns a platform setting's value: what the operator saved, or the default. A key that is
// not a setting is ErrUnknownSetting.
func (r *Registry) Setting(ctx context.Context, key string) (string, error) {
	def, ok := domain.SettingDefault(key)
	if !ok {
		return "", ErrUnknownSetting
	}
	if r.Platform == nil {
		return "", errNoPlatformReader
	}
	v, set, err := r.Platform.PlatformSetting(ctx, key)
	if err != nil {
		return "", err
	}
	if !set {
		return def, nil
	}
	if key == domain.SettingRealDataAllowed && v != "true" { // anything but "true" is closed
		return "false", nil
	}
	return v, nil
}

// OpenCountries lists the countries open for patients (design TC15), as upper-case codes, sorted.
func (r *Registry) OpenCountries(ctx context.Context) ([]string, error) {
	if r.Platform == nil {
		return nil, errNoPlatformReader
	}
	return r.Platform.OpenCountries(ctx)
}

// RequireSignoff returns nil only when some person approved exactly this content: the same kind and
// the same SHA-256. Anything else, including a hash of the wrong length and a store that cannot be
// read, is an error, so a module that publishes on nil never publishes on a doubt.
func (r *Registry) RequireSignoff(ctx context.Context, kind domain.SignoffKind, hash []byte) error {
	h, ok := domain.ContentHashOf(hash)
	if !kind.Valid() || !ok {
		return domain.ErrNotSignedOff
	}
	if r.Platform == nil {
		return errNoPlatformReader
	}
	found, err := r.Platform.SignedOff(ctx, kind, h)
	if err != nil {
		return err
	}
	if !found {
		return domain.ErrNotSignedOff
	}
	return nil
}
