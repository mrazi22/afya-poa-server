package fake

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// A PlatformEvent is something added to the platform's outbox: it has no clinic.
type PlatformEvent struct {
	Type    string
	Payload any
}

// A CountryChange is one row of a country's history.
type CountryChange struct {
	Country   string
	Version   int
	Allowed   bool
	SignoffID ids.ID
	By        ids.ID
}

// A SettingChange is one row of a setting's history.
type SettingChange struct {
	Key       string
	Version   int
	Value     string
	SignoffID ids.ID
	By        ids.ID
}

type contentState struct {
	signoffs  []domain.ContentSignoff
	releases  []domain.ContentRelease
	countries map[string]domain.CountryPolicy
	countryLg []CountryChange
	settings  map[string]ports.SettingValue
	settingLg []SettingChange
	events    []PlatformEvent
}

// Content is an in-memory ports.ContentStore. Every method is atomic, like a transaction: a failing
// record undoes the change.
type Content struct {
	mu       sync.Mutex
	s        contentState
	failures map[string]error
}

var _ ports.ContentStore = (*Content)(nil)

// NewContent returns an empty register.
func NewContent() *Content {
	return &Content{s: contentState{countries: map[string]domain.CountryPolicy{}, settings: map[string]ports.SettingValue{}}, failures: map[string]error{}}
}

// Fail makes the next calls of a method (for example "Release") return err; nil clears it.
func (c *Content) Fail(method string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		delete(c.failures, method)
		return
	}
	c.failures[method] = err
}

// Events returns the platform events added to the outbox, oldest first.
func (c *Content) Events() []PlatformEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.s.events)
}

// CountryLog returns every change of a country, oldest first.
func (c *Content) CountryLog() []CountryChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.s.countryLg)
}

// SettingLog returns every change of a setting, oldest first.
func (c *Content) SettingLog() []SettingChange {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.s.settingLg)
}

// tx runs f on a copy of the state and keeps the copy when f succeeds. f calls the entry's record itself,
// on the paths that change something: a call that changes nothing writes no entry. The caller holds the lock.
func (c *Content) tx(f func(s *contentState) error) error {
	s := c.s
	s.signoffs, s.releases = slices.Clone(c.s.signoffs), slices.Clone(c.s.releases)
	s.countryLg, s.settingLg, s.events = slices.Clone(c.s.countryLg), slices.Clone(c.s.settingLg), slices.Clone(c.s.events)
	s.countries, s.settings = cloneMap(c.s.countries), cloneMap(c.s.settings)
	if err := f(&s); err != nil {
		return err
	}
	c.s = s
	return nil
}

// RecordSignoff implements ports.ContentStore.
func (c *Content) RecordSignoff(ctx context.Context, so domain.ContentSignoff, record func(ctx context.Context, tx db.DBTX) error) (domain.ContentSignoff, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["RecordSignoff"]; err != nil {
		return domain.ContentSignoff{}, err
	}
	err := c.tx(func(s *contentState) error {
		for _, o := range s.signoffs {
			if o.Kind == so.Kind && o.Hash == so.Hash && strings.EqualFold(o.Signer, so.Signer) {
				return domain.ErrAlreadySignedOff
			}
		}
		s.signoffs = append(s.signoffs, so)
		s.events = append(s.events, PlatformEvent{Type: domain.EventSignoffRecorded, Payload: domain.SignoffRecordedEvent{
			SignoffID: so.ID, Kind: so.Kind, Ref: so.Ref, Hash: so.Hash.String(), Role: so.Role}})
		return record(ctx, nil)
	})
	if err != nil {
		return domain.ContentSignoff{}, err
	}
	return so, nil
}

// Signoffs implements ports.ContentStore.
func (c *Content) Signoffs(_ context.Context, kind domain.SignoffKind, limit int) ([]domain.ContentSignoff, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["Signoffs"]; err != nil {
		return nil, err
	}
	var out []domain.ContentSignoff
	for i := len(c.s.signoffs) - 1; i >= 0 && len(out) < limit; i-- {
		if c.s.signoffs[i].Kind == kind {
			out = append(out, c.s.signoffs[i])
		}
	}
	return out, nil
}

// HasSignoff implements ports.ContentStore.
func (c *Content) HasSignoff(_ context.Context, kind domain.SignoffKind, hash domain.ContentHash) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["HasSignoff"]; err != nil {
		return false, err
	}
	return c.has(&c.s, kind, hash) != nil, nil
}

func (c *Content) has(s *contentState, kind domain.SignoffKind, hash domain.ContentHash) *domain.ContentSignoff {
	for i := range s.signoffs {
		if s.signoffs[i].Kind == kind && s.signoffs[i].Hash == hash {
			return &s.signoffs[i]
		}
	}
	return nil
}

// Release implements ports.ContentStore.
func (c *Content) Release(ctx context.Context, id ids.ID, kind domain.SignoffKind, ref string, hash domain.ContentHash, by ids.ID, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.ContentRelease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["Release"]; err != nil {
		return domain.ContentRelease{}, err
	}
	var out domain.ContentRelease
	err := c.tx(func(s *contentState) error {
		so := c.has(s, kind, hash)
		if so == nil {
			return domain.ErrNotSignedOff
		}
		for _, r := range s.releases {
			if r.Kind == kind && r.Hash == hash {
				return domain.ErrAlreadyReleased
			}
		}
		out = domain.ContentRelease{ID: id, Kind: kind, Ref: ref, Hash: hash, SignoffID: so.ID, ReleasedBy: by, ReleasedAt: now}
		s.releases = append(s.releases, out)
		s.events = append(s.events, PlatformEvent{Type: domain.EventContentReleased, Payload: domain.ContentReleasedEvent{
			ReleaseID: out.ID, Kind: kind, Ref: ref, Hash: hash.String(), SignoffID: so.ID}})
		return record(ctx, nil)
	})
	if err != nil {
		return domain.ContentRelease{}, err
	}
	return out, nil
}

// Releases implements ports.ContentStore.
func (c *Content) Releases(_ context.Context, kind domain.SignoffKind, limit int) ([]domain.ContentRelease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["Releases"]; err != nil {
		return nil, err
	}
	var out []domain.ContentRelease
	for i := len(c.s.releases) - 1; i >= 0 && len(out) < limit; i-- {
		if c.s.releases[i].Kind == kind {
			out = append(out, c.s.releases[i])
		}
	}
	return out, nil
}

// Countries implements ports.ContentStore.
func (c *Content) Countries(context.Context) ([]domain.CountryPolicy, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["Countries"]; err != nil {
		return nil, err
	}
	var out []domain.CountryPolicy
	for _, p := range c.s.countries {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b domain.CountryPolicy) int { return strings.Compare(a.Country, b.Country) })
	return out, nil
}

// SetCountry implements ports.ContentStore.
func (c *Content) SetCountry(ctx context.Context, country string, allowed bool, signoff ids.ID, by ids.ID, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.CountryPolicy, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["SetCountry"]; err != nil {
		return domain.CountryPolicy{}, false, err
	}
	var (
		out     domain.CountryPolicy
		changed bool
	)
	err := c.tx(func(s *contentState) error {
		cur, known := s.countries[country]
		if known && cur.Allowed == allowed {
			out = cur
			return nil
		}
		if !known && !allowed {
			out = domain.CountryPolicy{Country: country}
			return nil
		}
		if allowed {
			ok := false
			for _, so := range s.signoffs {
				if so.ID == signoff && so.Kind == domain.SignoffCountry && so.Ref == domain.CountryRef(country) {
					ok = true
				}
			}
			if !ok {
				return domain.ErrNotSignedOff
			}
		}
		out = domain.CountryPolicy{Country: country, Allowed: allowed, Version: cur.Version + 1, ChangedAt: now}
		ev := domain.CountryEvent{Country: country, Version: out.Version}
		typ := domain.EventCountryDisabled
		if allowed {
			out.SignoffID = signoff
			ev.SignoffID = signoff.String()
			typ = domain.EventCountryEnabled
		}
		s.countries[country] = out
		s.countryLg = append(s.countryLg, CountryChange{Country: country, Version: out.Version, Allowed: allowed, SignoffID: out.SignoffID, By: by})
		s.events = append(s.events, PlatformEvent{Type: typ, Payload: ev})
		changed = true
		return record(ctx, nil)
	})
	if err != nil {
		return domain.CountryPolicy{}, false, err
	}
	return out, changed, nil
}

// Setting implements ports.SettingReader.
func (c *Content) Setting(_ context.Context, key string) (ports.SettingValue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["Setting"]; err != nil {
		return ports.SettingValue{}, err
	}
	return c.setting(key)
}

func (c *Content) setting(key string) (ports.SettingValue, error) {
	def, ok := domain.SettingDefault(key)
	if !ok {
		return ports.SettingValue{}, domain.ErrInvalid
	}
	if v, ok := c.s.settings[key]; ok {
		return v, nil
	}
	return ports.SettingValue{Key: key, Value: def}, nil
}

// Settings implements ports.ContentStore.
func (c *Content) Settings(context.Context) ([]ports.SettingValue, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["Settings"]; err != nil {
		return nil, err
	}
	var out []ports.SettingValue
	for _, key := range domain.SettingKeys() {
		if key == domain.SettingRealDataAllowed {
			continue
		}
		v, _ := c.setting(key)
		out = append(out, v)
	}
	return out, nil
}

// SetSetting implements ports.ContentStore.
func (c *Content) SetSetting(ctx context.Context, key, value string, signoff ids.ID, by ids.ID, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (ports.SettingValue, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["SetSetting"]; err != nil {
		return ports.SettingValue{}, false, err
	}
	var (
		out     ports.SettingValue
		changed bool
	)
	err := c.tx(func(s *contentState) error {
		if key == domain.SettingRealDataAllowed {
			return domain.ErrInvalid
		}
		cur, err := c.setting(key)
		if err != nil {
			return err
		}
		if cur.Value == value {
			out = cur
			return nil
		}
		var evidence ids.ID
		if kind, needs := domain.SettingNeedsSignoff(key, value); needs {
			ok := false
			for _, so := range s.signoffs {
				if so.ID == signoff && so.Kind == kind && so.Ref == domain.ReviewsRef {
					ok = true
				}
			}
			if !ok {
				return domain.ErrNotSignedOff
			}
			evidence = signoff
		}
		out = ports.SettingValue{Key: key, Value: value, Version: cur.Version + 1, ChangedAt: now, Set: true}
		s.settings[key] = out
		s.settingLg = append(s.settingLg, SettingChange{Key: key, Version: out.Version, Value: value, SignoffID: evidence, By: by})
		s.events = append(s.events, PlatformEvent{Type: domain.EventSettingChanged, Payload: domain.SettingChangedEvent{Key: key, Version: out.Version}})
		changed = true
		return record(ctx, nil)
	})
	if err != nil {
		return ports.SettingValue{}, false, err
	}
	return out, changed, nil
}

var _ ports.PlatformReader = (*Content)(nil)

// PlatformSetting implements ports.PlatformReader.
func (c *Content) PlatformSetting(_ context.Context, key string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["PlatformSetting"]; err != nil {
		return "", false, err
	}
	v, ok := c.s.settings[key]
	return v.Value, ok, nil
}

// OpenCountries implements ports.PlatformReader.
func (c *Content) OpenCountries(context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["OpenCountries"]; err != nil {
		return nil, err
	}
	var out []string
	for cc, p := range c.s.countries {
		if p.Allowed {
			out = append(out, cc)
		}
	}
	slices.Sort(out)
	return out, nil
}

// SignedOff implements ports.PlatformReader.
func (c *Content) SignedOff(_ context.Context, kind domain.SignoffKind, hash domain.ContentHash) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.failures["SignedOff"]; err != nil {
		return false, err
	}
	return c.has(&c.s, kind, hash) != nil, nil
}

// Put stores a raw value under a key without any check, as a row edited by hand or damaged would be.
func (c *Content) Put(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.s.settings[key] = ports.SettingValue{Key: key, Value: value, Version: 1, Set: true}
}
