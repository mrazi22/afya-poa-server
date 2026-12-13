package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

type fakeJobs struct {
	mu    sync.Mutex
	runs  int
	err   error
	rep   tenancy.JobReport
	ran   chan struct{}
	block chan struct{}
}

func (f *fakeJobs) RunJobs(ctx context.Context) (tenancy.JobReport, error) {
	f.mu.Lock()
	f.runs++
	err, rep := f.err, f.rep
	f.mu.Unlock()
	select {
	case f.ran <- struct{}{}:
	default:
	}
	if f.block != nil {
		<-f.block
	}
	return rep, err
}

func (f *fakeJobs) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func waitRuns(t *testing.T, f *fakeJobs, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for f.count() < n {
		select {
		case <-f.ran:
		case <-deadline:
			t.Fatalf("only %d runs, want %d", f.count(), n)
		}
	}
}

func TestTheJobsRunAtOnceThenOnEveryTickAndStopWhenTheConsoleDoes(t *testing.T) {
	f := &fakeJobs{ran: make(chan struct{}, 100)}
	logs := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runJobs(ctx, f, 5*time.Millisecond, slog.New(slog.NewTextHandler(logs, nil))); close(done) }()
	waitRuns(t, f, 3) // the first at once, the rest on the ticker
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the jobs did not stop with the console")
	}
	n := f.count()
	time.Sleep(30 * time.Millisecond)
	if f.count() != n {
		t.Error("the jobs kept running after the console stopped")
	}
	if logs.String() != "" {
		t.Errorf("quiet runs logged: %s", logs.String())
	}
}

func TestAFailingRunIsLoggedAndTheNextOneTriesAgain(t *testing.T) {
	f := &fakeJobs{ran: make(chan struct{}, 100), err: errors.New("the database is down")}
	logs := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runJobs(ctx, f, 5*time.Millisecond, slog.New(slog.NewTextHandler(logs, nil)))
	waitRuns(t, f, 3)
	if !strings.Contains(logs.String(), "the billing jobs failed") || !strings.Contains(logs.String(), "the database is down") {
		t.Errorf("logs: %s", logs.String())
	}
}

func TestARunThatDidSomethingSaysSoAndOneCutShortByShutdownSaysNothing(t *testing.T) {
	f := &fakeJobs{ran: make(chan struct{}, 100), rep: tenancy.JobReport{Drafted: 2, Failures: 1, Reminders: 3}}
	logs := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	go runJobs(ctx, f, time.Hour, slog.New(slog.NewTextHandler(logs, nil)))
	waitRuns(t, f, 1)
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "the billing jobs ran") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	for _, want := range []string{"drafted=2", "failures=1", "reminders=3"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q in %s", want, logs.String())
		}
	}

	// An error that is only the console shutting down is not worth a line.
	g := &fakeJobs{ran: make(chan struct{}, 100), err: context.Canceled}
	logs2 := &syncBuf{}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	runJobs(ctx2, g, time.Hour, slog.New(slog.NewTextHandler(logs2, nil)))
	if logs2.String() != "" || g.count() != 1 {
		t.Errorf("a run cut short: runs %d, logs %q", g.count(), logs2.String())
	}
}

type fakeAlerts struct {
	mu   sync.Mutex
	runs int
	err  error
	ran  chan struct{}
}

func (f *fakeAlerts) RunAlerts(context.Context) (tenancy.AlertRun, error) {
	f.mu.Lock()
	f.runs++
	err := f.err
	f.mu.Unlock()
	select {
	case f.ran <- struct{}{}:
	default:
	}
	return tenancy.AlertRun{}, err
}

func (f *fakeAlerts) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.runs }

func TestTheAlertsAreReadAtOnceThenOnEveryTickAndStopWithTheConsole(t *testing.T) {
	f := &fakeAlerts{ran: make(chan struct{}, 100)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runAlerts(ctx, f, 5*time.Millisecond, slog.New(slog.NewTextHandler(&syncBuf{}, nil)))
		close(done)
	}()
	deadline := time.After(5 * time.Second)
	for f.count() < 3 {
		select {
		case <-f.ran:
		case <-deadline:
			t.Fatalf("only %d reads", f.count())
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the alerts did not stop with the console")
	}
	n := f.count()
	time.Sleep(30 * time.Millisecond)
	if f.count() != n {
		t.Error("the alerts kept being read after the console stopped")
	}
}

func TestAnAlertReadThatFailsIsLoggedAndTheNextOneTries(t *testing.T) {
	f := &fakeAlerts{ran: make(chan struct{}, 100), err: errors.New("the database is down")}
	logs := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runAlerts(ctx, f, 5*time.Millisecond, slog.New(slog.NewTextHandler(logs, nil)))
	deadline := time.After(5 * time.Second)
	for f.count() < 2 {
		select {
		case <-f.ran:
		case <-deadline:
			t.Fatalf("only %d reads", f.count())
		}
	}
	if !strings.Contains(logs.String(), "the alerts could not be read") || !strings.Contains(logs.String(), "the database is down") {
		t.Errorf("log: %s", logs.String())
	}
}
