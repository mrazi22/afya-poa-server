package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func TestOnlyARequiredCheckThatIsNotAPassBlocks(t *testing.T) {
	for _, tc := range []struct {
		required bool
		status   domain.CheckStatus
		blocks   bool
	}{
		{true, domain.CheckPass, false},
		{true, domain.CheckFail, true},
		{true, domain.CheckUnknown, true},
		{true, "SOMETHING_ELSE", true}, // an answer nobody knows is not a pass
		{true, "", true},
		{false, domain.CheckFail, false},
		{false, domain.CheckUnknown, false},
	} {
		if got := (domain.Check{Required: tc.required, Status: tc.status}).Blocks(); got != tc.blocks {
			t.Errorf("required %v, %q: blocks %v, want %v", tc.required, tc.status, got, tc.blocks)
		}
	}
}

func TestACheckIsMadeFitToShowAndCannotSpeakForAnotherModule(t *testing.T) {
	long := strings.Repeat("é", 500)
	got := domain.CleanCheck("identity", domain.Check{
		Module: "payments", Key: "owner_joined", Title: "  Owner\x00 joined\n", Detail: long, FixLink: "/admin/setup/owner", Required: true, Status: domain.CheckPass,
	})
	if got.Module != "identity" {
		t.Errorf("module %q: a module spoke for another", got.Module)
	}
	if got.Title != "Owner joined" || len([]rune(got.Detail)) != 300 || got.FixLink != "/admin/setup/owner" || got.Status != domain.CheckPass || !got.Required {
		t.Errorf("got %+v", got)
	}

	for name, in := range map[string]domain.Check{
		"a status nobody knows": {Key: "ok_key", Status: "MAYBE", Required: true},
		"no status":             {Key: "ok_key", Required: true},
		"a key with a capital":  {Key: "Owner", Status: domain.CheckPass, Required: true},
		"a key with a space":    {Key: "owner joined", Status: domain.CheckPass, Required: true},
		"no key":                {Status: domain.CheckPass, Required: true},
	} {
		got := domain.CleanCheck("identity", in)
		if got.Status != domain.CheckUnknown || !got.Required || !got.Blocks() {
			t.Errorf("%s: %+v, want UNKNOWN, still required and blocking", name, got)
		}
	}
	if got := domain.CleanCheck("identity", domain.Check{Key: "k_1", Status: domain.CheckPass}); got.Title != "k_1" {
		t.Errorf("a check with no title is shown by its key, got %q", got.Title)
	}
	// A link must stay inside the platform: another site, a scheme or a protocol-relative address is dropped.
	for _, link := range []string{"https://evil.example/", "//evil.example", `/\evil.example`, "javascript:alert(1)", "admin/setup", "/a b"} {
		if got := domain.CleanCheck("m", domain.Check{Key: "k_1", Status: domain.CheckPass, FixLink: link}); got.FixLink != "" {
			t.Errorf("link %q was kept as %q", link, got.FixLink)
		}
	}
}

func TestTheLegalManualItemsDoNotApplyToADemoClinicButThePhoneDoes(t *testing.T) {
	if len(domain.ManualItems) != 7 {
		t.Fatalf("%d manual items, want the 6 of TC4 and the public phone of UX-P2-13", len(domain.ManualItems))
	}
	seen := map[string]bool{}
	for _, m := range domain.ManualItems {
		if seen[m.Key] || m.Title == "" {
			t.Errorf("item %+v is repeated or has no title", m)
		}
		seen[m.Key] = true
		if !m.Applies(domain.Real) {
			t.Errorf("%s does not apply to a real clinic", m.Key)
		}
		wantDemo := m.Key == "public_phone"
		if m.Applies(domain.Demo) != wantDemo {
			t.Errorf("%s applies to a demo clinic: %v, want %v", m.Key, m.Applies(domain.Demo), wantDemo)
		}
		if got, ok := domain.ManualItemByKey(m.Key); !ok || got != m {
			t.Errorf("ManualItemByKey(%q) = %+v, %v", m.Key, got, ok)
		}
	}
	if _, ok := domain.ManualItemByKey("something_else"); ok {
		t.Error("an item nobody defined was found")
	}
}

func TestAManualRecordNeedsItsNoteAndItsEvidenceAndSaysEverythingWrong(t *testing.T) {
	got, err := domain.ManualInput{Done: true, Note: "  Signed on 3 Dec ", Evidence: " Agreement no. PA-2026-004 "}.Clean()
	if err != nil || got.Note != "Signed on 3 Dec" || got.Evidence != "Agreement no. PA-2026-004" || !got.Done {
		t.Fatalf("Clean = %+v, %v", got, err)
	}
	// Taken back: the note says why, evidence is optional.
	if got, err := (domain.ManualInput{Done: false, Note: "The agreement was for another entity"}).Clean(); err != nil || got.Done || got.Evidence != "" {
		t.Errorf("a record taken back: %+v, %v", got, err)
	}
	for name, tc := range map[string]struct {
		in     domain.ManualInput
		fields []string
	}{
		"done with nothing":          {domain.ManualInput{Done: true}, []string{"note", "evidence"}},
		"done with no evidence":      {domain.ManualInput{Done: true, Note: "ok"}, []string{"evidence"}},
		"taken back with no why":     {domain.ManualInput{Done: false}, []string{"note"}},
		"a note with a control char": {domain.ManualInput{Done: true, Note: "a\x00b", Evidence: "x"}, []string{"note"}},
		"a note too long":            {domain.ManualInput{Done: true, Note: strings.Repeat("a", 501), Evidence: "x"}, []string{"note"}},
		"evidence too long":          {domain.ManualInput{Done: true, Note: "n", Evidence: strings.Repeat("a", 301)}, []string{"evidence"}},
	} {
		_, err := tc.in.Clean()
		var v *domain.ValidationError
		if !errors.Is(err, domain.ErrInvalid) || !errors.As(err, &v) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var fields []string
		for _, f := range v.Fields {
			fields = append(fields, f.Field)
		}
		if strings.Join(fields, ",") != strings.Join(tc.fields, ",") {
			t.Errorf("%s: problems with %v, want %v", name, fields, tc.fields)
		}
	}
}

func TestASignoffNeedsAPersonAReferenceAndARealRecentDate(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	problems := func(in domain.SignoffInput) (domain.Signoff, []string) {
		var fields []string
		s := in.Clean("hosting_signoff", now, func(field, _ string) { fields = append(fields, field) })
		return s, fields
	}
	good := domain.SignoffInput{Signer: " Wanjiru Kamau ", Role: "Advocate", Reference: "Opinion letter 2026-11-30", SignedOn: "2026-12-01"}
	s, bad := problems(good)
	if len(bad) != 0 || s.Signer != "Wanjiru Kamau" || s.SignedOn != time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) {
		t.Fatalf("a good sign-off: %+v, %v", s, bad)
	}
	for name, tc := range map[string]struct {
		mod  func(*domain.SignoffInput)
		want string
	}{
		"no signer":         {func(in *domain.SignoffInput) { in.Signer = "" }, "hosting_signoff.signer"},
		"no role":           {func(in *domain.SignoffInput) { in.Role = " " }, "hosting_signoff.role"},
		"no reference":      {func(in *domain.SignoffInput) { in.Reference = "" }, "hosting_signoff.reference"},
		"not a date":        {func(in *domain.SignoffInput) { in.SignedOn = "1 December" }, "hosting_signoff.signed_on"},
		"no date":           {func(in *domain.SignoffInput) { in.SignedOn = "" }, "hosting_signoff.signed_on"},
		"a date to come":    {func(in *domain.SignoffInput) { in.SignedOn = "2026-12-20" }, "hosting_signoff.signed_on"},
		"a date long since": {func(in *domain.SignoffInput) { in.SignedOn = "2023-12-01" }, "hosting_signoff.signed_on"},
	} {
		in := good
		tc.mod(&in)
		if _, bad := problems(in); len(bad) != 1 || bad[0] != tc.want {
			t.Errorf("%s: problems %v, want only %s", name, bad, tc.want)
		}
	}
	// Today, and tomorrow for a clock a little ahead, are fine.
	for _, d := range []string{"2026-12-12", "2026-12-13"} {
		in := good
		in.SignedOn = d
		if _, bad := problems(in); len(bad) != 0 {
			t.Errorf("%s was refused: %v", d, bad)
		}
	}
}

func TestTheOpeningPhraseCountsTheClinicsItAffects(t *testing.T) {
	for n, want := range map[int]string{0: "open real data for 0 clinics", 1: "open real data for 1 clinic", 2: "open real data for 2 clinics", 11: "open real data for 11 clinics"} {
		if got := domain.OpenPhrase(n); got != want {
			t.Errorf("OpenPhrase(%d) = %q, want %q", n, got, want)
		}
	}
}
