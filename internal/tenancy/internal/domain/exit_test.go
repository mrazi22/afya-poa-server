package domain_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

var statuses = []domain.Status{domain.PendingSetup, domain.Active, domain.PastDue, domain.Suspended, domain.Archived, domain.Deleted}

func TestOnlyARealClinicThatIsWorkingCanBeClosedByItsOwner(t *testing.T) {
	for _, s := range statuses {
		for _, k := range []domain.Kind{domain.Real, domain.Demo} {
			want := k == domain.Real && (s == domain.Active || s == domain.PastDue)
			if got := domain.CanRequestClosure(k, s); got != want {
				t.Errorf("CanRequestClosure(%s, %s) = %v, want %v", k, s, got, want)
			}
		}
	}
}

func TestOnlyASuspendedRealClinicCanBeArchivedAndOnlyAnArchivedOneReopened(t *testing.T) {
	for _, s := range statuses {
		for _, k := range []domain.Kind{domain.Real, domain.Demo} {
			if got, want := domain.CanArchive(k, s), k == domain.Real && s == domain.Suspended; got != want {
				t.Errorf("CanArchive(%s, %s) = %v", k, s, got)
			}
			if got, want := domain.CanReopen(k, s), k == domain.Real && s == domain.Archived; got != want {
				t.Errorf("CanReopen(%s, %s) = %v", k, s, got)
			}
		}
		if got, want := domain.CanExport(s), s == domain.Active || s == domain.PastDue || s == domain.Suspended || s == domain.Archived; got != want {
			t.Errorf("CanExport(%s) = %v", s, got)
		}
		if got, want := domain.CanConfirmExport(s), s == domain.Suspended || s == domain.Archived; got != want {
			t.Errorf("CanConfirmExport(%s) = %v", s, got)
		}
	}
}

func TestTheClockArchivesAfterExactlyNinetyDaysAndOnlyForNonpaymentOrClosure(t *testing.T) {
	at := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		kind   domain.Kind
		status domain.Status
		reason domain.Reason
		now    time.Time
		want   bool
	}{
		{"one second short", domain.Real, domain.Suspended, domain.Nonpayment, at.Add(domain.ArchiveAfter - time.Second), false},
		{"exactly 90 days", domain.Real, domain.Suspended, domain.Nonpayment, at.Add(domain.ArchiveAfter), true},
		{"a closure counts too", domain.Real, domain.Suspended, domain.Closure, at.Add(domain.ArchiveAfter + time.Hour), true},
		{"for cause it is the operator's", domain.Real, domain.Suspended, domain.Cause, at.Add(400 * 24 * time.Hour), false},
		{"for an incident it is the operator's", domain.Real, domain.Suspended, domain.Incident, at.Add(400 * 24 * time.Hour), false},
		{"a demo is never archived", domain.Demo, domain.Suspended, domain.Nonpayment, at.Add(400 * 24 * time.Hour), false},
		{"an active clinic is not", domain.Real, domain.Active, "", at.Add(400 * 24 * time.Hour), false},
		{"already archived", domain.Real, domain.Archived, "", at.Add(400 * 24 * time.Hour), false},
	}
	for _, c := range cases {
		if got := domain.ArchiveDue(c.kind, c.status, c.reason, at, c.now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if domain.ArchiveDue(domain.Real, domain.Suspended, domain.Nonpayment, time.Time{}, at.Add(1000*24*time.Hour)) {
		t.Error("a suspension with no recorded time must not be archived by the clock")
	}
}

func TestATypedNameIsTheClinicsNameInAnyCaseAndSpacing(t *testing.T) {
	for typed, want := range map[string]bool{
		"Mercy Clinic": true, "  mercy   clinic ": true, "MERCY CLINIC": true, "Mercy\tClinic": true,
		"Mercy": false, "Mercy Clinic Ltd": false, "": false, "   ": false, "Mercyclinic": false,
	} {
		if got := domain.NameMatches(typed, "Mercy Clinic"); got != want {
			t.Errorf("%q: %v, want %v", typed, got, want)
		}
	}
	if domain.NameMatches("", "") || domain.NameMatches("  ", " ") {
		t.Error("an empty name must never match: a deleted clinic has none and must not be 'confirmed' with nothing")
	}
}

func TestPartNamesAreSafePathsAndModuleNamesAreWords(t *testing.T) {
	for _, ok := range []string{"consults.ndjson", "records/2026/consults-1.json", "a", "x1.y_z"} {
		if err := domain.CleanPartName(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/etc/passwd", "../x", "a/../b", "a//b", "A.json", "a..b", "a b", "a\\b", ".hidden", "a/", strings.Repeat("a", 121)} {
		if err := domain.CleanPartName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for name, want := range map[string]bool{"intake": true, "records": true, "a_b2": true, "a": false, "Intake": false, "1a": false, "a-b": false, "": false, strings.Repeat("a", 32): false} {
		if got := domain.ModuleName(name); got != want {
			t.Errorf("ModuleName(%q) = %v", name, got)
		}
	}
}

func TestAManifestsChecksumFollowsItsContentNotTheOrderItWasMadeIn(t *testing.T) {
	clinic, bundle := ids.New(), ids.New()
	built := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	a := domain.ManifestModule{Module: "intake", Files: []domain.ExportFile{{Name: "b", Bytes: 2, SHA256: "bb", Object: "o/b"}, {Name: "a", Bytes: 1, SHA256: "aa", Object: "o/a"}}}
	b := domain.ManifestModule{Module: "records", Files: []domain.ExportFile{{Name: "x", Bytes: 3, SHA256: "xx", Object: "o/x"}}}
	m1 := domain.Manifest{Version: domain.ManifestVersion, Clinic: clinic, Bundle: bundle, Built: built, Modules: []domain.ManifestModule{a, b}}
	m2 := domain.Manifest{Version: domain.ManifestVersion, Clinic: clinic, Bundle: bundle, Built: built, Modules: []domain.ManifestModule{b, {Module: "intake", Files: []domain.ExportFile{a.Files[1], a.Files[0]}}}}
	if !bytes.Equal(m1.Checksum(), m2.Checksum()) || len(m1.Checksum()) != 32 {
		t.Error("the same content in another order must have the same checksum")
	}
	for name, change := range map[string]func(m *domain.Manifest){
		"a part's hash": func(m *domain.Manifest) {
			m.Modules = []domain.ManifestModule{{Module: "intake", Files: []domain.ExportFile{{Name: "a", Bytes: 1, SHA256: "ab", Object: "o/a"}}}, b}
		},
		"a part's size": func(m *domain.Manifest) {
			m.Modules = []domain.ManifestModule{{Module: "intake", Files: []domain.ExportFile{{Name: "a", Bytes: 9, SHA256: "aa", Object: "o/a"}}}, b}
		},
		"a module gone":  func(m *domain.Manifest) { m.Modules = m.Modules[:1] },
		"another clinic": func(m *domain.Manifest) { m.Clinic = ids.New() },
		"another bundle": func(m *domain.Manifest) { m.Bundle = ids.New() },
		"the time":       func(m *domain.Manifest) { m.Built = built.Add(time.Second) },
	} {
		c := m1
		change(&c)
		if bytes.Equal(c.Checksum(), m1.Checksum()) {
			t.Errorf("changing %s did not change the checksum", name)
		}
	}
	if len(m1.Modules[0].Files) != 2 || m1.Modules[0].Files[0].Name != "b" {
		t.Error("making the text must not reorder the caller's manifest")
	}
}

func TestAnErasureMayBeginOnlyAfterTheCoolingOffAndMayAlwaysBeResumed(t *testing.T) {
	until := time.Date(2026, 5, 15, 9, 0, 0, 0, time.UTC)
	cooling := domain.Erasure{Status: domain.ErasureCooling, CoolingUntil: until}
	if cooling.CanBegin(until.Add(-time.Nanosecond)) || !cooling.CanBegin(until) || !cooling.CanBegin(until.Add(time.Hour)) {
		t.Error("the cooling-off must end exactly at its time")
	}
	if !(domain.Erasure{Status: domain.ErasureErasing}).CanBegin(time.Time{}) {
		t.Error("an erasure under way must be resumable")
	}
	for _, s := range []domain.ErasureStatus{domain.ErasureAwaiting, domain.ErasureDone} {
		if (domain.Erasure{Status: s, CoolingUntil: until}).CanBegin(until.Add(24 * time.Hour)) {
			t.Errorf("an erasure %s must not begin", s)
		}
	}
	e := domain.Erasure{StepsDone: []string{"intake"}}
	if !e.Done("intake") || e.Done("records") {
		t.Error("Done")
	}
}

func TestTheErasePlanEndsWithTheStoreAndThenTheKey(t *testing.T) {
	in := []string{"intake", "records"}
	got := domain.ErasePlan(in)
	if strings.Join(got, ",") != "intake,records,storage,keys" || len(in) != 2 {
		t.Errorf("plan %v, input %v", got, in)
	}
}

func TestClosedClinicsEventsAreArchivedAndErased(t *testing.T) {
	if domain.EventFor(domain.Archived) != "clinic.archived" || domain.EventFor(domain.Deleted) != "clinic.erased" || domain.EventFor(domain.Suspended) != "clinic.suspended" {
		t.Error("EventFor")
	}
	if m, err := domain.ModeOf(domain.Archived, ""); err != nil || m != domain.Sealed {
		t.Errorf("an archived clinic's mode is %q, %v", m, err)
	}
	if got := domain.BundlePrefix(ids.ID{}, ids.ID{}); !strings.HasPrefix(got, domain.ClinicPrefix(ids.ID{})) || !strings.HasSuffix(got, "/") {
		t.Errorf("prefix %q", got)
	}
}
