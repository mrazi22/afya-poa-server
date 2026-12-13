package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

var cT0 = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

// contentSide is the content store and the API's read side over it, the fake or the database.
type contentSide struct {
	store  ports.ContentStore
	reader ports.PlatformReader
	op     ids.ID
	// events are the platform events so far, by type, oldest first.
	events func() []string
	pg     *env
}

// contentEvents are the types of the events content governance raises.
var contentEvents = []string{"signoff.recorded", "content.released", "country.enabled", "country.disabled", "platform.setting_changed"}

// resetContent removes what the content tests leave in the platform's own tables. The sign-offs, the
// releases and the histories are append-only and their triggers refuse a delete, so the owner turns
// triggers off for this one transaction, as the audit tests do.
func (e env) resetContent(t *testing.T, op ids.ID) {
	t.Helper()
	reset := func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			t.Errorf("reset: %v", err)
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, sql := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM tenancy.content_release`,
			`DELETE FROM tenancy.country_policy_history WHERE country LIKE 'X%'`,
			`DELETE FROM tenancy.country_policy WHERE country LIKE 'X%'`,
			`DELETE FROM tenancy.signoff`,
			`DELETE FROM tenancy.platform_setting_history WHERE key <> 'real_data_allowed'`,
			`DELETE FROM tenancy.platform_setting WHERE key <> 'real_data_allowed'`,
			`DELETE FROM tenancy.outbox WHERE clinic_id = '00000000-0000-0000-0000-000000000000'`,
		} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Errorf("reset: %s: %v", sql, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("reset: %v", err)
		}
	}
	reset()
	t.Cleanup(reset)
}

func eachContentStore(t *testing.T, run func(t *testing.T, s contentSide)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) {
		f := fake.NewContent()
		run(t, contentSide{store: f, reader: f, op: ids.New(), events: func() []string {
			var out []string
			for _, e := range f.Events() {
				out = append(out, e.Type)
			}
			return out
		}})
	})
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		// The platform's own tables are shared by every test that governs content, in every package.
		testkit.Exclusive(t, e.owner, "tenancy.content")
		op := e.operator(t)
		e.resetContent(t, op.ID)
		w, err := outbox.NewWriter("tenancy", clock.System{})
		if err != nil {
			t.Fatal(err)
		}
		c := &postgres.Content{Pool: e.console, Outbox: w}
		run(t, contentSide{store: c, reader: e.reader(), op: op.ID, pg: &e, events: func() []string {
			rows, err := e.owner.Query(context.Background(), `SELECT type FROM tenancy.outbox WHERE clinic_id = '00000000-0000-0000-0000-000000000000' AND type = ANY($1) ORDER BY occurred_at, id`, contentEvents)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var typ string
				if err := rows.Scan(&typ); err != nil {
					t.Fatal(err)
				}
				out = append(out, typ)
			}
			return out
		}})
	})
}

// slowEntry writes no entry but holds its transaction open a moment, so that operators pressing the same
// button at once really overlap instead of running one after another by luck.
func slowEntry(context.Context, db.DBTX) error { time.Sleep(150 * time.Millisecond); return nil }

func (s contentSide) signoff(t *testing.T, kind domain.SignoffKind, ref, content, signer string) domain.ContentSignoff {
	t.Helper()
	role := kind.Signers()[0]
	so := domain.ContentSignoff{ID: ids.New(), Kind: kind, Ref: ref, Hash: domain.HashOf([]byte(content)), Signer: signer, Role: role,
		SignedOn: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), Evidence: "signed email", RecordedBy: s.op, RecordedAt: cT0}
	got, err := s.store.RecordSignoff(context.Background(), so, noEntry)
	if err != nil {
		t.Fatalf("record %s: %v", ref, err)
	}
	return got
}

func TestTheRegisterKeepsEachApprovalOnceAndAnswersForExactlyThatContent(t *testing.T) {
	eachContentStore(t, func(t *testing.T, s contentSide) {
		ctx := context.Background()
		a := s.signoff(t, domain.SignoffBaseForm, "base_form v8", "form v8", "Dr Wanjiru")
		// The same person approving the same content again, in any case, is refused and writes nothing.
		var entries int
		again := a
		again.ID, again.Signer = ids.New(), "DR WANJIRU"
		if _, err := s.store.RecordSignoff(ctx, again, func(context.Context, db.DBTX) error { entries++; return nil }); !errors.Is(err, domain.ErrAlreadySignedOff) || entries != 0 {
			t.Errorf("twice: %v, %d entries", err, entries)
		}
		// Another person, or the same content as another kind, is another sign-off.
		b := s.signoff(t, domain.SignoffBaseForm, "base_form v8", "form v8", "Dr Otieno")
		s.signoff(t, domain.SignoffEmergencyNumbers, "numbers", "form v8", "Dr Wanjiru")

		got, err := s.store.Signoffs(ctx, domain.SignoffBaseForm, 10)
		if err != nil || len(got) != 2 {
			t.Fatalf("list: %+v, %v", got, err)
		}
		ids2 := []ids.ID{got[0].ID, got[1].ID}
		if !slices.Contains(ids2, a.ID) || !slices.Contains(ids2, b.ID) {
			t.Errorf("listed %v", ids2)
		}
		if got[0].Hash != a.Hash || got[0].Role != domain.PhysicianAdviser || !got[0].SignedOn.Equal(a.SignedOn) {
			t.Errorf("a sign-off came back as %+v", got[0])
		}
		if one, _ := s.store.Signoffs(ctx, domain.SignoffBaseForm, 1); len(one) != 1 {
			t.Errorf("a page of one: %d", len(one))
		}

		h, other := domain.HashOf([]byte("form v8")), domain.HashOf([]byte("form v8 changed"))
		for name, tc := range map[string]struct {
			kind domain.SignoffKind
			hash domain.ContentHash
			want bool
		}{"signed": {domain.SignoffBaseForm, h, true}, "changed": {domain.SignoffBaseForm, other, false}, "another kind": {domain.SignoffConsentText, h, false}} {
			if has, err := s.store.HasSignoff(ctx, tc.kind, tc.hash); err != nil || has != tc.want {
				t.Errorf("HasSignoff %s: %v %v", name, has, err)
			}
			if has, err := s.reader.SignedOff(ctx, tc.kind, tc.hash); err != nil || has != tc.want {
				t.Errorf("SignedOff %s: %v %v", name, has, err)
			}
		}
		if ev := s.events(); len(ev) != 3 || ev[0] != "signoff.recorded" {
			t.Errorf("events %v", ev)
		}

		// A failing entry leaves no sign-off and no event.
		boom := errors.New("the trail is down")
		c := domain.ContentSignoff{ID: ids.New(), Kind: domain.SignoffControlledList, Ref: "list", Hash: domain.HashOf([]byte("list")), Signer: "Dr W", Role: domain.PhysicianAdviser,
			SignedOn: a.SignedOn, Evidence: "e", RecordedBy: s.op, RecordedAt: cT0}
		if _, err := s.store.RecordSignoff(ctx, c, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		if has, _ := s.store.HasSignoff(ctx, domain.SignoffControlledList, c.Hash); has || len(s.events()) != 3 {
			t.Errorf("a sign-off or an event survived its failed entry: %v %v", has, s.events())
		}
	})
}

func TestAReleaseRestsOnTheSignoffItIsFoundWithInTheSameTransaction(t *testing.T) {
	eachContentStore(t, func(t *testing.T, s contentSide) {
		ctx := context.Background()
		h := domain.HashOf([]byte("form v8"))
		var entries int
		count := func(context.Context, db.DBTX) error { entries++; return nil }

		if _, err := s.store.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v8", h, s.op, cT0, count); !errors.Is(err, domain.ErrNotSignedOff) || entries != 0 {
			t.Fatalf("unsigned: %v, %d entries", err, entries)
		}
		so := s.signoff(t, domain.SignoffBaseForm, "base_form v8", "form v8", "Dr Wanjiru")
		// Another version is not signed, whatever the reference says.
		if _, err := s.store.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v8", domain.HashOf([]byte("form v8!")), s.op, cT0, count); !errors.Is(err, domain.ErrNotSignedOff) {
			t.Errorf("another version: %v", err)
		}
		if _, err := s.store.Release(ctx, ids.New(), domain.SignoffEmergencyNumbers, "numbers", h, s.op, cT0, count); !errors.Is(err, domain.ErrNotSignedOff) {
			t.Errorf("the same content under another kind: %v", err)
		}
		id := ids.New()
		rel, err := s.store.Release(ctx, id, domain.SignoffBaseForm, "base_form v8", h, s.op, cT0, count)
		if err != nil || rel.ID != id || rel.SignoffID != so.ID || rel.Hash != h || entries != 1 {
			t.Fatalf("release: %+v, %v, %d entries", rel, err, entries)
		}
		if _, err := s.store.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v8", h, s.op, cT0, count); !errors.Is(err, domain.ErrAlreadyReleased) || entries != 1 {
			t.Errorf("again: %v, %d entries", err, entries)
		}
		got, err := s.store.Releases(ctx, domain.SignoffBaseForm, 10)
		if err != nil || len(got) != 1 || got[0].ID != id || got[0].Ref != "base_form v8" || got[0].ReleasedBy != s.op {
			t.Errorf("list: %+v, %v", got, err)
		}
		if ev := s.events(); len(ev) != 2 || ev[1] != "content.released" {
			t.Errorf("events %v", ev)
		}

		// A failing entry leaves no release, so the version can still go.
		s.signoff(t, domain.SignoffBaseForm, "base_form v9", "form v9", "Dr Wanjiru")
		boom := errors.New("the trail is down")
		h9 := domain.HashOf([]byte("form v9"))
		if _, err := s.store.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v9", h9, s.op, cT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		if got, _ := s.store.Releases(ctx, domain.SignoffBaseForm, 10); len(got) != 1 {
			t.Errorf("%d releases after a failed one", len(got))
		}
		if _, err := s.store.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v9", h9, s.op, cT0, count); err != nil {
			t.Errorf("the retry: %v", err)
		}
		// Many operators pressing release at once: one wins.
		s.signoff(t, domain.SignoffBaseForm, "base_form v10", "form v10", "Dr Wanjiru")
		h10 := domain.HashOf([]byte("form v10"))
		var wg sync.WaitGroup
		results := make([]error, 6)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, results[i] = s.store.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v10", h10, s.op, cT0, slowEntry)
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range results {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, domain.ErrAlreadyReleased):
				t.Errorf("a racing release: %v", err)
			}
		}
		if won != 1 {
			t.Errorf("%d releases of one version won", won)
		}
	})
}

func TestACountryOpensOnASignoffForThatCountryAndEveryChangeIsKept(t *testing.T) {
	eachContentStore(t, func(t *testing.T, s contentSide) {
		ctx := context.Background()
		var entries int
		count := func(context.Context, db.DBTX) error { entries++; return nil }
		xa := s.signoff(t, domain.SignoffCountry, domain.CountryRef("XA"), "XA", "Ms Achieng")
		other := s.signoff(t, domain.SignoffReviewsClearance, domain.ReviewsRef, "reviews", "Ms Achieng")

		for name, id := range map[string]ids.ID{"unknown": ids.New(), "another kind's": other.ID, "another country's": xa.ID} {
			country := "XB"
			if name != "another country's" {
				country = "XA"
			}
			if _, _, err := s.store.SetCountry(ctx, country, true, id, s.op, cT0, count); !errors.Is(err, domain.ErrNotSignedOff) {
				t.Errorf("%s sign-off: %v", name, err)
			}
		}
		// A sign-off of another kind that carries the right reference is still not a country's sign-off.
		disguised := s.signoff(t, domain.SignoffBaseForm, domain.CountryRef("XB"), "disguised", "Dr Wanjiru")
		if _, _, err := s.store.SetCountry(ctx, "XB", true, disguised.ID, s.op, cT0, count); !errors.Is(err, domain.ErrNotSignedOff) {
			t.Errorf("a base form's sign-off: %v", err)
		}
		if got, _ := s.reader.OpenCountries(ctx); slices.Contains(got, "XA") || slices.Contains(got, "XB") || entries != 0 {
			t.Fatalf("open %v after refusals, %d entries", got, entries)
		}
		p, changed, err := s.store.SetCountry(ctx, "XA", true, xa.ID, s.op, cT0, count)
		if err != nil || !changed || !p.Allowed || p.Version != 1 || p.SignoffID != xa.ID || entries != 1 {
			t.Fatalf("open: %+v %v %v", p, changed, err)
		}
		if _, changed, err := s.store.SetCountry(ctx, "XA", true, xa.ID, s.op, cT0, count); err != nil || changed || entries != 1 {
			t.Errorf("again: %v %v, %d entries", changed, err, entries)
		}
		if got, _ := s.reader.OpenCountries(ctx); !slices.Contains(got, "XA") {
			t.Errorf("open %v", got)
		}
		if p, changed, err := s.store.SetCountry(ctx, "XA", false, ids.ID{}, s.op, cT0.Add(time.Hour), count); err != nil || !changed || p.Allowed || p.Version != 2 || !p.SignoffID.IsZero() {
			t.Errorf("close: %+v %v %v", p, changed, err)
		}
		if _, changed, err := s.store.SetCountry(ctx, "XC", false, ids.ID{}, s.op, cT0, count); err != nil || changed {
			t.Errorf("closing a country nobody opened: %v %v", changed, err)
		}
		if p, changed, err := s.store.SetCountry(ctx, "XA", true, xa.ID, s.op, cT0.Add(2*time.Hour), count); err != nil || !changed || p.Version != 3 {
			t.Errorf("reopen: %+v %v %v", p, changed, err)
		}
		list, err := s.store.Countries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var xaRow *domain.CountryPolicy
		for i := range list {
			if list[i].Country == "XA" {
				xaRow = &list[i]
			}
		}
		if xaRow == nil || !xaRow.Allowed || xaRow.Version != 3 || xaRow.SignoffID != xa.ID {
			t.Errorf("the list: %+v", list)
		}
		var types []string
		for _, e := range s.events() {
			if e == "country.enabled" || e == "country.disabled" {
				types = append(types, e)
			}
		}
		if !slices.Equal(types, []string{"country.enabled", "country.disabled", "country.enabled"}) {
			t.Errorf("events %v", types)
		}

		// A failing entry changes nothing.
		boom := errors.New("the trail is down")
		if _, _, err := s.store.SetCountry(ctx, "XA", false, ids.ID{}, s.op, cT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		if got, _ := s.reader.OpenCountries(ctx); !slices.Contains(got, "XA") {
			t.Errorf("the country closed without its entry: %v", got)
		}
		// Six operators opening one new country: one change, one history row.
		xd := s.signoff(t, domain.SignoffCountry, domain.CountryRef("XD"), "XD", "Ms Achieng")
		var wg sync.WaitGroup
		changes := make([]bool, 6)
		failures := make([]error, 6)
		for i := range changes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, changes[i], failures[i] = s.store.SetCountry(ctx, "XD", true, xd.ID, s.op, cT0, slowEntry)
			}()
		}
		wg.Wait()
		for _, err := range failures {
			if err != nil {
				t.Errorf("an operator who lost the race got an error, not \"already so\": %v", err)
			}
		}
		n := 0
		for _, c := range changes {
			if c {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d of six simultaneous openings changed the country", n)
		}
		if s.pg != nil {
			var rows int
			if err := s.pg.owner.QueryRow(ctx, `SELECT count(*) FROM tenancy.country_policy_history WHERE country = 'XD'`).Scan(&rows); err != nil || rows != 1 {
				t.Errorf("%d history rows, %v", rows, err)
			}
		}
	})
}

func TestSettingsKeepTheirVersionsAndOpeningReviewsRestsOnTheLawyersClearance(t *testing.T) {
	eachContentStore(t, func(t *testing.T, s contentSide) {
		ctx := context.Background()
		var entries int
		count := func(context.Context, db.DBTX) error { entries++; return nil }

		v, err := s.store.Setting(ctx, "invoice_due_days")
		if err != nil || v.Value != "7" || v.Set || v.Version != 0 {
			t.Fatalf("the default: %+v, %v", v, err)
		}
		if _, err := s.store.Setting(ctx, "nope"); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("an unknown key: %v", err)
		}
		if _, _, err := s.store.SetSetting(ctx, "real_data_allowed", "true", ids.ID{}, s.op, cT0, count); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("the gate: %v", err)
		}
		got, changed, err := s.store.SetSetting(ctx, "invoice_due_days", "14", ids.ID{}, s.op, cT0, count)
		if err != nil || !changed || got.Value != "14" || got.Version != 1 || !got.Set || entries != 1 {
			t.Fatalf("set: %+v %v %v", got, changed, err)
		}
		if _, changed, err := s.store.SetSetting(ctx, "invoice_due_days", "14", ids.ID{}, s.op, cT0, count); err != nil || changed || entries != 1 {
			t.Errorf("the same value: %v %v, %d entries", changed, err, entries)
		}
		if got, _, _ := s.store.SetSetting(ctx, "invoice_due_days", "21", ids.ID{}, s.op, cT0, count); got.Version != 2 {
			t.Errorf("the second change is version %d", got.Version)
		}
		if val, set, err := s.reader.PlatformSetting(ctx, "invoice_due_days"); err != nil || !set || val != "21" {
			t.Errorf("the API reads %q %v %v", val, set, err)
		}
		if _, set, _ := s.reader.PlatformSetting(ctx, "maintenance_banner"); set {
			t.Error("a setting nobody saved reads as saved")
		}
		all, err := s.store.Settings(ctx)
		if err != nil || len(all) != 3 {
			t.Fatalf("settings: %+v, %v", all, err)
		}
		for _, x := range all {
			if x.Key == domain.SettingRealDataAllowed {
				t.Error("the gate is listed with the settings")
			}
		}

		// Reviews open only on the clearance for reviews_allowed.
		country := s.signoff(t, domain.SignoffCountry, domain.CountryRef("XA"), "XA", "Ms Achieng")
		wrong := s.signoff(t, domain.SignoffReviewsClearance, "something_else", "x", "Ms Achieng")
		for name, id := range map[string]ids.ID{"none": {}, "unknown": ids.New(), "a country's": country.ID, "for something else": wrong.ID} {
			if _, _, err := s.store.SetSetting(ctx, "reviews_allowed", "true", id, s.op, cT0, count); !errors.Is(err, domain.ErrNotSignedOff) {
				t.Errorf("%s: %v", name, err)
			}
		}
		clearance := s.signoff(t, domain.SignoffReviewsClearance, domain.ReviewsRef, "reviews", "Ms Achieng")
		if got, changed, err := s.store.SetSetting(ctx, "reviews_allowed", "true", clearance.ID, s.op, cT0, count); err != nil || !changed || got.Value != "true" {
			t.Fatalf("open reviews: %+v %v %v", got, changed, err)
		}
		if got, changed, err := s.store.SetSetting(ctx, "reviews_allowed", "false", ids.ID{}, s.op, cT0, count); err != nil || !changed || got.Value != "false" || got.Version != 2 {
			t.Errorf("close reviews: %+v %v %v", got, changed, err)
		}
		if s.pg != nil {
			var evidence string
			if err := s.pg.owner.QueryRow(ctx, `SELECT evidence::text FROM tenancy.platform_setting_history WHERE key = 'reviews_allowed' AND version = 1`).Scan(&evidence); err != nil ||
				evidence != fmt.Sprintf(`{"signoff_id": "%s"}`, clearance.ID) {
				t.Errorf("the history's evidence: %q, %v", evidence, err)
			}
		}

		// A failing entry changes nothing.
		boom := errors.New("the trail is down")
		if _, _, err := s.store.SetSetting(ctx, "maintenance_banner", "Back soon", ids.ID{}, s.op, cT0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		if v, _ := s.store.Setting(ctx, "maintenance_banner"); v.Set {
			t.Errorf("the setting changed without its entry: %+v", v)
		}
		// Six operators saving one new value: one change, one version.
		var wg sync.WaitGroup
		results := make([]bool, 6)
		failures := make([]error, 6)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, results[i], failures[i] = s.store.SetSetting(ctx, "maintenance_banner", "Back at 6", ids.ID{}, s.op, cT0, slowEntry)
			}()
		}
		wg.Wait()
		for _, err := range failures {
			if err != nil {
				t.Errorf("an operator who lost the race got an error, not \"already so\": %v", err)
			}
		}
		n := 0
		for _, c := range results {
			if c {
				n++
			}
		}
		if v, _ := s.store.Setting(ctx, "maintenance_banner"); n != 1 || v.Version != 1 {
			t.Errorf("%d of six saves changed it, version %d", n, v.Version)
		}
	})
}

func TestTheDatabaseKeepsTheRegisterAppendOnlyAndTheClinicSideOutOfIt(t *testing.T) {
	e := newEnv(t)
	testkit.Exclusive(t, e.owner, "tenancy.content")
	op := e.operator(t)
	e.resetContent(t, op.ID)
	ctx := context.Background()
	w, err := outbox.NewWriter("tenancy", clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	c := &postgres.Content{Pool: e.console, Outbox: w}
	side := contentSide{store: c, op: op.ID}
	so := side.signoff(t, domain.SignoffCountry, domain.CountryRef("XA"), "XA", "Ms Achieng")
	form := side.signoff(t, domain.SignoffBaseForm, "base_form v8", "form v8", "Dr Wanjiru")
	if _, err := c.Release(ctx, ids.New(), domain.SignoffBaseForm, "base_form v8", form.Hash, op.ID, cT0, noEntry); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.SetCountry(ctx, "XA", true, so.ID, op.ID, cT0, noEntry); err != nil {
		t.Fatal(err)
	}

	// Nobody rewrites the register, the releases or a country's history: not the console that writes
	// them, not the owner of the tables.
	for _, table := range []string{"tenancy.signoff", "tenancy.content_release", "tenancy.country_policy_history"} {
		for who, run := range map[string]func(sql string) error{
			"console": func(sql string) error { _, err := e.console.Exec(ctx, sql); return err },
			"owner":   func(sql string) error { _, err := e.owner.Exec(ctx, sql); return err },
		} {
			for _, sql := range []string{`UPDATE ` + table + ` SET country_placeholder = 1`, `DELETE FROM ` + table, `TRUNCATE ` + table} {
				if sql[:6] == "UPDATE" {
					sql = `UPDATE ` + table + ` SET ` + map[string]string{"tenancy.signoff": "evidence = evidence", "tenancy.content_release": "content_ref = content_ref", "tenancy.country_policy_history": "version = version"}[table]
				}
				if err := run(sql); err == nil {
					t.Errorf("%s: %s was allowed", who, sql)
				}
			}
		}
	}
	// A country row is never deleted by the console either.
	if _, err := e.console.Exec(ctx, `DELETE FROM tenancy.country_policy`); err == nil {
		t.Error("the console deleted a country")
	}

	// The database refuses what the code already refuses.
	bad := map[string]string{
		"an allowed country with no sign-off": `INSERT INTO tenancy.country_policy (country, patients_allowed, version, changed_by, changed_at) VALUES ('XB', true, 1, '` + op.ID.String() + `', now())`,
		"a lower-case country":                `INSERT INTO tenancy.country_policy (country, patients_allowed, version, changed_by, changed_at) VALUES ('xb', false, 1, '` + op.ID.String() + `', now())`,
		"a sign-off of a made-up kind":        `INSERT INTO tenancy.signoff VALUES (gen_random_uuid(), 'MENU', 'x', decode(repeat('00', 32), 'hex'), 'n', 'LAWYER', now(), 'e', '` + op.ID.String() + `', now())`,
		"a sign-off with a short hash":        `INSERT INTO tenancy.signoff VALUES (gen_random_uuid(), 'BASE_FORM', 'x', decode('00', 'hex'), 'n', 'PHYSICIAN_ADVISER', now(), 'e', '` + op.ID.String() + `', now())`,
		"a sign-off by a janitor":             `INSERT INTO tenancy.signoff VALUES (gen_random_uuid(), 'BASE_FORM', 'x', decode(repeat('00', 32), 'hex'), 'n', 'JANITOR', now(), 'e', '` + op.ID.String() + `', now())`,
		"a release of a country":              `INSERT INTO tenancy.content_release VALUES (gen_random_uuid(), 'COUNTRY', 'x', decode(repeat('00', 32), 'hex'), '` + so.ID.String() + `', '` + op.ID.String() + `', now())`,
	}
	for name, sql := range bad {
		if _, err := e.console.Exec(ctx, sql); err == nil {
			t.Errorf("the database accepted %s", name)
		}
	}

	// The clinic side reads three columns of the register and a key and value of a setting, and writes nothing.
	app := func(sql string) error {
		tx, err := e.app.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		var n int
		return tx.QueryRow(ctx, sql).Scan(&n)
	}
	for name, sql := range map[string]string{
		"the kind and hash of a sign-off":     `SELECT count(*) FROM (SELECT kind, content_hash FROM tenancy.signoff) s`,
		"the kind and hash of a release":      `SELECT count(*) FROM (SELECT kind, content_hash FROM tenancy.content_release) s`,
		"a country and whether it is allowed": `SELECT count(*) FROM (SELECT country, patients_allowed FROM tenancy.country_policy) s`,
	} {
		if err := app(sql); err != nil {
			t.Errorf("the clinic side cannot read %s: %v", name, err)
		}
	}
	for name, sql := range map[string]string{
		"who signed":                      `SELECT count(signer_name) FROM tenancy.signoff`,
		"the evidence":                    `SELECT count(evidence) FROM tenancy.signoff`,
		"who recorded":                    `SELECT count(recorded_by) FROM tenancy.signoff`,
		"who released":                    `SELECT count(released_by) FROM tenancy.content_release`,
		"the sign-off a country rests on": `SELECT count(signoff_id) FROM tenancy.country_policy`,
		"a country's history":             `SELECT count(*) FROM tenancy.country_policy_history`,
		"inserting a sign-off":            `WITH x AS (INSERT INTO tenancy.signoff SELECT * FROM tenancy.signoff RETURNING 1) SELECT count(*) FROM x`,
		"opening a country":               `WITH x AS (UPDATE tenancy.country_policy SET patients_allowed = true RETURNING 1) SELECT count(*) FROM x`,
	} {
		if err := app(sql); err == nil {
			t.Errorf("the clinic side could read or write %s", name)
		}
	}
}
