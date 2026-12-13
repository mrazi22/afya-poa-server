package domain

import (
	"sort"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The platform's alerts (design section 10). An alert is a rule over counts the console can read, a fixed
// sentence, a severity and the runbook a person follows when it fires. An alert never carries a name, a
// contact or content: at most the ids of the clinics it is about, as the logs do.

// Severity says how soon a person must look.
type Severity string

// The severities.
const (
	// Notice is for something that is expected to happen sometimes and that a second person should know of.
	Notice Severity = "NOTICE"
	// Warning is for something that will cost money or time if it is left.
	Warning Severity = "WARNING"
	// Critical is for something that may lose data or stop every clinic: look now.
	Critical Severity = "CRITICAL"
)

// AlertKey names one alert. The keys are the stable words the logs, the console and the runbooks share.
type AlertKey string

// The alerts.
const (
	AlertClinicPendingTooLong AlertKey = "clinic_pending_too_long"
	AlertSetupStepFailed      AlertKey = "setup_step_failed"
	AlertSetupStepStuck       AlertKey = "setup_step_stuck"
	AlertInvoiceOverdue       AlertKey = "invoice_overdue"
	AlertExitSagaStuck        AlertKey = "exit_saga_stuck"
	AlertKeyDestroyed         AlertKey = "key_destroyed"
	AlertRealDataGateChanged  AlertKey = "real_data_gate_changed"
	AlertClockDrift           AlertKey = "clock_drift"
	AlertOutboxStuck          AlertKey = "outbox_stuck"
	AlertOutboxDead           AlertKey = "outbox_dead"
)

// The limits the rules use. Each is the design's, or a choice noted beside it.
const (
	// InvoiceOverdueAfter: "any invoice 7 days late" (design section 10).
	InvoiceOverdueAfter = 7 * 24 * time.Hour
	// ExitStuckAfter: "a saga stuck more than a day".
	ExitStuckAfter = 24 * time.Hour
	// KeyEventWindow and GateEventWindow: a destroyed key or a change of the real-data gate stays an alert for a
	// day, so the next person on duty sees it even when the first did not.
	KeyEventWindow  = 24 * time.Hour
	GateEventWindow = 24 * time.Hour
	// ClockDriftLimit: how far the database's clock may differ from this process's before billing days, due
	// dates and the cooling-off can no longer be trusted. A choice, not in the design: a minute is far more than
	// ordinary drift and far less than anything that moves a billing day.
	ClockDriftLimit = time.Minute
	// OutboxLateAfter: the oldest event not yet relayed. A choice: the relay runs every few seconds.
	OutboxLateAfter = 15 * time.Minute
	// MaxAlertClinics is how many clinic ids one alert lists.
	MaxAlertClinics = 10
)

// Hits is a count and, for the first few, the clinics it is about.
type Hits struct {
	N       int
	Clinics []ids.ID
}

// Signals are the numbers the rules read, taken in one snapshot by the console's reader.
type Signals struct {
	At time.Time

	PendingOverLimit Hits // REAL clinics PENDING_SETUP for over PendingLimit
	FailedSteps      Hits // clinics with a creation step FAILED
	StuckSetups      Hits // clinics with a creation step pending over StuckLimit
	OverdueInvoices  Hits // ISSUED invoices more than InvoiceOverdueAfter past due
	StuckExits       Hits // export bundles BUILDING or erasures ERASING for over ExitStuckAfter
	KeysDestroyed    Hits // keys destroyed within KeyEventWindow
	GateChanges      int  // changes of the real-data gate within GateEventWindow

	// ClockSkew is the database's clock minus this process's; the rule uses its size.
	ClockSkew time.Duration
	// OutboxOldest is how long the oldest event of Tenancy's outbox has waited; OutboxDead is how many are parked.
	OutboxOldest time.Duration
	OutboxDead   int
}

// Alert is one rule that is firing.
type Alert struct {
	Key      AlertKey
	Severity Severity
	Summary  string
	Count    int
	Clinics  []ids.ID
	Runbook  string // the file under docs/runbooks
}

// alertInfo is what is fixed about an alert: its severity, its sentence and its runbook.
type alertInfo struct {
	severity Severity
	summary  string
	runbook  string
}

var alertTable = map[AlertKey]alertInfo{
	AlertClinicPendingTooLong: {Notice, "A clinic has been waiting to go live for more than 30 days.", "clinic-pending-too-long.md"},
	AlertSetupStepFailed:      {Warning, "A clinic's setup has a step that failed.", "stuck-saga.md"},
	AlertSetupStepStuck:       {Warning, "A clinic's setup has had a step waiting for more than a day.", "stuck-saga.md"},
	AlertInvoiceOverdue:       {Warning, "An invoice is more than 7 days past its due date.", "wrong-suspension.md"},
	AlertExitSagaStuck:        {Critical, "A clinic's export or erasure has been running for more than a day.", "stuck-saga.md"},
	AlertKeyDestroyed:         {Notice, "A clinic's key was destroyed in the last day.", "key-destroyed.md"},
	AlertRealDataGateChanged:  {Notice, "The real-data gate was opened or closed in the last day.", "real-data-gate-changed.md"},
	AlertClockDrift:           {Critical, "The database's clock and the console's differ by more than a minute.", "clock-drift.md"},
	AlertOutboxStuck:          {Warning, "Tenancy's events are waiting to be sent for more than 15 minutes.", "outbox-stuck.md"},
	AlertOutboxDead:           {Critical, "Tenancy has events that could not be sent and were set aside.", "outbox-stuck.md"},
}

// AlertKeys lists every alert there is, in the order the console shows them.
func AlertKeys() []AlertKey {
	return []AlertKey{
		AlertExitSagaStuck, AlertOutboxDead, AlertClockDrift,
		AlertSetupStepFailed, AlertSetupStepStuck, AlertInvoiceOverdue, AlertOutboxStuck,
		AlertClinicPendingTooLong, AlertKeyDestroyed, AlertRealDataGateChanged,
	}
}

// Info returns an alert's severity, sentence and runbook file. ok is false for a key that is not one.
func (k AlertKey) Info() (Severity, string, string, bool) {
	i, ok := alertTable[k]
	return i.severity, i.summary, i.runbook, ok
}

// Rank orders severities, most urgent first.
func (s Severity) Rank() int {
	switch s {
	case Critical:
		return 0
	case Warning:
		return 1
	default:
		return 2
	}
}

// Evaluate returns the alerts that are firing for these signals, most urgent first.
func Evaluate(s Signals) []Alert {
	var out []Alert
	add := func(k AlertKey, n int, clinics []ids.ID) {
		if n <= 0 {
			return
		}
		i := alertTable[k]
		if len(clinics) > MaxAlertClinics {
			clinics = clinics[:MaxAlertClinics]
		}
		out = append(out, Alert{Key: k, Severity: i.severity, Summary: i.summary, Count: n, Clinics: append([]ids.ID(nil), clinics...), Runbook: i.runbook})
	}
	add(AlertClinicPendingTooLong, s.PendingOverLimit.N, s.PendingOverLimit.Clinics)
	add(AlertSetupStepFailed, s.FailedSteps.N, s.FailedSteps.Clinics)
	add(AlertSetupStepStuck, s.StuckSetups.N, s.StuckSetups.Clinics)
	add(AlertInvoiceOverdue, s.OverdueInvoices.N, s.OverdueInvoices.Clinics)
	add(AlertExitSagaStuck, s.StuckExits.N, s.StuckExits.Clinics)
	add(AlertKeyDestroyed, s.KeysDestroyed.N, s.KeysDestroyed.Clinics)
	add(AlertRealDataGateChanged, s.GateChanges, nil)
	skew := s.ClockSkew
	if skew < 0 {
		skew = -skew
	}
	if skew > ClockDriftLimit {
		add(AlertClockDrift, 1, nil)
	}
	if s.OutboxOldest > OutboxLateAfter {
		add(AlertOutboxStuck, 1, nil)
	}
	add(AlertOutboxDead, s.OutboxDead, nil)
	order := map[AlertKey]int{}
	for i, k := range AlertKeys() {
		order[k] = i
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Severity.Rank() != b.Severity.Rank() {
			return a.Severity.Rank() < b.Severity.Rank()
		}
		return order[a.Key] < order[b.Key]
	})
	return out
}
