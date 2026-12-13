package app

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// RecordSignoff records an approval of one exact version of some content. It needs a fresh second
// factor: a sign-off is what lets content reach every clinic.
func (c *Console) RecordSignoff(ctx context.Context, in domain.ContentSignoffInput) (domain.ContentSignoff, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.ContentSignoff{}, err
	}
	id := ids.New()
	return c.Content.RecordSignoff(ctx, id, in, c.recorder(ports.FactSignoffRecorded, ports.Subject{Kind: "signoff", ID: id}))
}

// ReleaseContent lets a signed version of content reach the clinics, with a fresh second factor.
func (c *Console) ReleaseContent(ctx context.Context, in domain.ReleaseInput) (domain.ContentRelease, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.ContentRelease{}, err
	}
	id := ids.New()
	return c.Content.Release(ctx, id, in, c.recorder(ports.FactContentReleased, ports.Subject{Kind: "release", ID: id}))
}

// SetCountry opens or closes a country for patients, with a fresh second factor. Opening needs the
// lawyer's COUNTRY sign-off. changed is false when the country was already in that state.
func (c *Console) SetCountry(ctx context.Context, country string, allowed bool, signoff ids.ID) (domain.CountryPolicy, bool, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return domain.CountryPolicy{}, false, err
	}
	fact := ports.FactCountryDisabled
	if allowed {
		fact = ports.FactCountryEnabled
	}
	return c.Content.SetCountry(ctx, country, allowed, signoff, c.recorder(fact, ports.Subject{}))
}

// SetSetting changes a platform setting other than the real-data gate, with a fresh second factor.
func (c *Console) SetSetting(ctx context.Context, key, value string, signoff ids.ID) (ports.SettingValue, bool, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return ports.SettingValue{}, false, err
	}
	return c.Content.SetSetting(ctx, key, value, signoff, c.recorder(ports.FactSettingChanged, ports.Subject{}))
}

// Gates shows every gate between the platform and real patients in one view.
func (c *Console) Gates(ctx context.Context) (Gates, error) {
	if _, err := c.operator(ctx); err != nil {
		return Gates{}, err
	}
	return c.Content.Gates(ctx)
}

// Signoffs lists a kind's sign-offs, newest first.
func (c *Console) Signoffs(ctx context.Context, kind domain.SignoffKind) ([]domain.ContentSignoff, error) {
	if _, err := c.operator(ctx); err != nil {
		return nil, err
	}
	return c.Content.Signoffs(ctx, kind)
}

// Setting returns one platform setting other than the real-data gate (which has Gate).
func (c *Console) Setting(ctx context.Context, key string) (ports.SettingValue, error) {
	if _, err := c.operator(ctx); err != nil {
		return ports.SettingValue{}, err
	}
	if key == domain.SettingRealDataAllowed {
		return ports.SettingValue{}, ErrUnknownSetting
	}
	if _, ok := domain.SettingDefault(key); !ok {
		return ports.SettingValue{}, ErrUnknownSetting
	}
	return c.Content.Store.Setting(ctx, key)
}
