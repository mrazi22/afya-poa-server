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
