package app_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func TestResolvingAnAddress(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	ctx := context.Background()

	for _, raw := range []string{"mercy-clinic", "Mercy-Clinic", "  MERCY-CLINIC "} {
		got, err := r.reg.ResolveSlug(ctx, raw)
		if err != nil || got.ID != id || got.Status != domain.PendingSetup || got.Kind != domain.Real {
			t.Errorf("ResolveSlug(%q) = %+v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "no-such-clinic", "me", "mercy/clinic", "mercy%00", strings.Repeat("a", 60)} {
		if _, err := r.reg.ResolveSlug(ctx, raw); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("ResolveSlug(%q) err = %v, want ErrNotFound", raw, err)
		}
	}

	r.store.SetStatus(id, domain.Deleted, "")
	if _, err := r.reg.ResolveSlug(ctx, "mercy-clinic"); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a deleted clinic resolves: %v", err)
	}
}

func TestABrokenRegistryIsNotReportedAsAnUnknownAddress(t *testing.T) {
	r := newRig(t)
	r.create(t, "mercy-clinic")
	r.store.Break("Resolve", fake.ErrDown)
	_, err := r.reg.ResolveSlug(context.Background(), "mercy-clinic")
	if err == nil || errors.Is(err, app.ErrNotFound) {
		t.Errorf("ResolveSlug err = %v: an outage must not look like a clinic that does not exist", err)
	}
	if _, err := r.reg.Entry(context.Background(), "mercy-clinic"); err == nil {
		t.Error("the entry page said something while the registry was down")
	}
}

func TestEntryPageStatesFollowTheStatusAndNeverSayWhy(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	ctx := context.Background()

	cases := []struct {
		status domain.Status
		reason domain.Reason
		state  domain.Entry
		shown  bool // the page names the clinic and gives its phone
	}{
		{domain.PendingSetup, "", domain.EntryNotOpenYet, true},
		{domain.Active, "", domain.EntryOpen, true},
		{domain.PastDue, "", domain.EntryOpen, true},
		{domain.Suspended, domain.Nonpayment, domain.EntryNotTakingNew, true},
		{domain.Suspended, domain.Closure, domain.EntryNotTakingNew, true},
		{domain.Suspended, domain.Cause, domain.EntryNotTakingNew, true},
		{domain.Archived, "", domain.EntryUnavailable, false},
		{domain.Deleted, "", domain.EntryUnavailable, false},
	}
	for _, c := range cases {
		r.store.SetStatus(id, c.status, c.reason)
		got, err := r.reg.Entry(ctx, "mercy-clinic")
		if err != nil || got.State != c.state {
			t.Errorf("%s/%s: %+v, %v; want %s", c.status, c.reason, got, err, c.state)
			continue
		}
		if c.shown != (got.Name == "Mercy Clinic" && got.Phone == "+254722000000") {
			t.Errorf("%s/%s: name %q phone %q, shown = %v", c.status, c.reason, got.Name, got.Phone, c.shown)
		}
	}

	// What a visitor sees at an address nobody has, at a deleted clinic and at an archived one is
	// the same page.
	unknown, err := r.reg.Entry(ctx, "no-such-clinic")
	if err != nil {
		t.Fatal(err)
	}
	invalid, _ := r.reg.Entry(ctx, "../../etc/passwd")
	r.store.SetStatus(id, domain.Archived, "")
	archived, _ := r.reg.Entry(ctx, "mercy-clinic")
	r.store.SetStatus(id, domain.Deleted, "")
	deleted, _ := r.reg.Entry(ctx, "mercy-clinic")
	if unknown != (app.EntryPage{State: domain.EntryUnavailable}) || invalid != unknown || archived != unknown || deleted != unknown {
		t.Errorf("unknown %+v, invalid %+v, archived %+v, deleted %+v", unknown, invalid, archived, deleted)
	}
}

func TestADemoClinicIsMarkedAndAClinicWithoutAPhoneHasNone(t *testing.T) {
	r := newRig(t)
	in := form("demo-clinic")
	in.Kind, in.PublicPhone = domain.Demo, ""
	if res, err := r.prov.CreateClinic(r.operator(), in); err != nil || !res.Done {
		t.Fatalf("%+v %v", res, err)
	}
	got, err := r.reg.Entry(context.Background(), "demo-clinic")
	if err != nil || !got.Demo || got.Phone != "" || got.Name != "Mercy Clinic" {
		t.Errorf("%+v %v", got, err)
	}
	real, _ := r.reg.Entry(context.Background(), "no-such-clinic")
	if real.Demo {
		t.Error("an unavailable page is marked demo")
	}
}

func TestModeAccessProfileAndLink(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	ctx := context.Background()

	p, err := r.reg.Profile(ctx, id)
	if err != nil || p.Slug != "mercy-clinic" || p.LegalName != "Mercy Medical Services Ltd" || p.Country != "KE" ||
		p.Timezone != "Africa/Nairobi" || p.PublicPhone != "+254722000000" || p.Kind != domain.Real {
		t.Errorf("profile = %+v, %v", p, err)
	}
	link, err := r.reg.EntryLink(ctx, id)
	if err != nil || link != "https://afyapoa.example/c/mercy-clinic" {
		t.Errorf("link = %q, %v", link, err)
	}

	cases := []struct {
		status domain.Status
		reason domain.Reason
		mode   domain.Mode
		access domain.Access
	}{
		{domain.PendingSetup, "", domain.Normal, domain.Access{}},
		{domain.Active, "", domain.Normal, domain.Access{SignIn: true, StartConsult: true}},
		{domain.PastDue, "", domain.Normal, domain.Access{SignIn: true, StartConsult: true}},
		{domain.Suspended, domain.Nonpayment, domain.WindDown, domain.Access{SignIn: true}},
		{domain.Suspended, domain.Cause, domain.ReadOnly, domain.Access{SignIn: true}},
		{domain.Archived, "", domain.Sealed, domain.Access{}},
	}
	for _, c := range cases {
		r.store.SetStatus(id, c.status, c.reason)
		if m, err := r.reg.Mode(ctx, id); err != nil || m != c.mode {
			t.Errorf("Mode(%s/%s) = %q, %v; want %q", c.status, c.reason, m, err, c.mode)
		}
		if a, err := r.reg.Access(ctx, id); err != nil || a != c.access {
			t.Errorf("Access(%s/%s) = %+v, %v; want %+v", c.status, c.reason, a, err, c.access)
		}
		wantBanner := map[domain.Mode]domain.Banner{domain.WindDown: domain.BannerWindDown, domain.ReadOnly: domain.BannerReadOnly, domain.Sealed: domain.BannerSealed}[c.mode]
		if c.status == domain.PastDue {
			wantBanner = domain.BannerPastDue
		}
		if b, err := r.reg.Banner(ctx, id); err != nil || b != wantBanner {
			t.Errorf("Banner(%s/%s) = %q, %v; want %q", c.status, c.reason, b, err, wantBanner)
		}
	}

	r.store.SetStatus(id, domain.Deleted, "")
	unknown := ids.New()
	for name, f := range map[string]func(ids.ID) error{
		"Profile":   func(i ids.ID) error { _, err := r.reg.Profile(ctx, i); return err },
		"Mode":      func(i ids.ID) error { _, err := r.reg.Mode(ctx, i); return err },
		"Access":    func(i ids.ID) error { _, err := r.reg.Access(ctx, i); return err },
		"Banner":    func(i ids.ID) error { _, err := r.reg.Banner(ctx, i); return err },
		"EntryLink": func(i ids.ID) error { _, err := r.reg.EntryLink(ctx, i); return err },
	} {
		if err := f(id); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("%s of a deleted clinic: %v", name, err)
		}
		if err := f(unknown); !errors.Is(err, app.ErrNotFound) {
			t.Errorf("%s of an unknown clinic: %v", name, err)
		}
	}
}

func TestTheBaseAddressMustBeAWholeSecureAddress(t *testing.T) {
	good := []string{"https://afyapoa.co.ke", "http://localhost:8080", "http://127.0.0.1:3000"}
	bad := []string{"", "afyapoa.co.ke", "http://afyapoa.co.ke", "https://afyapoa.co.ke/", "https://afyapoa.co.ke/c", "https://", "https://user@afyapoa.co.ke", "https://afyapoa.co.ke?x=1", "ftp://afyapoa.co.ke"}
	for _, u := range good {
		if _, err := app.NewRegistry(&app.Registry{Reader: fake.NewStore(nil), Vault: fake.NewVault(), BaseURL: u}); err != nil {
			t.Errorf("%q refused: %v", u, err)
		}
	}
	for _, u := range bad {
		if _, err := app.NewRegistry(&app.Registry{Reader: fake.NewStore(nil), Vault: fake.NewVault(), BaseURL: u}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	if _, err := app.NewRegistry(&app.Registry{Vault: fake.NewVault(), BaseURL: "https://x.example"}); err == nil {
		t.Error("a registry without a reader was accepted")
	}
}

func TestKeysAreReadOnceAndKeptBriefly(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	ctx := context.Background()

	first, err := r.reg.CurrentKey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := r.reg.CurrentKey(ctx, id)
	if string(first.Material) != string(again.Material) || r.vault.Gets() != 1 {
		t.Errorf("the key was fetched %d times within its time", r.vault.Gets())
	}
	// The caller may scribble on what it was given without changing what is kept.
	for i := range first.Material {
		first.Material[i] = 0
	}
	third, _ := r.reg.CurrentKey(ctx, id)
	if string(third.Material) != string(again.Material) {
		t.Error("a caller changed the cached key")
	}

	r.clock.Advance(9 * time.Minute)
	r.reg.CurrentKey(ctx, id)
	if r.vault.Gets() != 1 {
		t.Errorf("fetched again after 9 minutes: %d", r.vault.Gets())
	}
	r.clock.Advance(2 * time.Minute)
	r.reg.CurrentKey(ctx, id)
	if r.vault.Gets() != 2 {
		t.Errorf("not fetched again after the time was up: %d", r.vault.Gets())
	}
}

func TestADestroyedKeyStopsWorkingEvenWhileItIsInMemory(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	ctx := context.Background()
	if _, err := r.reg.CurrentKey(ctx, id); err != nil {
		t.Fatal(err)
	}
	r.store.SetKeyStatus(id, 1, "DESTROYED")
	if _, err := r.reg.KeyVersion(ctx, id, 1); !errors.Is(err, app.ErrNoKey) {
		t.Errorf("KeyVersion of a destroyed key: %v", err)
	}
	if _, err := r.reg.CurrentKey(ctx, id); !errors.Is(err, app.ErrNoKey) {
		t.Errorf("CurrentKey with no active key: %v", err)
	}
}

func TestARotatedKeyStillOpensOldDataAndANewOneSeals(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	ctx := context.Background()
	r.vault.Create(ctx, id, 2)
	r.store.SetKeyStatus(id, 1, "ROTATED")
	r.store.AddKey(id, 2, "ACTIVE")

	cur, err := r.reg.CurrentKey(ctx, id)
	if err != nil || cur.Version != 2 {
		t.Fatalf("current = %v, %v", cur, err)
	}
	old, err := r.reg.KeyVersion(ctx, id, 1)
	if err != nil || old.Version != 1 || string(old.Material) == string(cur.Material) {
		t.Errorf("old = %v, %v", old, err)
	}
	if _, err := r.reg.KeyVersion(ctx, id, 3); !errors.Is(err, app.ErrNoKey) {
		t.Errorf("a version that never existed: %v", err)
	}
}

func TestAClinicWithoutKeysAndAnOtherClinicsKeyAreRefused(t *testing.T) {
	r := newRig(t)
	a := r.create(t, "clinic-a")
	if _, err := r.reg.CurrentKey(context.Background(), ids.New()); !errors.Is(err, app.ErrNoKey) {
		t.Errorf("an unknown clinic: %v", err)
	}
	// The registry lists a version the vault does not hold: that is an outage, not a missing key.
	r.store.AddKey(a, 7, "ROTATED")
	_, err := r.reg.KeyVersion(context.Background(), a, 7)
	if err == nil || errors.Is(err, app.ErrNoKey) {
		t.Errorf("a key missing from the secrets store was reported as no key: %v", err)
	}
	r.vault.Fail(fake.ErrDown)
	r.clock.Advance(time.Hour)
	if _, err := r.reg.CurrentKey(context.Background(), a); err == nil {
		t.Error("the secrets store was down and a key was returned")
	}
}

func TestAKeyOfTheWrongSizeIsRefused(t *testing.T) {
	r := newRig(t)
	id := r.create(t, "mercy-clinic")
	short := shortVault{Vault: r.vault}
	reg, err := app.NewRegistry(&app.Registry{Reader: r.store, Vault: short, Clock: r.clock, BaseURL: "https://afyapoa.example"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CurrentKey(context.Background(), id); err == nil {
		t.Error("a 16-byte key was accepted")
	}
}

type shortVault struct{ *fake.Vault }

func (s shortVault) Get(ctx context.Context, c ids.ID, v int) ([]byte, error) {
	k, err := s.Vault.Get(ctx, c, v)
	return k[:16], err
}

func TestAKeyNeverPrintsItsMaterial(t *testing.T) {
	k := app.Key{Version: 3, Material: []byte("0123456789abcdef0123456789abcdef")}
	for _, out := range []string{fmt.Sprint(k), fmt.Sprintf("%v", k), fmt.Sprintf("%+v", k), fmt.Sprintf("%#v", k), fmt.Sprintf("%s", k)} {
		if strings.Contains(out, "0123456789") || strings.Contains(out, "48 49 50") {
			t.Errorf("a key printed its material: %q", out)
		}
	}
}
