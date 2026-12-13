package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Content is platform content governance (design 6, TC13, TC15): the sign-off register, the releases of
// content that rests on a sign-off, the country policy and the platform settings. Every call needs the
// platform operator in the context and refuses anyone else.
type Content struct {
	Store ports.ContentStore
	Gate  ports.GoLiveStore // the real-data gate, shown on the gates page
	Clock clock.Clock
	Log   *slog.Logger
}

// NewContent checks the dependencies.
func NewContent(c *Content) (*Content, error) {
	if c.Store == nil {
		return nil, errors.New("tenancy: Content needs a content store")
	}
	if c.Clock == nil {
		c.Clock = clock.System{}
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return c, nil
}

// ErrNotSignedOff and the other errors of governance are the domain's, so every caller matches one value.
var (
	ErrNotSignedOff     = domain.ErrNotSignedOff
	ErrAlreadySignedOff = domain.ErrAlreadySignedOff
	ErrAlreadyReleased  = domain.ErrAlreadyReleased
)

// pageSize is how many sign-offs and releases of one kind the gates page shows.
const pageSize = 20

// RecordSignoff adds an approval to the register. record writes the audit entry in the same transaction;
// id is the sign-off's id, chosen by the caller so the entry can name it.
func (c *Content) RecordSignoff(ctx context.Context, id ids.ID, in domain.ContentSignoffInput, record func(ctx context.Context, tx db.DBTX) error) (domain.ContentSignoff, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return domain.ContentSignoff{}, err
	}
	now := c.Clock.Now().UTC()
	s, err := in.Clean(now)
	if err != nil {
		return domain.ContentSignoff{}, err
	}
	s.ID, s.RecordedBy, s.RecordedAt = id, by, now
	return c.Store.RecordSignoff(ctx, s, record)
}

// Release lets a version of content reach the clinics. It stops, and writes nothing, when no sign-off
// exists for exactly that version, so content that changed after it was signed does not go.
func (c *Content) Release(ctx context.Context, id ids.ID, in domain.ReleaseInput, record func(ctx context.Context, tx db.DBTX) error) (domain.ContentRelease, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return domain.ContentRelease{}, err
	}
	kind, ref, hash, err := in.Clean()
	if err != nil {
		return domain.ContentRelease{}, err
	}
	return c.Store.Release(ctx, id, kind, ref, hash, by, c.Clock.Now().UTC(), record)
}

// SetCountry opens a country to patients on a COUNTRY sign-off for exactly that country, or closes it.
// It reports whether anything changed: asking for the state a country is in writes no entry.
func (c *Content) SetCountry(ctx context.Context, country string, allowed bool, signoff ids.ID, record func(ctx context.Context, tx db.DBTX) error) (domain.CountryPolicy, bool, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return domain.CountryPolicy{}, false, err
	}
	cc, ok := domain.CleanCountry(country)
	if !ok {
		return domain.CountryPolicy{}, false, &domain.ValidationError{Fields: []domain.FieldError{{Field: "country", Reason: "is a two-letter country code such as KE"}}}
	}
	if allowed && signoff.IsZero() {
		return domain.CountryPolicy{}, false, &domain.ValidationError{Fields: []domain.FieldError{{Field: "signoff_id", Reason: "is required to open a country: record the lawyer's COUNTRY sign-off first"}}}
	}
	if !allowed {
		signoff = ids.ID{}
	}
	return c.Store.SetCountry(ctx, cc, allowed, signoff, by, c.Clock.Now().UTC(), record)
}

// SetSetting changes a platform setting other than the real-data gate, which has its own call. A value
// that opens something (reviews_allowed true) needs the id of the right sign-off.
func (c *Content) SetSetting(ctx context.Context, key, value string, signoff ids.ID, record func(ctx context.Context, tx db.DBTX) error) (ports.SettingValue, bool, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return ports.SettingValue{}, false, err
	}
	if key == domain.SettingRealDataAllowed {
		return ports.SettingValue{}, false, &domain.ValidationError{Fields: []domain.FieldError{{Field: "key", Reason: "has its own page: open it with the two sign-offs and the typed phrase"}}}
	}
	if _, known := domain.SettingDefault(key); !known {
		return ports.SettingValue{}, false, ErrUnknownSetting
	}
	value, err = domain.CleanSetting(key, value)
	if err != nil {
		return ports.SettingValue{}, false, err
	}
	if _, needs := domain.SettingNeedsSignoff(key, value); needs && signoff.IsZero() {
		return ports.SettingValue{}, false, &domain.ValidationError{Fields: []domain.FieldError{{Field: "signoff_id", Reason: "is required to open " + key + ": record the lawyer's REVIEWS_CLEARANCE sign-off first"}}}
	}
	return c.Store.SetSetting(ctx, key, value, signoff, by, c.Clock.Now().UTC(), record)
}

// A KindView is one kind of content on the gates page: who may sign it, what was signed and released.
type KindView struct {
	Kind       domain.SignoffKind
	Signers    []domain.SignerRole
	Releasable bool
	Signoffs   []domain.ContentSignoff
	Releases   []domain.ContentRelease
	// Pending are the signed versions that were not released yet, newest first.
	Pending []domain.ContentSignoff
}

// Gates is the gates page: everything that stands between the platform and real patients, in one view.
type Gates struct {
	RealData  domain.Gate
	Settings  []ports.SettingValue
	Countries []domain.CountryPolicy
	Kinds     []KindView
}

// Gates returns the state of every gate. A part that cannot be read fails the whole view: a page that
// hid a gate it could not read would look as if the gate were closed.
func (c *Content) Gates(ctx context.Context) (Gates, error) {
	if _, err := operatorID(ctx); err != nil {
		return Gates{}, err
	}
	var g Gates
	var err error
	if c.Gate != nil {
		if g.RealData, err = c.Gate.Gate(ctx); err != nil {
			return Gates{}, err
		}
	}
	if g.Settings, err = c.Store.Settings(ctx); err != nil {
		return Gates{}, err
	}
	if g.Countries, err = c.Store.Countries(ctx); err != nil {
		return Gates{}, err
	}
	for _, kind := range domain.SignoffKinds() {
		v := KindView{Kind: kind, Signers: kind.Signers(), Releasable: kind.Releasable()}
		if v.Signoffs, err = c.Store.Signoffs(ctx, kind, pageSize); err != nil {
			return Gates{}, err
		}
		if v.Releasable {
			if v.Releases, err = c.Store.Releases(ctx, kind, pageSize); err != nil {
				return Gates{}, err
			}
			released := map[domain.ContentHash]bool{}
			for _, r := range v.Releases {
				released[r.Hash] = true
			}
			seen := map[domain.ContentHash]bool{}
			for _, s := range v.Signoffs {
				if !released[s.Hash] && !seen[s.Hash] {
					v.Pending = append(v.Pending, s)
					seen[s.Hash] = true
				}
			}
		}
		g.Kinds = append(g.Kinds, v)
	}
	return g, nil
}

// Signoffs lists a kind's sign-offs, newest first.
func (c *Content) Signoffs(ctx context.Context, kind domain.SignoffKind) ([]domain.ContentSignoff, error) {
	if _, err := operatorID(ctx); err != nil {
		return nil, err
	}
	if !kind.Valid() {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "kind", Reason: "is not a kind of content"}}}
	}
	return c.Store.Signoffs(ctx, kind, 200)
}

// DueDays returns how many days after issue an invoice falls due. Anything that cannot be read or is out
// of range is the default, so an invoice always gets a due date.
func DueDays(ctx context.Context, r ports.SettingReader, log *slog.Logger) int {
	if r == nil {
		return domain.DueDays
	}
	v, err := r.Setting(ctx, domain.SettingInvoiceDueDays)
	if err != nil {
		if log != nil {
			log.Error("tenancy: could not read invoice_due_days; using the default", "err", fmt.Sprint(err))
		}
		return domain.DueDays
	}
	return domain.DueDaysOf(v.Value)
}
