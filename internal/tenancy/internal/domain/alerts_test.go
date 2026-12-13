package domain_test

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func keysOf(as []domain.Alert) []domain.AlertKey {
	var out []domain.AlertKey
	for _, a := range as {
		out = append(out, a.Key)
	}
	return out
}

func TestNothingFiresWhenEverythingIsQuiet(t *testing.T) {
	if got := domain.Evaluate(domain.Signals{}); len(got) != 0 {
		t.Errorf("fired %v", keysOf(got))
	}
	// Edges that are exactly at the limit are not past it.
	s := domain.Signals{ClockSkew: domain.ClockDriftLimit, OutboxOldest: domain.OutboxLateAfter}
	if got := domain.Evaluate(s); len(got) != 0 {
		t.Errorf("fired at the limits: %v", keysOf(got))
	}
	s = domain.Signals{ClockSkew: -domain.ClockDriftLimit}
	if got := domain.Evaluate(s); len(got) != 0 {
		t.Errorf("fired at the negative limit: %v", keysOf(got))
	}
}

func TestEachRuleFiresOnItsOwnSignalAndOnlyThat(t *testing.T) {
	c := ids.New()
	for key, s := range map[domain.AlertKey]domain.Signals{
		domain.AlertClinicPendingTooLong: {PendingOverLimit: domain.Hits{N: 1, Clinics: []ids.ID{c}}},
		domain.AlertSetupStepFailed:      {FailedSteps: domain.Hits{N: 1, Clinics: []ids.ID{c}}},
		domain.AlertSetupStepStuck:       {StuckSetups: domain.Hits{N: 1, Clinics: []ids.ID{c}}},
		domain.AlertInvoiceOverdue:       {OverdueInvoices: domain.Hits{N: 1, Clinics: []ids.ID{c}}},
		domain.AlertExitSagaStuck:        {StuckExits: domain.Hits{N: 1, Clinics: []ids.ID{c}}},
		domain.AlertKeyDestroyed:         {KeysDestroyed: domain.Hits{N: 1, Clinics: []ids.ID{c}}},
		domain.AlertRealDataGateChanged:  {GateChanges: 1},
		domain.AlertClockDrift:           {ClockSkew: domain.ClockDriftLimit + time.Second},
		domain.AlertOutboxStuck:          {OutboxOldest: domain.OutboxLateAfter + time.Second},
		domain.AlertOutboxDead:           {OutboxDead: 1},
	} {
		got := domain.Evaluate(s)
		if len(got) != 1 || got[0].Key != key {
			t.Errorf("%s fired %v", key, keysOf(got))
			continue
		}
		sev, summary, runbook, ok := key.Info()
		if !ok || got[0].Severity != sev || got[0].Summary != summary || got[0].Runbook != runbook || got[0].Count != 1 {
			t.Errorf("%s: %+v", key, got[0])
		}
	}
	// Drift fires either way round.
	if got := domain.Evaluate(domain.Signals{ClockSkew: -2 * domain.ClockDriftLimit}); len(got) != 1 || got[0].Key != domain.AlertClockDrift {
		t.Errorf("a clock behind: %v", keysOf(got))
	}
	// Alerts that list clinics list only the first few.
	var many []ids.ID
	for i := 0; i < domain.MaxAlertClinics+5; i++ {
		many = append(many, ids.New())
	}
	got := domain.Evaluate(domain.Signals{StuckExits: domain.Hits{N: len(many), Clinics: many}})
	if len(got) != 1 || len(got[0].Clinics) != domain.MaxAlertClinics || got[0].Count != len(many) {
		t.Errorf("a long list: %+v", got)
	}
}

func TestAlertsComeMostUrgentFirst(t *testing.T) {
	c := []ids.ID{ids.New()}
	got := domain.Evaluate(domain.Signals{
		GateChanges:     1,
		FailedSteps:     domain.Hits{N: 1, Clinics: c},
		StuckExits:      domain.Hits{N: 1, Clinics: c},
		OverdueInvoices: domain.Hits{N: 1, Clinics: c},
		OutboxDead:      1,
		KeysDestroyed:   domain.Hits{N: 1, Clinics: c},
	})
	want := []domain.AlertKey{domain.AlertExitSagaStuck, domain.AlertOutboxDead, domain.AlertSetupStepFailed, domain.AlertInvoiceOverdue, domain.AlertKeyDestroyed, domain.AlertRealDataGateChanged}
	if strings.Join(toStrings(keysOf(got)), ",") != strings.Join(toStrings(want), ",") {
		t.Errorf("order %v, want %v", keysOf(got), want)
	}
}

func toStrings(ks []domain.AlertKey) []string {
	var out []string
	for _, k := range ks {
		out = append(out, string(k))
	}
	return out
}

func TestEveryAlertHasAKnownSeverityAWordedSentenceAndARunbookThatExists(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "..", "docs", "runbooks")
	seen := map[string]bool{}
	for _, k := range domain.AlertKeys() {
		sev, summary, runbook, ok := k.Info()
		if !ok {
			t.Errorf("%s has no entry", k)
			continue
		}
		if sev.Rank() > 2 || (sev != domain.Notice && sev != domain.Warning && sev != domain.Critical) {
			t.Errorf("%s: severity %q", k, sev)
		}
		if !strings.HasSuffix(summary, ".") || len(summary) < 20 {
			t.Errorf("%s: sentence %q", k, summary)
		}
		raw, err := os.ReadFile(filepath.Join(dir, runbook))
		if err != nil {
			t.Errorf("%s: its runbook %s is missing: %v", k, runbook, err)
			continue
		}
		seen[runbook] = true
		// A runbook says which alert it is for, so a person who lands on it from the log knows they are in the right place.
		if !strings.Contains(string(raw), string(k)) {
			t.Errorf("%s does not name the alert %s", runbook, k)
		}
	}
	// And no runbook is left without an alert or a reason: these are the ones that are not for an alert in this list.
	extra := map[string]bool{"lost-owner.md": true, "missing-tenant-context.md": true, "README.md": true}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var stray []string
	for _, f := range files {
		if !seen[f.Name()] && !extra[f.Name()] {
			stray = append(stray, f.Name())
		}
	}
	sort.Strings(stray)
	if len(stray) > 0 {
		t.Errorf("runbooks that no alert points to: %v", stray)
	}
	if len(domain.AlertKeys()) != 10 {
		t.Errorf("%d alerts listed", len(domain.AlertKeys()))
	}
}

// The design fixes how loud each alert is; a change of severity is a decision, so it is written down here.
func TestEachAlertHasTheSeverityTheDesignGivesIt(t *testing.T) {
	want := map[domain.AlertKey]domain.Severity{
		domain.AlertClinicPendingTooLong: domain.Notice, domain.AlertSetupStepFailed: domain.Warning, domain.AlertSetupStepStuck: domain.Warning,
		domain.AlertInvoiceOverdue: domain.Warning, domain.AlertExitSagaStuck: domain.Critical, domain.AlertKeyDestroyed: domain.Notice,
		domain.AlertRealDataGateChanged: domain.Notice, domain.AlertClockDrift: domain.Critical, domain.AlertOutboxStuck: domain.Warning,
		domain.AlertOutboxDead: domain.Critical,
	}
	if len(want) != len(domain.AlertKeys()) {
		t.Fatalf("%d severities written down for %d alerts", len(want), len(domain.AlertKeys()))
	}
	for k, sev := range want {
		if got, _, _, _ := k.Info(); got != sev {
			t.Errorf("%s is %v, the design says %v", k, got, sev)
		}
	}
}
