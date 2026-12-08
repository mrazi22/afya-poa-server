package timers_test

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
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/platform/timers"
)

var t0 = time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)

type env struct {
	pool   *pgxpool.Pool
	schema string
	store  *timers.Store
	clock  *clock.Fake
	clinic ids.ID
}

// newEnv creates a throwaway schema holding the timer table (made by the library's own DDL) and a
// "fired" table that handlers write to, so tests can see whether a handler's writes were kept.
func newEnv(t *testing.T) *env {
	t.Helper()
	pool, schema := testkit.Postgres(t)
	ddl, err := timers.DDL(schema)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("apply the timer DDL: %v", err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE "%s".fired (timer_id uuid PRIMARY KEY, worker int)`, schema)); err != nil {
		t.Fatal(err)
	}
	store, err := timers.New(schema)
	if err != nil {
		t.Fatal(err)
	}
	return &env{pool: pool, schema: schema, store: store, clock: clock.NewFake(t0), clinic: ids.New()}
}

func (e *env) set(t *testing.T, subject ids.ID, kind string, due time.Time) {
	t.Helper()
	if err := e.store.Set(context.Background(), e.pool, timers.NewTimer{ClinicID: e.clinic, SubjectID: subject, Kind: kind, DueAt: due}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) runner(handlers map[string]timers.Handler) *timers.Runner {
	return &timers.Runner{
		Store: e.store, Pool: e.pool, Clock: e.clock, Handlers: handlers,
		Backoff: func(int) time.Duration { return time.Minute },
	}
}

func (e *env) count(t *testing.T, where string, args ...any) int {
	t.Helper()
	var n int
	q := fmt.Sprintf(`SELECT count(*) FROM "%s".timer WHERE %s`, e.schema, where)
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// record is a handler that remembers the timer and writes a row in the timer's transaction.
func (e *env) record(log *[]string, mu *sync.Mutex) timers.Handler {
	return func(ctx context.Context, tx pgx.Tx, tm timers.Timer) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO "%s".fired (timer_id) VALUES ($1)`, e.schema), tm.ID); err != nil {
			return err
		}
		mu.Lock()
		*log = append(*log, tm.Kind)
		mu.Unlock()
		return nil
	}
}

func TestDueTimersFireOnceAndInOrder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, b, c := ids.New(), ids.New(), ids.New()
	e.set(t, c, "THIRD", t0.Add(3*time.Hour))
	e.set(t, a, "FIRST", t0.Add(1*time.Hour))
	e.set(t, b, "SECOND", t0.Add(2*time.Hour))
	e.set(t, ids.New(), "LATER", t0.Add(24*time.Hour))

	var log []string
	var mu sync.Mutex
	h := e.record(&log, &mu)
	r := e.runner(map[string]timers.Handler{"FIRST": h, "SECOND": h, "THIRD": h, "LATER": h})

	if n, err := r.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("nothing is due yet: fired %d, err %v", n, err)
	}
	// The server was "down" until 5 hours later: everything overdue fires, oldest first.
	e.clock.Advance(5 * time.Hour)
	n, err := r.RunOnce(ctx)
	if err != nil || n != 3 {
		t.Fatalf("fired %d, err %v; want 3", n, err)
	}
	if fmt.Sprint(log) != "[FIRST SECOND THIRD]" {
		t.Errorf("order = %v", log)
	}
	if n, _ := r.RunOnce(ctx); n != 0 {
		t.Errorf("a second pass fired %d timers again", n)
	}
	if got := e.count(t, `status = 'FIRED'`); got != 3 {
		t.Errorf("%d timers are FIRED, want 3", got)
	}
	if got := e.count(t, `status = 'PENDING'`); got != 1 {
		t.Errorf("%d timers are PENDING, want 1 (LATER)", got)
	}
}

func TestSettingATimerAgainMovesIt(t *testing.T) {
	e := newEnv(t)
	subject := ids.New()
	e.set(t, subject, "DRAFT_IDLE", t0.Add(14*24*time.Hour))
	e.set(t, subject, "DRAFT_IDLE", t0.Add(15*24*time.Hour)) // the patient was active again

	if got := e.count(t, `status = 'PENDING'`); got != 1 {
		t.Fatalf("%d pending timers, want 1", got)
	}
	if got := e.count(t, `due_at = $1`, t0.Add(15*24*time.Hour)); got != 1 {
		t.Error("the pending timer was not moved to the new due time")
	}
	// A different kind for the same subject is a different timer.
	e.set(t, subject, "OTHER", t0)
	if got := e.count(t, `status = 'PENDING'`); got != 2 {
		t.Errorf("%d pending timers, want 2", got)
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	subject := ids.New()
	e.set(t, subject, "A", t0)
	e.set(t, subject, "B", t0)
	e.set(t, subject, "C", t0)

	if n, err := e.store.Cancel(ctx, e.pool, subject, "A", "B"); err != nil || n != 2 {
		t.Fatalf("Cancel(A, B) = %d, %v", n, err)
	}
	var log []string
	var mu sync.Mutex
	h := e.record(&log, &mu)
	r := e.runner(map[string]timers.Handler{"A": h, "B": h, "C": h})
	if n, _ := r.RunOnce(ctx); n != 1 || fmt.Sprint(log) != "[C]" {
		t.Errorf("fired %v, want only C", log)
	}

	e.set(t, subject, "D", t0)
	e.set(t, subject, "E", t0)
	if n, err := e.store.Cancel(ctx, e.pool, subject); err != nil || n != 2 {
		t.Errorf("Cancel(all) = %d, %v; want 2", n, err)
	}
	// A timer that was already cancelled can be set again.
	e.set(t, subject, "D", t0)
	if got := e.count(t, `status = 'PENDING'`); got != 1 {
		t.Errorf("%d pending, want 1", got)
	}
}

func TestATimerSetInARolledBackTransactionDoesNotExist(t *testing.T) {
	e := newEnv(t)
	boom := errors.New("boom")
	err := db.InTx(context.Background(), e.pool, func(tx pgx.Tx) error {
		if err := e.store.Set(context.Background(), tx, timers.NewTimer{ClinicID: e.clinic, SubjectID: ids.New(), Kind: "X", DueAt: t0}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got := e.count(t, `true`); got != 0 {
		t.Errorf("%d timers exist after the rollback", got)
	}
}

func TestAFailingHandlerIsUndoneRetriedAndEventuallyParked(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.set(t, ids.New(), "FLAKY", t0)

	failing := true
	calls := 0
	r := e.runner(map[string]timers.Handler{"FLAKY": func(ctx context.Context, tx pgx.Tx, tm timers.Timer) error {
		calls++
		// Write first, then fail: the write must disappear with the failure.
		if _, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO "%s".fired (timer_id) VALUES ($1)`, e.schema), tm.ID); err != nil {
			return err
		}
		if failing {
			return errors.New("patient record not found")
		}
		return nil
	}})
	r.MaxAttempts = 3

	if n, err := r.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("first pass: fired %d, err %v", n, err)
	}
	var attempts int
	var lastErr *string
	if err := e.pool.QueryRow(ctx, fmt.Sprintf(`SELECT attempts, last_error FROM "%s".timer`, e.schema)).Scan(&attempts, &lastErr); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || lastErr == nil || *lastErr != "patient record not found" {
		t.Errorf("attempts=%d last_error=%v", attempts, lastErr)
	}
	var kept int
	e.pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM "%s".fired`, e.schema)).Scan(&kept)
	if kept != 0 {
		t.Errorf("the failed handler's write was kept (%d rows)", kept)
	}

	// Not retried before its retry time.
	r.RunOnce(ctx)
	if calls != 1 {
		t.Errorf("handler called %d times before the retry time, want 1", calls)
	}
	// Retried after it, and fails again; then a third time, and it is parked.
	for i := 0; i < 2; i++ {
		e.clock.Advance(2 * time.Minute)
		r.RunOnce(ctx)
	}
	if calls != 3 {
		t.Fatalf("handler called %d times, want 3", calls)
	}
	e.clock.Advance(time.Hour)
	failing = false
	r.RunOnce(ctx)
	if calls != 3 {
		t.Errorf("a parked timer was tried again (%d calls)", calls)
	}
	if n, err := e.store.Stuck(ctx, e.pool, 3); err != nil || n != 1 {
		t.Errorf("Stuck = %d, %v; want 1", n, err)
	}
}

func TestAFailureThenSuccessFires(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.set(t, ids.New(), "FLAKY", t0)
	failing := true
	r := e.runner(map[string]timers.Handler{"FLAKY": func(context.Context, pgx.Tx, timers.Timer) error {
		if failing {
			return errors.New("not yet")
		}
		return nil
	}})
	r.RunOnce(ctx)
	failing = false
	e.clock.Advance(2 * time.Minute)
	if n, err := r.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("fired %d, err %v", n, err)
	}
	if got := e.count(t, `status = 'FIRED'`); got != 1 {
		t.Errorf("%d FIRED, want 1", got)
	}
}

func TestATimerWithNoHandlerCountsAsAFailure(t *testing.T) {
	e := newEnv(t)
	e.set(t, ids.New(), "MYSTERY", t0)
	r := e.runner(map[string]timers.Handler{})
	if n, err := r.RunOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("fired %d, err %v", n, err)
	}
	if got := e.count(t, `attempts = 1 AND last_error LIKE '%MYSTERY%'`); got != 1 {
		t.Error("the missing handler was not recorded as a failure")
	}
}

func TestLag(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if lag, err := e.store.Lag(ctx, e.pool, t0); err != nil || lag != 0 {
		t.Fatalf("no timers: lag %v, err %v", lag, err)
	}
	e.set(t, ids.New(), "A", t0.Add(-10*time.Minute))
	e.set(t, ids.New(), "B", t0.Add(-3*time.Minute))
	e.set(t, ids.New(), "C", t0.Add(time.Hour))
	if lag, err := e.store.Lag(ctx, e.pool, t0); err != nil || lag != 10*time.Minute {
		t.Errorf("lag = %v, err %v; want 10m", lag, err)
	}
}

func TestThreeRunnersAndAThousandTimersEachFireOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const total = 1000

	// Insert in one go; 1,000 timers due at slightly different times.
	batch := &pgx.Batch{}
	for i := 0; i < total; i++ {
		batch.Queue(fmt.Sprintf(`INSERT INTO "%s".timer (id, clinic_id, subject_id, kind, due_at) VALUES ($1, $2, $3, 'TICK', $4)`, e.schema),
			ids.New(), e.clinic, ids.New(), t0.Add(time.Duration(i)*time.Second))
	}
	if err := e.pool.SendBatch(ctx, batch).Close(); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(2 * time.Hour) // all of them are due

	var wg sync.WaitGroup
	for worker := 1; worker <= 3; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := e.runner(map[string]timers.Handler{"TICK": func(ctx context.Context, tx pgx.Tx, tm timers.Timer) error {
				// The primary key on timer_id makes a second firing of the same timer fail loudly.
				_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO "%s".fired (timer_id, worker) VALUES ($1, $2)`, e.schema), tm.ID, worker)
				return err
			}})
			for {
				n, err := r.RunOnce(ctx)
				if err != nil {
					t.Errorf("worker %d: %v", worker, err)
					return
				}
				if n == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()

	if got := e.count(t, `status = 'FIRED' AND attempts = 0`); got != total {
		t.Errorf("%d timers fired cleanly, want %d", got, total)
	}
	var fired, workers int
	e.pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*), count(DISTINCT worker) FROM "%s".fired`, e.schema)).Scan(&fired, &workers)
	if fired != total {
		t.Errorf("%d handler runs, want %d", fired, total)
	}
	if workers < 2 {
		t.Logf("only %d worker(s) did any work; the claim lock was not really exercised", workers)
	}
}

func TestSchemaNamesAreChecked(t *testing.T) {
	for _, bad := range []string{"", "Bad", `a"; drop table x; --`, "1a"} {
		if _, err := timers.New(bad); err == nil {
			t.Errorf("New(%q) should fail", bad)
		}
		if _, err := timers.DDL(bad); err == nil {
			t.Errorf("DDL(%q) should fail", bad)
		}
	}
}
