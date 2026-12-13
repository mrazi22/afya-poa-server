package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

var t0 = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

// fakePublisher stands in for RabbitMQ. It can be told to refuse certain event types or to be down.
type fakePublisher struct {
	mu     sync.Mutex
	counts map[ids.ID]int
	order  []string
	refuse map[string]error // by event type
	down   bool
	calls  int
}

func newFake() *fakePublisher {
	return &fakePublisher{counts: map[ids.ID]int{}, refuse: map[string]error{}}
}

func (f *fakePublisher) Publish(_ context.Context, m outbox.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.down {
		return fmt.Errorf("%w: connection refused", outbox.ErrUnavailable)
	}
	if err := f.refuse[m.Type]; err != nil {
		return err
	}
	f.counts[m.ID]++
	f.order = append(f.order, m.Type)
	return nil
}

func (f *fakePublisher) setDown(v bool) { f.mu.Lock(); f.down = v; f.mu.Unlock() }

type env struct {
	pool   *pgxpool.Pool
	schema string
	writer *outbox.Writer
	clock  *clock.Fake
	pub    *fakePublisher
	clinic ids.ID
}

func applyDDL(t *testing.T, pool *pgxpool.Pool, schema string) *outbox.Writer {
	t.Helper()
	ddl, err := outbox.DDL(schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), ddl); err != nil {
		t.Fatalf("apply the outbox DDL: %v", err)
	}
	return nil
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, schema := testkit.Postgres(t)
	applyDDL(t, pool, schema)
	clk := clock.NewFake(t0)
	w, err := outbox.NewWriter(schema, clk)
	if err != nil {
		t.Fatal(err)
	}
	return &env{pool: pool, schema: schema, writer: w, clock: clk, pub: newFake(), clinic: ids.New()}
}

func (e *env) add(t *testing.T, typ string) ids.ID {
	t.Helper()
	id, err := e.writer.Add(context.Background(), e.pool, outbox.Event{ClinicID: e.clinic, Type: typ, Payload: map[string]string{"consult_id": ids.New().String()}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *env) relay(schemas ...string) *outbox.Relay {
	if len(schemas) == 0 {
		schemas = []string{e.schema}
	}
	return &outbox.Relay{
		Pool: e.pool, Schemas: schemas, Publisher: e.pub, Clock: e.clock,
		MaxAttempts: 3, Backoff: func(int) time.Duration { return time.Minute },
	}
}

func (e *env) count(t *testing.T, where string) int {
	t.Helper()
	var n int
	q := fmt.Sprintf(`SELECT count(*) FROM "%s".outbox WHERE %s`, e.schema, where)
	if err := e.pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddIsPartOfTheCallersTransaction(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	boom := errors.New("boom")

	err := db.InTx(ctx, e.pool, func(tx pgx.Tx) error {
		if _, err := e.writer.Add(ctx, tx, outbox.Event{ClinicID: e.clinic, Type: "payment.confirmed"}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got := e.count(t, `true`); got != 0 {
		t.Errorf("%d events exist after the rollback, want 0", got)
	}

	if err := db.InTx(ctx, e.pool, func(tx pgx.Tx) error {
		_, err := e.writer.Add(ctx, tx, outbox.Event{ClinicID: e.clinic, Type: "payment.confirmed"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, `true`); got != 1 {
		t.Errorf("%d events after the commit, want 1", got)
	}
}

func TestAddRefusesBadEvents(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cases := map[string]outbox.Event{
		"no clinic":             {Type: "payment.confirmed"},
		"platform and a clinic": {ClinicID: e.clinic, Platform: true, Type: "content.released"},
		"no type":               {ClinicID: e.clinic},
		"one word":              {ClinicID: e.clinic, Type: "confirmed"},
		"capital letters":       {ClinicID: e.clinic, Type: "Payment.Confirmed"},
		"spaces":                {ClinicID: e.clinic, Type: "payment confirmed"},
		"wildcard":              {ClinicID: e.clinic, Type: "payment.*"},
		"payload too big":       {ClinicID: e.clinic, Type: "report.finalised", Payload: map[string]string{"text": string(make([]byte, outbox.MaxPayloadBytes))}},
		"payload not JSON":      {ClinicID: e.clinic, Type: "report.finalised", Payload: make(chan int)},
	}
	for name, ev := range cases {
		if _, err := e.writer.Add(ctx, e.pool, ev); err == nil {
			t.Errorf("%s: Add should fail", name)
		}
	}
	if got := e.count(t, `true`); got != 0 {
		t.Errorf("%d events were stored despite the errors", got)
	}
}

func TestRelayPublishesEverythingOnceAndInOrder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.add(t, "a.first")
	e.clock.Advance(time.Second)
	e.add(t, "a.second")
	e.clock.Advance(time.Second)
	e.add(t, "a.third")

	r := e.relay()
	r.BatchSize = 2 // forces two batches
	n, err := r.RunOnce(ctx)
	if err != nil || n != 3 {
		t.Fatalf("published %d, err %v; want 3", n, err)
	}
	if fmt.Sprint(e.pub.order) != "[a.first a.second a.third]" {
		t.Errorf("order = %v", e.pub.order)
	}
	if n, _ := r.RunOnce(ctx); n != 0 {
		t.Errorf("a second pass published %d events again", n)
	}
	if got := e.count(t, `published_at IS NOT NULL`); got != 3 {
		t.Errorf("%d events marked published, want 3", got)
	}
}

func TestARefusedEventIsRetriedThenParkedAndTheRestAreNotHeldUp(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.pub.refuse["bad.event"] = errors.New("exchange refused the message")
	bad := e.add(t, "bad.event")
	e.add(t, "good.event")

	r := e.relay() // MaxAttempts 3, retry after one minute
	if n, err := r.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("first pass published %d, err %v; want the good event only", n, err)
	}
	callsAfterFirst := e.pub.calls

	r.RunOnce(ctx) // too early: not retried before its retry time
	if e.pub.calls != callsAfterFirst {
		t.Error("the refused event was retried before its retry time")
	}
	for i := 0; i < 2; i++ {
		e.clock.Advance(2 * time.Minute)
		r.RunOnce(ctx)
	}
	var attempts int
	var deadAt *time.Time
	var lastErr string
	if err := e.pool.QueryRow(ctx, fmt.Sprintf(`SELECT attempts, dead_at, last_error FROM "%s".outbox WHERE id = $1`, e.schema), bad).Scan(&attempts, &deadAt, &lastErr); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 || deadAt == nil || lastErr != "exchange refused the message" {
		t.Errorf("attempts=%d dead_at=%v last_error=%q; want 3, set, the refusal", attempts, deadAt, lastErr)
	}

	callsBefore := e.pub.calls
	e.clock.Advance(time.Hour)
	r.RunOnce(ctx)
	if e.pub.calls != callsBefore {
		t.Error("a parked event was tried again")
	}
	st, err := e.writer.Stats(ctx, e.pool)
	if err != nil || st.Dead != 1 || st.Pending != 0 {
		t.Errorf("Stats = %+v, %v; want 1 dead and 0 pending", st, err)
	}
}

func TestAnUnavailableBrokerStopsTheRunAndNothingIsCountedAgainstTheEvents(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		e.add(t, "a.event")
	}
	r := e.relay()

	e.pub.setDown(true)
	for i := 0; i < 10; i++ { // far more passes than MaxAttempts
		e.clock.Advance(time.Hour)
		n, err := r.RunOnce(ctx)
		if n != 0 || !errors.Is(err, outbox.ErrUnavailable) {
			t.Fatalf("pass %d: published %d, err %v; want 0 and ErrUnavailable", i, n, err)
		}
	}
	if got := e.count(t, `attempts > 0 OR dead_at IS NOT NULL`); got != 0 {
		t.Errorf("%d events were charged for the outage", got)
	}

	e.pub.setDown(false)
	if n, err := r.RunOnce(ctx); err != nil || n != 5 {
		t.Errorf("after the outage: published %d, err %v; want 5", n, err)
	}
}

func TestTwoRelaysPublishEachEventOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const total = 500
	var all []ids.ID
	err := db.InTx(ctx, e.pool, func(tx pgx.Tx) error {
		for i := 0; i < total; i++ {
			id, err := e.writer.Add(ctx, tx, outbox.Event{ClinicID: e.clinic, Type: "load.test"})
			if err != nil {
				return err
			}
			all = append(all, id)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := e.relay()
			r.BatchSize = 25
			if _, err := r.RunOnce(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	for _, id := range all {
		if c := e.pub.counts[id]; c != 1 {
			t.Fatalf("event %s was published %d times, want 1", id, c)
		}
	}
	if got := e.count(t, `published_at IS NOT NULL`); got != total {
		t.Errorf("%d marked published, want %d", got, total)
	}
}

func TestOneRelayServesSeveralModules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// A second module's schema in the same database.
	_, other := testkit.Postgres(t)
	applyDDL(t, e.pool, other)
	w2, err := outbox.NewWriter(other, e.clock)
	if err != nil {
		t.Fatal(err)
	}
	e.add(t, "first.module")
	if _, err := w2.Add(ctx, e.pool, outbox.Event{ClinicID: e.clinic, Type: "second.module"}); err != nil {
		t.Fatal(err)
	}
	n, err := e.relay(e.schema, other).RunOnce(ctx)
	if err != nil || n != 2 {
		t.Fatalf("published %d, err %v; want 2", n, err)
	}
}

func TestStats(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if st, err := e.writer.Stats(ctx, e.pool); err != nil || st != (outbox.Stats{}) {
		t.Fatalf("empty outbox: %+v, %v", st, err)
	}
	e.add(t, "a.event")
	e.clock.Advance(90 * time.Second)
	e.add(t, "a.event")
	st, err := e.writer.Stats(ctx, e.pool)
	if err != nil || st.Pending != 2 || st.OldestPendingAge != 90*time.Second || st.Dead != 0 {
		t.Errorf("Stats = %+v, %v; want 2 pending, oldest 90s", st, err)
	}
}

func TestSchemaNamesAreChecked(t *testing.T) {
	for _, bad := range []string{"", "Bad", `a"; drop table x; --`} {
		if _, err := outbox.NewWriter(bad, clock.System{}); err == nil {
			t.Errorf("NewWriter(%q) should fail", bad)
		}
		if _, err := outbox.DDL(bad); err == nil {
			t.Errorf("DDL(%q) should fail", bad)
		}
	}
	r := &outbox.Relay{Schemas: []string{"Bad Name"}, Clock: clock.System{}}
	if _, err := r.RunOnce(context.Background()); err == nil {
		t.Error("a relay with a bad schema name should fail")
	}
}

func TestAPlatformEventHasNoClinicAndIsStoredWithTheNilId(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.writer.Add(ctx, e.pool, outbox.Event{Platform: true, Type: "content.released", Payload: map[string]string{"kind": "BASE_FORM"}}); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, `clinic_id = '00000000-0000-0000-0000-000000000000' AND type = 'content.released'`); got != 1 {
		t.Errorf("%d platform events, want 1", got)
	}
}
