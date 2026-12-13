package ports

import (
	"context"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// A SettingValue is what a platform setting holds now. Set is false for a setting nobody has changed,
// whose value is then the code's default.
type SettingValue struct {
	Key       string
	Value     string
	Version   int
	ChangedAt time.Time
	Set       bool
}

// SettingReader reads the platform settings. The billing run reads invoice_due_days through it.
type SettingReader interface {
	// Setting returns one setting, or the default when none was ever saved.
	Setting(ctx context.Context, key string) (SettingValue, error)
}

// ContentStore is the console's side of content governance: the sign-off register, the releases, the
// country policy and the settings. Each change is written together with its outbox event and the
// audit entry that records it (record runs inside the same transaction and its error undoes the change).
type ContentStore interface {
	SettingReader

	// RecordSignoff adds a sign-off to the register. The same person's approval of the same content
	// recorded twice is ErrAlreadySignedOff (domain), and nothing is written.
	RecordSignoff(ctx context.Context, s domain.ContentSignoff, record func(ctx context.Context, tx db.DBTX) error) (domain.ContentSignoff, error)
	// Signoffs lists a kind's sign-offs, newest first.
	Signoffs(ctx context.Context, kind domain.SignoffKind, limit int) ([]domain.ContentSignoff, error)
	// HasSignoff reports whether any person approved exactly this content.
	HasSignoff(ctx context.Context, kind domain.SignoffKind, hash domain.ContentHash) (bool, error)

	// Release records that this version reached the clinics. It looks for the sign-off in the same
	// transaction: none is domain.ErrNotSignedOff, and a version released before is
	// domain.ErrAlreadyReleased. Nothing is written in either case.
	Release(ctx context.Context, id ids.ID, kind domain.SignoffKind, ref string, hash domain.ContentHash, by ids.ID, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.ContentRelease, error)
	// Releases lists a kind's releases, newest first.
	Releases(ctx context.Context, kind domain.SignoffKind, limit int) ([]domain.ContentRelease, error)

	// Countries lists every country the platform has a decision for.
	Countries(ctx context.Context) ([]domain.CountryPolicy, error)
	// SetCountry opens or closes a country. Opening needs the id of a COUNTRY sign-off for exactly that
	// country, checked in the transaction (domain.ErrNotSignedOff). Asking for the state it is in
	// changes nothing, writes nothing and reports changed false.
	SetCountry(ctx context.Context, country string, allowed bool, signoff ids.ID, by ids.ID, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (policy domain.CountryPolicy, changed bool, err error)

	// Settings lists every setting but the real-data gate, with its default when none was saved.
	Settings(ctx context.Context) ([]SettingValue, error)
	// SetSetting changes a setting. A value that needs a sign-off (reviews_allowed true) needs the id of
	// one of the right kind for exactly that setting, checked in the transaction. The same value changes
	// nothing and reports changed false.
	SetSetting(ctx context.Context, key, value string, signoff ids.ID, by ids.ID, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (v SettingValue, changed bool, err error)
}

// PlatformReader is what the API's side can read of the platform's own tables: the few answers every
// module may ask (Tenancy.Setting, OpenCountries, RequireSignoff). It runs as the clinic side's role,
// which can read these columns and no more.
type PlatformReader interface {
	// PlatformSetting returns a setting's saved value; set is false when none was saved.
	PlatformSetting(ctx context.Context, key string) (value string, set bool, err error)
	// OpenCountries lists the countries open for patients, as upper-case codes.
	OpenCountries(ctx context.Context) ([]string, error)
	// SignedOff reports whether any person approved exactly this content.
	SignedOff(ctx context.Context, kind domain.SignoffKind, hash domain.ContentHash) (bool, error)
}
