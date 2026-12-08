package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/inbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

type env struct {
	pool   *pgxpool.Pool
	schema string
	inbox  *inbox.Inbox
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, schema := testkit.Postgres(t)
	ddl, err := inbox.DDL(schema)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("apply the inbox DDL: %v", err)
	}
	// "effects" stands for whatever the handler changes in its module.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE "%s".effects (event_id uuid, note text)`, schema)); err != nil {
		t.Fatal(err)
	}
	in, err := inbox.New(schema)
	if err != nil {
		t.Fatal(err)
	}
	return &env{pool: pool, schema: schema, inbox: in}
}

func (e *env) effects(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), fmt.Sprintf(`SELECT count(*) FROM "%s".effects`, e.schema)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) apply(id ids.ID) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), fmt.Sprintf(`INSERT INTO "%s".effects (event_id, note) VALUES ($1, 'applied')`, e.schema), id)
		return err
	}
}

func TestOnceIsTrueOnlyTheFirstTimePerConsumer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := ids.New()
	for i, want := range []bool{true, false, false} {
		got, err := e.inbox.Once(ctx, e.pool, id, "payments")
		if err != nil || got != want {
			t.Fatalf("call %d: Once = %v, %v; want %v", i+1, got, err, want)
		}
	}
	// Another handler of the same module hears the same event separately.
	if got, err := e.inbox.Once(ctx, e.pool, id, "reminders"); err != nil || !got {
		t.Errorf("a second consumer: Once = %v, %v; want true", got, err)
	}
	// And another event is new.
	if got, err := e.inbox.Once(ctx, e.pool, ids.New(), "payments"); err != nil || !got {
		t.Errorf("a different event: Once = %v, %v; want true", got, err)
	}
}

func TestHandleAppliesADuplicateEventOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := ids.New()
	for i := 0; i < 3; i++ {
		if err := e.inbox.Handle(ctx, e.pool, "payments", id, e.apply(id)); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.effects(t); got != 1 {
		t.Errorf("the event was applied %d times, want 1", got)
	}
}

func TestAFailedHandlerLeavesNoTraceSoTheRedeliveryIsApplied(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := ids.New()
	boom := errors.New("boom")

	err := e.inbox.Handle(ctx, e.pool, "payments", id, func(tx pgx.Tx) error {
		if err := e.apply(id)(tx); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	if got := e.effects(t); got != 0 {
		t.Fatalf("%d effects survived the failure", got)
	}
	// The broker redelivers; this time the handler works.
	if err := e.inbox.Handle(ctx, e.pool, "payments", id, e.apply(id)); err != nil {
		t.Fatal(err)
	}
	if got := e.effects(t); got != 1 {
		t.Errorf("%d effects after the redelivery, want 1", got)
	}
}

func TestTenSimultaneousDeliveriesApplyOnce(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id := ids.New()
	var applied atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := e.inbox.Handle(ctx, e.pool, "payments", id, func(tx pgx.Tx) error {
				applied.Add(1)
				return e.apply(id)(tx)
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if applied.Load() != 1 || e.effects(t) != 1 {
		t.Errorf("applied %d times with %d effects, want 1 and 1", applied.Load(), e.effects(t))
	}
}

func TestPurgeForgetsOldEventsOnly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	old, recent := ids.New(), ids.New()
	if _, err := e.pool.Exec(ctx, fmt.Sprintf(`INSERT INTO "%s".inbox (event_id, consumer, received_at) VALUES ($1, 'c', now() - interval '40 days')`, e.schema), old); err != nil {
		t.Fatal(err)
	}
	if _, err := e.inbox.Once(ctx, e.pool, recent, "c"); err != nil {
		t.Fatal(err)
	}
	n, err := e.inbox.Purge(ctx, e.pool, time.Now().Add(-30*24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("Purge = %d, %v; want 1", n, err)
	}
	if first, _ := e.inbox.Once(ctx, e.pool, old, "c"); !first {
		t.Error("the purged event should be new again")
	}
	if first, _ := e.inbox.Once(ctx, e.pool, recent, "c"); first {
		t.Error("the recent event should still be remembered")
	}
}

func TestSchemaNamesAreChecked(t *testing.T) {
	for _, bad := range []string{"", "Bad", `a"; drop table x; --`} {
		if _, err := inbox.New(bad); err == nil {
			t.Errorf("New(%q) should fail", bad)
		}
		if _, err := inbox.DDL(bad); err == nil {
			t.Errorf("DDL(%q) should fail", bad)
		}
	}
}
