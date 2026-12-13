package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

// jobsEvery is how often the billing jobs run. Both are idempotent, so the interval only sets how
// soon a day's invoices are drafted and a late invoice moves its clinic: the working unit is the day,
// not the minute.
const jobsEvery = 15 * time.Minute

// runJobs runs the billing jobs once now and then every interval until ctx ends. A run that fails is
// logged and the next one tries again; nothing here stops the console. It returns when ctx is done.
func runJobs(ctx context.Context, jobs tenancy.BillingJobs, every time.Duration, log *slog.Logger) {
	run := func() {
		rep, err := jobs.RunJobs(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			log.Error("console: the billing jobs failed", "error", err)
		case rep.Drafted > 0 || len(rep.Changed) > 0 || rep.Reminders > 0 || rep.Failures > 0:
			log.Info("console: the billing jobs ran", "drafted", rep.Drafted, "clinics_changed", len(rep.Changed), "reminders", rep.Reminders, "failures", rep.Failures)
		}
	}
	run()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// alertsEvery is how often the alerts' rules are read. They only read, so five minutes costs nothing, and it is the
// time a stuck saga or a drifting clock waits before the log says so.
const alertsEvery = 5 * time.Minute

// runAlerts evaluates the alerts' rules once now and then every interval until ctx ends. What it says goes to the
// log (an alert firing, repeated, or cleared); a pass that fails is logged and the next one tries again.
func runAlerts(ctx context.Context, jobs tenancy.AlertJobs, every time.Duration, log *slog.Logger) {
	run := func() {
		if _, err := jobs.RunAlerts(ctx); err != nil && ctx.Err() == nil {
			log.Error("console: the alerts could not be read", "error", err)
		}
	}
	run()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}
