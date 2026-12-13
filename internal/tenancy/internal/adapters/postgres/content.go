package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Content is the console's side of content governance. Its pool connects as the console's role.
type Content struct {
	Pool   *pgxpool.Pool
	Outbox *outbox.Writer
}

var _ ports.ContentStore = (*Content)(nil)

// raise adds a platform event (one with no clinic) in the transaction of the change it announces.
func (c *Content) raise(ctx context.Context, tx pgx.Tx, typ string, payload any) error {
	if c.Outbox == nil {
		return errors.New("tenancy: the outbox writer is not set")
	}
	_, err := c.Outbox.Add(ctx, tx, outbox.Event{Platform: true, Type: typ, Payload: payload})
	return err
}

const signoffColumns = `id, kind, content_ref, content_hash, signer_name, signer_role, signed_on, evidence, recorded_by, recorded_at`

func scanSignoff(row pgx.Row) (domain.ContentSignoff, error) {
	var (
		s    domain.ContentSignoff
		hash []byte
	)
	if err := row.Scan(&s.ID, &s.Kind, &s.Ref, &hash, &s.Signer, &s.Role, &s.SignedOn, &s.Evidence, &s.RecordedBy, &s.RecordedAt); err != nil {
		return domain.ContentSignoff{}, err
	}
	h, ok := domain.ContentHashOf(hash)
	if !ok {
		return domain.ContentSignoff{}, fmt.Errorf("a sign-off holds a hash of %d bytes", len(hash))
	}
	s.Hash = h
	s.SignedOn = s.SignedOn.UTC()
	return s, nil
}

// RecordSignoff implements ports.ContentStore.
func (c *Content) RecordSignoff(ctx context.Context, s domain.ContentSignoff, record func(ctx context.Context, tx db.DBTX) error) (domain.ContentSignoff, error) {
	err := db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO tenancy.signoff (id, kind, content_ref, content_hash, signer_name, signer_role, signed_on, evidence, recorded_by, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			s.ID, string(s.Kind), s.Ref, s.Hash[:], s.Signer, string(s.Role), s.SignedOn, s.Evidence, s.RecordedBy, s.RecordedAt)
		if code, constraint := pgCode(err); code == "23505" && constraint == "signoff_once" {
			return domain.ErrAlreadySignedOff
		}
		if err != nil {
			return err
		}
		if err := c.raise(ctx, tx, domain.EventSignoffRecorded, domain.SignoffRecordedEvent{
			SignoffID: s.ID, Kind: s.Kind, Ref: s.Ref, Hash: s.Hash.String(), Role: s.Role}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	if errors.Is(err, domain.ErrAlreadySignedOff) {
		return domain.ContentSignoff{}, err
	}
	if err != nil {
		return domain.ContentSignoff{}, wrap("record a sign-off", err)
	}
	return s, nil
}

// Signoffs implements ports.ContentStore.
func (c *Content) Signoffs(ctx context.Context, kind domain.SignoffKind, limit int) ([]domain.ContentSignoff, error) {
	rows, err := c.Pool.Query(ctx, `SELECT `+signoffColumns+` FROM tenancy.signoff WHERE kind = $1 ORDER BY recorded_at DESC, id LIMIT $2`, string(kind), limit)
	if err != nil {
		return nil, wrap("list sign-offs", err)
	}
	defer rows.Close()
	var out []domain.ContentSignoff
	for rows.Next() {
		s, err := scanSignoff(rows)
		if err != nil {
			return nil, wrap("list sign-offs", err)
		}
		out = append(out, s)
	}
	return out, wrap("list sign-offs", rows.Err())
}

// HasSignoff implements ports.ContentStore.
func (c *Content) HasSignoff(ctx context.Context, kind domain.SignoffKind, hash domain.ContentHash) (bool, error) {
	var ok bool
	err := c.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tenancy.signoff WHERE kind = $1 AND content_hash = $2)`, string(kind), hash[:]).Scan(&ok)
	return ok, wrap("look for a sign-off", err)
}

// Release implements ports.ContentStore.
func (c *Content) Release(ctx context.Context, id ids.ID, kind domain.SignoffKind, ref string, hash domain.ContentHash, by ids.ID, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.ContentRelease, error) {
	var out domain.ContentRelease
	err := db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		// The sign-off is looked for in this transaction, so a release cannot rest on one that is not
		// there; the register is append-only, so it cannot go between the look and the insert.
		var signoff ids.ID
		err := tx.QueryRow(ctx, `SELECT id FROM tenancy.signoff WHERE kind = $1 AND content_hash = $2 ORDER BY recorded_at, id LIMIT 1`,
			string(kind), hash[:]).Scan(&signoff)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotSignedOff
		}
		if err != nil {
			return err
		}
		out = domain.ContentRelease{ID: id, Kind: kind, Ref: ref, Hash: hash, SignoffID: signoff, ReleasedBy: by, ReleasedAt: now}
		_, err = tx.Exec(ctx, `
			INSERT INTO tenancy.content_release (id, kind, content_ref, content_hash, signoff_id, released_by, released_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, out.ID, string(kind), ref, hash[:], signoff, by, now)
		if code, _ := pgCode(err); code == "23505" {
			return domain.ErrAlreadyReleased
		}
		if err != nil {
			return err
		}
		if err := c.raise(ctx, tx, domain.EventContentReleased, domain.ContentReleasedEvent{
			ReleaseID: out.ID, Kind: kind, Ref: ref, Hash: hash.String(), SignoffID: signoff}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	if errors.Is(err, domain.ErrNotSignedOff) || errors.Is(err, domain.ErrAlreadyReleased) {
		return domain.ContentRelease{}, err
	}
	if err != nil {
		return domain.ContentRelease{}, wrap("release content", err)
	}
	return out, nil
}

// Releases implements ports.ContentStore.
func (c *Content) Releases(ctx context.Context, kind domain.SignoffKind, limit int) ([]domain.ContentRelease, error) {
	rows, err := c.Pool.Query(ctx, `
		SELECT id, kind, content_ref, content_hash, signoff_id, released_by, released_at
		  FROM tenancy.content_release WHERE kind = $1 ORDER BY released_at DESC, id LIMIT $2`, string(kind), limit)
	if err != nil {
		return nil, wrap("list releases", err)
	}
	defer rows.Close()
	var out []domain.ContentRelease
	for rows.Next() {
		var (
			r    domain.ContentRelease
			hash []byte
		)
		if err := rows.Scan(&r.ID, &r.Kind, &r.Ref, &hash, &r.SignoffID, &r.ReleasedBy, &r.ReleasedAt); err != nil {
			return nil, wrap("list releases", err)
		}
		h, ok := domain.ContentHashOf(hash)
		if !ok {
			return nil, fmt.Errorf("tenancy: a release holds a hash of %d bytes", len(hash))
		}
		r.Hash = h
		out = append(out, r)
	}
	return out, wrap("list releases", rows.Err())
}

// Countries implements ports.ContentStore.
func (c *Content) Countries(ctx context.Context) ([]domain.CountryPolicy, error) {
	rows, err := c.Pool.Query(ctx, `SELECT country, patients_allowed, signoff_id, version, changed_at FROM tenancy.country_policy ORDER BY country`)
	if err != nil {
		return nil, wrap("list countries", err)
	}
	defer rows.Close()
	var out []domain.CountryPolicy
	for rows.Next() {
		var (
			p       domain.CountryPolicy
			signoff *ids.ID
		)
		if err := rows.Scan(&p.Country, &p.Allowed, &signoff, &p.Version, &p.ChangedAt); err != nil {
			return nil, wrap("list countries", err)
		}
		if signoff != nil {
			p.SignoffID = *signoff
		}
		out = append(out, p)
	}
	return out, wrap("list countries", rows.Err())
}

// SetCountry implements ports.ContentStore.
func (c *Content) SetCountry(ctx context.Context, country string, allowed bool, signoff ids.ID, by ids.ID, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.CountryPolicy, bool, error) {
	var (
		out     domain.CountryPolicy
		changed bool
	)
	err := db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		// Two operators changing one country at once are taken in turn, whether or not it has a row yet.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "tenancy.country:"+country); err != nil {
			return err
		}
		var (
			was     bool
			version int
		)
		err := tx.QueryRow(ctx, `SELECT patients_allowed, version FROM tenancy.country_policy WHERE country = $1`, country).Scan(&was, &version)
		known := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if known && was == allowed {
			out = domain.CountryPolicy{Country: country, Allowed: allowed, Version: version}
			return nil // nothing to change, nothing to write
		}
		if !known && !allowed {
			out = domain.CountryPolicy{Country: country}
			return nil // closing a country nobody opened
		}
		var signoffArg any
		if allowed {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tenancy.signoff WHERE id = $1 AND kind = 'COUNTRY' AND content_ref = $2)`,
				signoff, domain.CountryRef(country)).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return domain.ErrNotSignedOff
			}
			signoffArg = signoff
		}
		version++
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.country_policy (country, patients_allowed, signoff_id, version, changed_by, changed_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (country) DO UPDATE
			   SET patients_allowed = EXCLUDED.patients_allowed, signoff_id = EXCLUDED.signoff_id,
			       version = tenancy.country_policy.version + 1, changed_by = EXCLUDED.changed_by, changed_at = EXCLUDED.changed_at`,
			country, allowed, signoffArg, version, by, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.country_policy_history (country, version, patients_allowed, signoff_id, changed_by, changed_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, country, version, allowed, signoffArg, by, now); err != nil {
			return err
		}
		typ := domain.EventCountryDisabled
		ev := domain.CountryEvent{Country: country, Version: version}
		if allowed {
			typ = domain.EventCountryEnabled
			ev.SignoffID = signoff.String()
		}
		if err := c.raise(ctx, tx, typ, ev); err != nil {
			return err
		}
		if err := record(ctx, tx); err != nil {
			return err
		}
		out = domain.CountryPolicy{Country: country, Allowed: allowed, Version: version, ChangedAt: now}
		if allowed {
			out.SignoffID = signoff
		}
		changed = true
		return nil
	})
	if errors.Is(err, domain.ErrNotSignedOff) {
		return domain.CountryPolicy{}, false, err
	}
	if err != nil {
		return domain.CountryPolicy{}, false, wrap("change a country", err)
	}
	return out, changed, nil
}

// Setting implements ports.SettingReader.
func (c *Content) Setting(ctx context.Context, key string) (ports.SettingValue, error) {
	return readSetting(ctx, c.Pool, key)
}

func readSetting(ctx context.Context, q queryRower, key string) (ports.SettingValue, error) {
	def, ok := domain.SettingDefault(key)
	if !ok {
		return ports.SettingValue{}, domain.ErrInvalid
	}
	v := ports.SettingValue{Key: key, Value: def}
	err := q.QueryRow(ctx, `SELECT value, version, changed_at FROM tenancy.platform_setting WHERE key = $1`, key).Scan(&v.Value, &v.Version, &v.ChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		return ports.SettingValue{}, wrap("read a setting", err)
	}
	v.Set = true
	return v, nil
}

// Settings implements ports.ContentStore.
func (c *Content) Settings(ctx context.Context) ([]ports.SettingValue, error) {
	var out []ports.SettingValue
	for _, key := range domain.SettingKeys() {
		if key == domain.SettingRealDataAllowed {
			continue // the gate has its own page and its own sign-offs
		}
		v, err := readSetting(ctx, c.Pool, key)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// SetSetting implements ports.ContentStore.
func (c *Content) SetSetting(ctx context.Context, key, value string, signoff ids.ID, by ids.ID, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (ports.SettingValue, bool, error) {
	var (
		out     ports.SettingValue
		changed bool
	)
	err := db.InTx(ctx, c.Pool, func(tx pgx.Tx) error {
		def, ok := domain.SettingDefault(key)
		if !ok || key == domain.SettingRealDataAllowed {
			return domain.ErrInvalid
		}
		// Two operators changing one setting at once are taken in turn, whether or not it has a row yet.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "tenancy.setting:"+key); err != nil {
			return err
		}
		cur := ports.SettingValue{Key: key, Value: def}
		err := tx.QueryRow(ctx, `SELECT value, version, changed_at FROM tenancy.platform_setting WHERE key = $1`, key).Scan(&cur.Value, &cur.Version, &cur.ChangedAt)
		if err == nil {
			cur.Set = true
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if cur.Value == value {
			out = cur
			return nil
		}
		evidence := []byte("{}")
		if kind, needs := domain.SettingNeedsSignoff(key, value); needs {
			var found bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tenancy.signoff WHERE id = $1 AND kind = $2 AND content_ref = $3)`,
				signoff, string(kind), domain.ReviewsRef).Scan(&found); err != nil {
				return err
			}
			if !found {
				return domain.ErrNotSignedOff
			}
			evidence = []byte(`{"signoff_id":"` + signoff.String() + `"}`)
		}
		version := cur.Version + 1
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.platform_setting (key, value, version, changed_by, changed_at) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (key) DO UPDATE
			   SET value = EXCLUDED.value, version = EXCLUDED.version, changed_by = EXCLUDED.changed_by, changed_at = EXCLUDED.changed_at`, key, value, version, by, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.platform_setting_history (key, version, value, changed_by, changed_at, evidence) VALUES ($1, $2, $3, $4, $5, $6)`,
			key, version, value, by, now, evidence); err != nil {
			return err
		}
		if err := c.raise(ctx, tx, domain.EventSettingChanged, domain.SettingChangedEvent{Key: key, Version: version}); err != nil {
			return err
		}
		if err := record(ctx, tx); err != nil {
			return err
		}
		out = ports.SettingValue{Key: key, Value: value, Version: version, ChangedAt: now, Set: true}
		changed = true
		return nil
	})
	if errors.Is(err, domain.ErrNotSignedOff) || errors.Is(err, domain.ErrInvalid) {
		return ports.SettingValue{}, false, err
	}
	if err != nil {
		return ports.SettingValue{}, false, wrap("change a setting", err)
	}
	return out, changed, nil
}
