package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// AlertReport is the alerts that are firing now.
type AlertReport struct {
	At     time.Time
	Alerts []domain.Alert
}

// AlertRun is what one pass of the watch did: how many alerts are firing, which it announced and which it saw clear.
type AlertRun struct {
	Firing  int
	Raised  []domain.AlertKey
	Cleared []domain.AlertKey
}

// repeatAfter is how long a firing alert stays quiet in the log before it is said again: a critical one every
// hour and a warning every six, a notice once. The log is where a person or Sentry sees an alert, so one that is
// still there must not be easy to forget, and one that is fixed must not shout.
func repeatAfter(s domain.Severity) time.Duration {
	switch s {
	case domain.Critical:
		return time.Hour
	case domain.Warning:
		return 6 * time.Hour
	default:
		return 0
	}
}

// AlertWatch evaluates the alerts' rules over the console's counts. It keeps in memory what it has said, so a
// restart says every firing alert once more, which is the safe side.
type AlertWatch struct {
	Reader ports.ConsoleReader
	Clock  clock.Clock
	Log    *slog.Logger

	mu        sync.Mutex
	announced map[domain.AlertKey]time.Time
}

// NewAlertWatch checks the dependencies.
func NewAlertWatch(w *AlertWatch) (*AlertWatch, error) {
	if w.Reader == nil {
		return nil, errors.New("tenancy: an AlertWatch needs a Reader")
	}
	if w.Clock == nil {
		w.Clock = clock.System{}
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
	w.announced = map[domain.AlertKey]time.Time{}
	return w, nil
}

// Report returns the alerts firing now. It checks nobody: callers that serve a person check them first.
func (w *AlertWatch) Report(ctx context.Context) (AlertReport, error) {
	now := w.Clock.Now()
	s, err := w.Reader.Signals(ctx, now)
	if err != nil {
		return AlertReport{}, err
	}
	return AlertReport{At: now, Alerts: domain.Evaluate(s)}, nil
}

// Run evaluates the rules and says in the log what changed: a new alert, one that has been firing past its repeat
// time, and one that has cleared. The log carries the alert's key, severity, count, the first clinics' ids and the
// runbook, never a name or a message from a module.
func (w *AlertWatch) Run(ctx context.Context) (AlertRun, error) {
	rep, err := w.Report(ctx)
	if err != nil {
		return AlertRun{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	run := AlertRun{Firing: len(rep.Alerts)}
	firing := map[domain.AlertKey]bool{}
	for _, a := range rep.Alerts {
		firing[a.Key] = true
		at, said := w.announced[a.Key]
		again := repeatAfter(a.Severity)
		if said && (again == 0 || rep.At.Sub(at) < again) {
			continue
		}
		w.announced[a.Key] = rep.At
		run.Raised = append(run.Raised, a.Key)
		clinics := make([]string, len(a.Clinics))
		for i, c := range a.Clinics {
			clinics[i] = c.String()
		}
		level := slog.LevelInfo
		switch a.Severity {
		case domain.Critical:
			level = slog.LevelError
		case domain.Warning:
			level = slog.LevelWarn
		}
		w.Log.Log(ctx, level, "tenancy: alert firing", "alert", string(a.Key), "severity", string(a.Severity), "count", a.Count, "clinics", clinics, "runbook", "docs/runbooks/"+a.Runbook)
	}
	for k := range w.announced {
		if !firing[k] {
			delete(w.announced, k)
			run.Cleared = append(run.Cleared, k)
			w.Log.Info("tenancy: alert cleared", "alert", string(k))
		}
	}
	return run, nil
}
