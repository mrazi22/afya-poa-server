package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

type watchRig struct {
	w    *app.AlertWatch
	r    *fake.Reader
	clk  *clock.Fake
	logs *bytes.Buffer
}

func newWatch(t *testing.T) *watchRig {
	t.Helper()
	w := &watchRig{r: &fake.Reader{}, clk: clock.NewFake(time.Date(2160, 5, 10, 9, 0, 0, 0, time.UTC)), logs: &bytes.Buffer{}}
	var err error
	w.w, err = app.NewAlertWatch(&app.AlertWatch{Reader: w.r, Clock: w.clk, Log: slog.New(slog.NewTextHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *watchRig) lines(substr string) int { return strings.Count(w.logs.String(), substr) }

func TestAnAlertWatchNeedsAReader(t *testing.T) {
	if _, err := app.NewAlertWatch(&app.AlertWatch{}); err == nil {
		t.Error("a watch with nothing to read was accepted")
	}
}

func TestANewAlertIsSaidOnceWithItsRunbookAndNothingPrivate(t *testing.T) {
	w := newWatch(t)
	clinic := ids.New()
	w.r.Sig = domain.Signals{StuckExits: domain.Hits{N: 1, Clinics: []ids.ID{clinic}}}
	ctx := context.Background()
	run, err := w.w.Run(ctx)
	if err != nil || run.Firing != 1 || len(run.Raised) != 1 || run.Raised[0] != domain.AlertExitSagaStuck || len(run.Cleared) != 0 {
		t.Fatalf("first pass: %+v, %v", run, err)
	}
	out := w.logs.String()
	for _, want := range []string{"level=ERROR", "alert=exit_saga_stuck", "severity=CRITICAL", "count=1", clinic.String(), "docs/runbooks/stuck-saga.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("the line lacks %q: %s", want, out)
		}
	}
	// A minute later it is still firing and is not said again.
	w.clk.Advance(time.Minute)
	if run, _ = w.w.Run(ctx); len(run.Raised) != 0 || w.lines("alert firing") != 1 {
		t.Errorf("said again after a minute: %+v, %d lines", run, w.lines("alert firing"))
	}
}

func TestAnAlertIsRepeatedWhileItStaysAccordingToItsSeverityAndNoticesNeverRepeat(t *testing.T) {
	w := newWatch(t)
	ctx := context.Background()
	w.r.Sig = domain.Signals{
		StuckExits:  domain.Hits{N: 1, Clinics: []ids.ID{ids.New()}}, // critical: every hour
		FailedSteps: domain.Hits{N: 1, Clinics: []ids.ID{ids.New()}}, // warning: every six hours
		GateChanges: 1,                                               // notice: once
	}
	count := func() (c, wn, n int) {
		return w.lines("alert=exit_saga_stuck"), w.lines("alert=setup_step_failed"), w.lines("alert=real_data_gate_changed")
	}
	if _, err := w.w.Run(ctx); err != nil {
		t.Fatal(err)
	}
	w.clk.Advance(59 * time.Minute)
	_, _ = w.w.Run(ctx)
	if c, wn, n := count(); c != 1 || wn != 1 || n != 1 {
		t.Fatalf("at 59 minutes: %d %d %d", c, wn, n)
	}
	w.clk.Advance(time.Minute) // one hour
	_, _ = w.w.Run(ctx)
	if c, wn, n := count(); c != 2 || wn != 1 || n != 1 {
		t.Fatalf("at 1 hour: %d %d %d", c, wn, n)
	}
	w.clk.Advance(4*time.Hour + 59*time.Minute) // 5h59 in all
	_, _ = w.w.Run(ctx)
	if _, wn, _ := count(); wn != 1 {
		t.Fatalf("a warning said again before six hours: %d", wn)
	}
	w.clk.Advance(time.Minute) // six hours
	_, _ = w.w.Run(ctx)
	if _, wn, n := count(); wn != 2 || n != 1 {
		t.Fatalf("at 6 hours: warning %d, notice %d", wn, n)
	}
	w.clk.Advance(72 * time.Hour) // days later a notice is still said only once
	_, _ = w.w.Run(ctx)
	if _, _, n := count(); n != 1 {
		t.Fatalf("a notice was said %d times", n)
	}
	for _, level := range []string{"level=ERROR", "level=WARN", "level=INFO"} {
		if w.lines(level) == 0 {
			t.Errorf("no %s line", level)
		}
	}
}

func TestAnAlertThatClearsIsSaidAndCanRaiseAgain(t *testing.T) {
	w := newWatch(t)
	ctx := context.Background()
	w.r.Sig = domain.Signals{OutboxDead: 2}
	if _, err := w.w.Run(ctx); err != nil {
		t.Fatal(err)
	}
	w.r.Sig = domain.Signals{}
	run, err := w.w.Run(ctx)
	if err != nil || run.Firing != 0 || len(run.Cleared) != 1 || run.Cleared[0] != domain.AlertOutboxDead || w.lines("alert cleared") != 1 {
		t.Fatalf("clearing: %+v, %v", run, err)
	}
	if run, _ = w.w.Run(ctx); len(run.Cleared) != 0 || w.lines("alert cleared") != 1 {
		t.Errorf("cleared twice: %+v", run)
	}
	w.r.Sig = domain.Signals{OutboxDead: 1}
	if run, _ = w.w.Run(ctx); len(run.Raised) != 1 || w.lines("alert firing") != 2 {
		t.Errorf("it did not raise again: %+v, %d lines", run, w.lines("alert firing"))
	}
}

func TestAWatchThatCannotReadSaysNothingAndReportsTheError(t *testing.T) {
	w := newWatch(t)
	w.r.Sig = domain.Signals{OutboxDead: 1}
	w.r.Err = errors.New("the database is down")
	if _, err := w.w.Run(context.Background()); err == nil || w.logs.Len() != 0 {
		t.Errorf("a failed read: %v, log %q", err, w.logs.String())
	}
	if _, err := w.w.Report(context.Background()); err == nil {
		t.Error("a failed report was not an error")
	}
	// A failed read must not clear what was announced: when the read works again the alert is not said twice.
	w.r.Err = nil
	_, _ = w.w.Run(context.Background())
	w.r.Err = errors.New("blip")
	_, _ = w.w.Run(context.Background())
	w.r.Err = nil
	_, _ = w.w.Run(context.Background())
	if w.lines("alert firing") != 1 || w.lines("alert cleared") != 0 {
		t.Errorf("after a blip: %d firing, %d cleared lines", w.lines("alert firing"), w.lines("alert cleared"))
	}
}

func TestTheConsoleShowsAnOperatorTheAlertsFiring(t *testing.T) {
	r := newConsoleRig(t)
	r.reader.Sig = domain.Signals{GateChanges: 1, StuckExits: domain.Hits{N: 2, Clinics: []ids.ID{ids.New(), ids.New()}}}
	ctx := r.session(t, r.signIn(t))
	rep, err := r.c.Alerts(ctx)
	if err != nil || len(rep.Alerts) != 2 || rep.Alerts[0].Key != domain.AlertExitSagaStuck || rep.Alerts[1].Key != domain.AlertRealDataGateChanged || rep.At.IsZero() {
		t.Fatalf("alerts: %+v, %v", rep, err)
	}
}
