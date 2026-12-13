package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

var contentNow = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

func fields(t *testing.T, err error) map[string]string {
	t.Helper()
	var v *domain.ValidationError
	if !errors.As(err, &v) {
		t.Fatalf("want a ValidationError, got %v", err)
	}
	out := map[string]string{}
	for _, f := range v.Fields {
		out[f.Field] = f.Reason
	}
	return out
}

func goodSignoff() domain.ContentSignoffInput {
	return domain.ContentSignoffInput{
		Kind: "BASE_FORM", ContentRef: "base_form v8", ContentHash: domain.HashOf([]byte("form v8")).String(),
		Signer: "Dr Wanjiru", Role: "PHYSICIAN_ADVISER", SignedOn: "2026-12-10", Evidence: "email of 10 December, saved as adviser-v8.pdf",
	}
}

func TestEveryKindHasItsSignersAndOnlyContentIsReleased(t *testing.T) {
	want := map[domain.SignoffKind]struct {
		signers    []domain.SignerRole
		releasable bool
	}{
		domain.SignoffBaseForm:            {[]domain.SignerRole{domain.PhysicianAdviser}, true},
		domain.SignoffEmergencyNumbers:    {[]domain.SignerRole{domain.PhysicianAdviser}, true},
		domain.SignoffReportTemplate:      {[]domain.SignerRole{domain.PhysicianAdviser}, true},
		domain.SignoffControlledList:      {[]domain.SignerRole{domain.PhysicianAdviser}, true},
		domain.SignoffSwahiliText:         {[]domain.SignerRole{domain.BilingualClinician}, true},
		domain.SignoffConsentText:         {[]domain.SignerRole{domain.Lawyer}, true},
		domain.SignoffMessageTemplates:    {[]domain.SignerRole{domain.PhysicianAdviser, domain.BilingualClinician}, true},
		domain.SignoffReviewReplyGuidance: {[]domain.SignerRole{domain.Lawyer, domain.PhysicianAdviser}, true},
		domain.SignoffCountry:             {[]domain.SignerRole{domain.Lawyer}, false},
		domain.SignoffReviewsClearance:    {[]domain.SignerRole{domain.Lawyer}, false},
	}
	if got := domain.SignoffKinds(); len(got) != len(want) {
		t.Fatalf("%d kinds, want %d", len(got), len(want))
	}
	for kind, w := range want {
		if !kind.Valid() || kind.Releasable() != w.releasable {
			t.Errorf("%s: valid %v releasable %v", kind, kind.Valid(), kind.Releasable())
		}
		if got := kind.Signers(); len(got) != len(w.signers) {
			t.Errorf("%s: signers %v, want %v", kind, got, w.signers)
		}
		for _, role := range []domain.SignerRole{domain.PhysicianAdviser, domain.Lawyer, domain.BilingualClinician} {
			expected := false
			for _, r := range w.signers {
				expected = expected || r == role
			}
			if kind.MaySign(role) != expected {
				t.Errorf("%s signed by %s: %v, want %v", kind, role, kind.MaySign(role), expected)
			}
		}
	}
	if domain.SignoffKind("MADE_UP").Valid() || domain.SignoffKind("MADE_UP").Releasable() || len(domain.SignoffKind("MADE_UP").Signers()) != 0 || domain.SignoffKind("MADE_UP").MaySign(domain.Lawyer) {
		t.Error("an unknown kind is accepted")
	}
	if domain.SignerRole("JANITOR").Valid() {
		t.Error("an unknown role is accepted")
	}
	if len(domain.ContentKinds()) != 8 {
		t.Errorf("%d content kinds", len(domain.ContentKinds()))
	}
}

func TestAHashIsOfExactlyThatContent(t *testing.T) {
	a, b := domain.HashOf([]byte("form v8")), domain.HashOf([]byte("form v8 "))
	if a == b {
		t.Fatal("two contents share a hash")
	}
	if a != domain.HashOf([]byte("form v8")) {
		t.Error("the same content has two hashes")
	}
	got, ok := domain.ParseContentHash(strings.ToUpper(a.String()))
	if !ok || got != a || len(a.String()) != 64 {
		t.Errorf("round trip: %v %v", got, ok)
	}
	for name, s := range map[string]string{"empty": "", "short": a.String()[:62], "long": a.String() + "00", "not hex": strings.Repeat("z", 64), "odd": a.String()[:63]} {
		if _, ok := domain.ParseContentHash(s); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, ok := domain.ContentHashOf(make([]byte, 31)); ok {
		t.Error("31 bytes accepted")
	}
	if h, ok := domain.ContentHashOf(a[:]); !ok || h != a {
		t.Error("32 bytes refused")
	}
}

func TestASignoffIsCheckedAllAtOnce(t *testing.T) {
	s, err := goodSignoff().Clean(contentNow)
	if err != nil || s.Kind != domain.SignoffBaseForm || s.Role != domain.PhysicianAdviser || s.SignedOn != time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("%+v, %v", s, err)
	}
	for name, tc := range map[string]struct {
		change func(*domain.ContentSignoffInput)
		field  string
	}{
		"no kind":           {func(i *domain.ContentSignoffInput) { i.Kind = "" }, "kind"},
		"another kind":      {func(i *domain.ContentSignoffInput) { i.Kind = "MENU" }, "kind"},
		"no reference":      {func(i *domain.ContentSignoffInput) { i.ContentRef = " " }, "content_ref"},
		"a long reference":  {func(i *domain.ContentSignoffInput) { i.ContentRef = strings.Repeat("x", 121) }, "content_ref"},
		"a bad hash":        {func(i *domain.ContentSignoffInput) { i.ContentHash = "abc" }, "content_hash"},
		"no signer":         {func(i *domain.ContentSignoffInput) { i.Signer = "" }, "signer"},
		"a control in name": {func(i *domain.ContentSignoffInput) { i.Signer = "Dr\nWanjiru" }, "signer"},
		"no role":           {func(i *domain.ContentSignoffInput) { i.Role = "" }, "role"},
		"the wrong role":    {func(i *domain.ContentSignoffInput) { i.Role = "LAWYER" }, "role"},
		"no evidence":       {func(i *domain.ContentSignoffInput) { i.Evidence = "" }, "evidence"},
		"a long evidence":   {func(i *domain.ContentSignoffInput) { i.Evidence = strings.Repeat("e", 301) }, "evidence"},
		"no date":           {func(i *domain.ContentSignoffInput) { i.SignedOn = "" }, "signed_on"},
		"a date in words":   {func(i *domain.ContentSignoffInput) { i.SignedOn = "10 December" }, "signed_on"},
		"a date to come":    {func(i *domain.ContentSignoffInput) { i.SignedOn = "2026-12-20" }, "signed_on"},
		"two days ahead":    {func(i *domain.ContentSignoffInput) { i.SignedOn = "2026-12-15" }, "signed_on"},
		"a date long gone":  {func(i *domain.ContentSignoffInput) { i.SignedOn = "2023-12-01" }, "signed_on"},
	} {
		in := goodSignoff()
		tc.change(&in)
		_, err := in.Clean(contentNow)
		if _, ok := fields(t, err)[tc.field]; !ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Everything wrong at once is everything reported.
	_, err = (domain.ContentSignoffInput{}).Clean(contentNow)
	if got := fields(t, err); len(got) != 7 {
		t.Errorf("an empty form reports %d fields: %v", len(got), got)
	}
	// A day of slack for a clock a little ahead; the edge of two years.
	in := goodSignoff()
	in.SignedOn = "2026-12-14"
	if _, err := in.Clean(contentNow); err != nil {
		t.Errorf("tomorrow: %v", err)
	}
	in.SignedOn = "2024-12-14"
	if _, err := in.Clean(contentNow); err != nil {
		t.Errorf("two years less a day: %v", err)
	}
}

func TestOnlyContentCanBeReleased(t *testing.T) {
	h := domain.HashOf([]byte("x")).String()
	kind, ref, hash, err := (domain.ReleaseInput{Kind: "BASE_FORM", ContentRef: " base_form v8 ", ContentHash: h}).Clean()
	if err != nil || kind != domain.SignoffBaseForm || ref != "base_form v8" || hash.String() != h {
		t.Fatalf("%v %q %v %v", kind, ref, hash, err)
	}
	for name, in := range map[string]domain.ReleaseInput{
		"a country":      {Kind: "COUNTRY", ContentRef: "country:KE", ContentHash: h},
		"the clearance":  {Kind: "REVIEWS_CLEARANCE", ContentRef: "reviews_allowed", ContentHash: h},
		"a made-up kind": {Kind: "MENU", ContentRef: "x", ContentHash: h},
		"no reference":   {Kind: "BASE_FORM", ContentHash: h},
		"a bad hash":     {Kind: "BASE_FORM", ContentRef: "x", ContentHash: "12"},
	} {
		if _, _, _, err := in.Clean(); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCountriesAreTwoLettersInUpperCase(t *testing.T) {
	for in, want := range map[string]string{"KE": "KE", " ke ": "KE", "Ug": "UG"} {
		if got, ok := domain.CleanCountry(in); !ok || got != want {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "K", "KEN", "K1", "1K", "K-", "K{", "K~", "ÄÖ"} {
		if _, ok := domain.CleanCountry(in); ok {
			t.Errorf("%q accepted", in)
		}
	}
	if domain.CountryRef("KE") != "country:KE" {
		t.Error(domain.CountryRef("KE"))
	}
}

func TestTheSettingsAreAClosedListWithDefaults(t *testing.T) {
	for key, def := range map[string]string{"real_data_allowed": "false", "reviews_allowed": "false", "invoice_due_days": "7", "maintenance_banner": ""} {
		got, ok := domain.SettingDefault(key)
		if !ok || got != def {
			t.Errorf("%s: %q %v", key, got, ok)
		}
	}
	if _, ok := domain.SettingDefault("anything_else"); ok {
		t.Error("an unknown key has a default")
	}
	if got := domain.SettingKeys(); len(got) != 4 || got[0] != domain.SettingRealDataAllowed {
		t.Errorf("%v", got)
	}
	// Only opening reviews needs a sign-off; closing it, and every other setting, need none.
	if kind, ok := domain.SettingNeedsSignoff("reviews_allowed", "true"); !ok || kind != domain.SignoffReviewsClearance {
		t.Errorf("opening reviews: %v %v", kind, ok)
	}
	for _, c := range [][2]string{{"reviews_allowed", "false"}, {"invoice_due_days", "9"}, {"maintenance_banner", "true"}} {
		if _, ok := domain.SettingNeedsSignoff(c[0], c[1]); ok {
			t.Errorf("%v needs a sign-off", c)
		}
	}
}

func TestEachSettingTakesOnlyItsOwnKindOfValue(t *testing.T) {
	long := strings.Repeat("n", domain.MaxMaintenanceBanner+1)
	for name, tc := range map[string]struct {
		key, value string
		ok         bool
		want       string
	}{
		"reviews on":          {"reviews_allowed", "true", true, "true"},
		"reviews off":         {"reviews_allowed", " false ", true, "false"},
		"reviews yes":         {"reviews_allowed", "yes", false, ""},
		"reviews empty":       {"reviews_allowed", "", false, ""},
		"due days":            {"invoice_due_days", "14", true, "14"},
		"due days lowest":     {"invoice_due_days", "1", true, "1"},
		"due days highest":    {"invoice_due_days", "60", true, "60"},
		"due days zero":       {"invoice_due_days", "0", false, ""},
		"due days too many":   {"invoice_due_days", "61", false, ""},
		"due days negative":   {"invoice_due_days", "-3", false, ""},
		"due days a fraction": {"invoice_due_days", "7.5", false, ""},
		"due days padded":     {"invoice_due_days", "007", false, ""},
		"due days in words":   {"invoice_due_days", "seven", false, ""},
		"a notice":            {"maintenance_banner", "  Back at 6 pm  ", true, "Back at 6 pm"},
		"no notice":           {"maintenance_banner", "", true, ""},
		"a long notice":       {"maintenance_banner", long, false, ""},
		"a notice with a tab": {"maintenance_banner", "a\tb", false, ""},
		"the gate":            {"real_data_allowed", "true", false, ""},
		"nothing":             {"anything_else", "x", false, ""},
	} {
		got, err := domain.CleanSetting(tc.key, tc.value)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	for in, want := range map[string]int{"7": 7, "1": 1, "60": 60, "0": 7, "61": 7, "": 7, "x": 7, "-1": 7} {
		if got := domain.DueDaysOf(in); got != want {
			t.Errorf("DueDaysOf(%q) = %d, want %d", in, got, want)
		}
	}
}
