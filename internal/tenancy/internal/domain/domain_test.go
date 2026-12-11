package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func TestSlugs(t *testing.T) {
	good := []string{"mercy", "mercy-clinic", "a1b", "123", "x" + strings.Repeat("y", 40)}
	bad := []string{"", "ab", "Mercy", "mercy clinic", "-mercy", "mercy_clinic", "mercy.clinic", "méry", "x" + strings.Repeat("y", 41), "a/b", "../x", "mercy\n"}
	for _, s := range good {
		if got, err := domain.ParseSlug(s); err != nil || string(got) != s {
			t.Errorf("ParseSlug(%q) = %q, %v; want it accepted", s, got, err)
		}
	}
	for _, s := range bad {
		if _, err := domain.ParseSlug(s); !errors.Is(err, domain.ErrSlugInvalid) {
			t.Errorf("ParseSlug(%q) err = %v, want ErrSlugInvalid", s, err)
		}
	}
	// 41 characters is the longest: the design's 3 to 41.
	if _, err := domain.ParseSlug(strings.Repeat("a", 41)); err != nil {
		t.Errorf("a 41-character slug was refused: %v", err)
	}
}

func TestARequestedSlugIgnoresCaseAndSpacesButNothingElse(t *testing.T) {
	for in, want := range map[string]string{"Mercy": "mercy", " mercy-clinic ": "mercy-clinic", "MERCY-CLINIC": "mercy-clinic"} {
		if got, ok := domain.ParseRequestedSlug(in); !ok || string(got) != want {
			t.Errorf("ParseRequestedSlug(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "me", "mercy/../x", "mercy%00", "mercy clinic", strings.Repeat("a", 42)} {
		if got, ok := domain.ParseRequestedSlug(in); ok {
			t.Errorf("ParseRequestedSlug(%q) = %q, want it refused", in, got)
		}
	}
}

func TestModeFollowsStatusAndReason(t *testing.T) {
	cases := []struct {
		status domain.Status
		reason domain.Reason
		want   domain.Mode
	}{
		{domain.PendingSetup, "", domain.Normal},
		{domain.Active, "", domain.Normal},
		{domain.PastDue, "", domain.Normal},
		{domain.Suspended, domain.Nonpayment, domain.WindDown},
		{domain.Suspended, domain.Closure, domain.WindDown},
		{domain.Suspended, domain.Cause, domain.ReadOnly},
		{domain.Suspended, domain.Incident, domain.ReadOnly},
		// Fail closed: a suspension with no reason, or one nobody knows, is the strict mode.
		{domain.Suspended, "", domain.ReadOnly},
		{domain.Suspended, "WHIM", domain.ReadOnly},
		{domain.Archived, "", domain.Sealed},
		{"SOMETHING_NEW", "", domain.Sealed},
	}
	for _, c := range cases {
		got, err := domain.ModeOf(c.status, c.reason)
		if err != nil || got != c.want {
			t.Errorf("ModeOf(%s, %q) = %q, %v; want %q", c.status, c.reason, got, err, c.want)
		}
	}
	if _, err := domain.ModeOf(domain.Deleted, ""); !errors.Is(err, domain.ErrNoMode) {
		t.Errorf("a deleted clinic has a mode: %v", err)
	}
}

func TestEntryAndAccessFollowDesignTable43(t *testing.T) {
	cases := []struct {
		status domain.Status
		entry  domain.Entry
		access domain.Access
	}{
		{domain.PendingSetup, domain.EntryNotOpenYet, domain.Access{}},
		{domain.Active, domain.EntryOpen, domain.Access{SignIn: true, StartConsult: true}},
		// Past due looks exactly like active to a patient: the closed states never mention payment.
		{domain.PastDue, domain.EntryOpen, domain.Access{SignIn: true, StartConsult: true}},
		{domain.Suspended, domain.EntryNotTakingNew, domain.Access{SignIn: true}},
		{domain.Archived, domain.EntryUnavailable, domain.Access{}},
		{domain.Deleted, domain.EntryUnavailable, domain.Access{}},
		{"SOMETHING_NEW", domain.EntryUnavailable, domain.Access{}},
	}
	for _, c := range cases {
		if got := domain.EntryOf(c.status); got != c.entry {
			t.Errorf("EntryOf(%s) = %s, want %s", c.status, got, c.entry)
		}
		if got := domain.AccessOf(c.status); got != c.access {
			t.Errorf("AccessOf(%s) = %+v, want %+v", c.status, got, c.access)
		}
	}
}

func TestPublicPhones(t *testing.T) {
	ok := map[string]string{
		"0722 000 000":       "+254722000000",
		"0722-000-000":       "+254722000000",
		"020 123 4567":       "+254201234567",
		"+254 722 000 000":   "+254722000000",
		"254722000000":       "+254722000000",
		"00254722000000":     "+254722000000",
		"(+254) 722.000.000": "+254722000000",
		"+44 20 7946 0958":   "+442079460958",
		"  +254722000000  ":  "+254722000000",
	}
	for in, want := range ok {
		if got, err := domain.NormalizePhone(in, "KE"); err != nil || got != want {
			t.Errorf("NormalizePhone(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"", "call us", "0722", "07220000000", "+0722000000", "+2547220000", "+25472200000000", "072 200 000a", "+254722000000 ext 5", "+1234567890123456"}
	for _, in := range bad {
		if got, err := domain.NormalizePhone(in, "KE"); err == nil {
			t.Errorf("NormalizePhone(%q) = %q, want it refused", in, got)
		}
	}
	// A national number means nothing outside Kenya.
	if got, err := domain.NormalizePhone("0722000000", "UG"); err == nil {
		t.Errorf("a national Kenyan number was accepted for UG: %q", got)
	}
}

func valid() domain.NewClinic {
	return domain.NewClinic{
		ID: ids.New(), Slug: "mercy-clinic", Kind: domain.Real,
		LegalName: "Mercy Medical Services Ltd", DisplayName: "Mercy Clinic",
		OwnerEmail: "Owner@Mercy.example", PublicPhone: "0722 000 000",
	}
}

func TestANewClinicIsPendingWithDefaults(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.FixedZone("EAT", 3*3600))
	in := valid()
	c, err := in.New(now)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != domain.PendingSetup || c.Reason != "" {
		t.Errorf("status = %s %q, want PENDING_SETUP", c.Status, c.Reason)
	}
	if c.Country != "KE" || c.Timezone != "Africa/Nairobi" {
		t.Errorf("defaults = %s %s", c.Country, c.Timezone)
	}
	if c.PublicPhone != "+254722000000" || c.OwnerEmail != "owner@mercy.example" {
		t.Errorf("phone %q, owner %q: not normalised", c.PublicPhone, c.OwnerEmail)
	}
	if !c.CreatedAt.Equal(now) || c.CreatedAt.Location() != time.UTC {
		t.Errorf("created at %v", c.CreatedAt)
	}
}

func TestEveryProblemWithAFormIsReportedAtOnce(t *testing.T) {
	_, err := domain.NewClinic{
		Slug: "No", Kind: "MAYBE", LegalName: "  ", DisplayName: strings.Repeat("x", 101),
		Country: "Kenya", Timezone: "Mars/Olympus", PublicPhone: "call us", ContactEmail: "not an email",
		Address: "line one\nline two",
	}.New(time.Now())
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	var v *domain.ValidationError
	if !errors.As(err, &v) {
		t.Fatalf("not a ValidationError: %T", err)
	}
	got := map[string]bool{}
	for _, f := range v.Fields {
		got[f.Field] = true
	}
	for _, field := range []string{"id", "slug", "kind", "legal_name", "display_name", "country", "timezone", "public_phone", "contact_email", "owner_email", "address"} {
		if !got[field] {
			t.Errorf("no problem reported for %s; reported %v", field, v.Fields)
		}
	}
}

func TestFormFieldsAreTrimmedAndNamedEmailsMustBeBareAddresses(t *testing.T) {
	in := valid()
	in.LegalName, in.DisplayName = "  Mercy Medical  ", "\tMercy Clinic "
	c, err := in.New(time.Now())
	if err != nil || c.LegalName != "Mercy Medical" || c.DisplayName != "Mercy Clinic" {
		t.Fatalf("got %q %q, %v", c.LegalName, c.DisplayName, err)
	}
	for _, e := range []string{"Owner <owner@mercy.example>", "a@b.c, d@e.f", "owner@mercy.example;x", "owner mercy.example", "@mercy.example", strings.Repeat("a", 250) + "@b.co"} {
		in := valid()
		in.OwnerEmail = e
		if _, err := in.New(time.Now()); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("owner email %q accepted", e)
		}
	}
	in = valid()
	in.OwnerEmail = ""
	if _, err := in.New(time.Now()); !errors.Is(err, domain.ErrInvalid) {
		t.Error("a clinic without an owner email was accepted")
	}
}

func TestTheTimeZoneMustBeANamedZone(t *testing.T) {
	for _, tz := range []string{"Local", "UTC+3", "nairobi", "../etc"} {
		in := valid()
		in.Timezone = tz
		if _, err := in.New(time.Now()); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("timezone %q accepted", tz)
		}
	}
	for _, tz := range []string{"Africa/Nairobi", "UTC", "Europe/London"} {
		in := valid()
		in.Timezone = tz
		if _, err := in.New(time.Now()); err != nil {
			t.Errorf("timezone %q refused: %v", tz, err)
		}
	}
}

func TestShortErrorKeepsWholeCharacters(t *testing.T) {
	long := strings.Repeat("é", 400) // 800 bytes
	got := domain.ShortError(long)
	if len(got) > domain.MaxStepError || !strings.HasPrefix(long, got) {
		t.Fatalf("len %d, prefix %v", len(got), strings.HasPrefix(long, got))
	}
	if strings.ToValidUTF8(got, "?") != got {
		t.Error("the cut fell inside a character")
	}
	if domain.ShortError("short") != "short" {
		t.Error("a short error was changed")
	}
	if got := domain.ShortError("a\x00b\xffc"); got != "ab?c" {
		t.Errorf("a NUL or invalid byte reached the database: %q", got)
	}
}

func TestAClinicIsProvisionedOnlyWhenEveryKnownStepIsDone(t *testing.T) {
	all := func(status domain.StepStatus) []domain.StepState {
		var out []domain.StepState
		for _, s := range domain.Steps {
			out = append(out, domain.StepState{Step: s, Status: status})
		}
		return out
	}
	if !domain.Provisioned(all(domain.StepDone)) {
		t.Error("all done is not provisioned")
	}
	for _, status := range []domain.StepStatus{domain.StepPending, domain.StepFailed} {
		if domain.Provisioned(all(status)) {
			t.Errorf("all %s counts as provisioned", status)
		}
	}
	missing := all(domain.StepDone)[1:]
	if domain.Provisioned(missing) {
		t.Error("a clinic with no row for a known step counts as provisioned")
	}
	if domain.Provisioned(nil) {
		t.Error("a clinic with no steps counts as provisioned")
	}
}

func TestAConsoleSessionIsUsableOnlyWhileLiveInsideBothLimitsAndNotRevoked(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	live := domain.ConsoleSession{LastSeenAt: t0, ExpiresAt: t0.Add(domain.ConsoleAbsoluteLimit)}
	for name, tc := range map[string]struct {
		s    domain.ConsoleSession
		now  time.Time
		want bool
	}{
		"just made":                 {live, t0, true},
		"idle for almost the limit": {live, t0.Add(domain.ConsoleIdleLimit - time.Second), true},
		"idle for the limit":        {live, t0.Add(domain.ConsoleIdleLimit), false},
		"seen recently but past the absolute limit": {
			domain.ConsoleSession{LastSeenAt: t0.Add(domain.ConsoleAbsoluteLimit - time.Minute), ExpiresAt: t0.Add(domain.ConsoleAbsoluteLimit)},
			t0.Add(domain.ConsoleAbsoluteLimit), false,
		},
		"revoked": {domain.ConsoleSession{LastSeenAt: t0, ExpiresAt: live.ExpiresAt, RevokedAt: t0}, t0, false},
	} {
		if got := tc.s.Usable(tc.now); got != tc.want {
			t.Errorf("%s: Usable = %v, want %v", name, got, tc.want)
		}
	}
}

func TestASecondFactorIsFreshForFifteenMinutesAndNotFromTheFuture(t *testing.T) {
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		authTime time.Time
		want     bool
	}{
		"now":                       {now, true},
		"a minute short of fifteen": {now.Add(-domain.StepUpWindow + time.Minute), true},
		"exactly the window":        {now.Add(-domain.StepUpWindow), true},
		"past the window":           {now.Add(-domain.StepUpWindow - time.Second), false},
		"a few seconds ahead":       {now.Add(30 * time.Second), true},
		"an hour ahead":             {now.Add(time.Hour), false},
		"never":                     {time.Time{}, false},
	} {
		if got := (domain.ConsoleSession{AuthTime: tc.authTime}).Fresh(now); got != tc.want {
			t.Errorf("%s: Fresh = %v, want %v", name, got, tc.want)
		}
	}
}
