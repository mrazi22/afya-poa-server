package rabbit_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/inbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/rabbit"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

// names gives every test its own event types and queue, because the broker is shared.
type names struct{ prefix string }

func newNames() names { return names{prefix: fmt.Sprintf("zt%d", time.Now().UnixNano())} }

func (n names) event(word string) string { return n.prefix + "." + word + ".happened" }
func (n names) queue() string            { return n.prefix + ".queue" }

type env struct {
	conn *amqp.Connection
	url  string
	n    names
	pub  *rabbit.Publisher
}

func newEnv(t *testing.T) *env {
	t.Helper()
	conn, url := testkit.RabbitMQ(t)
	e := &env{conn: conn, url: url, n: newNames(), pub: rabbit.NewPublisher(url)}
	t.Cleanup(func() {
		_ = e.pub.Close()
		if ch, err := conn.Channel(); err == nil {
			_, _ = ch.QueueDelete(e.n.queue(), false, false, false)
			_ = ch.Close()
		}
	})
	return e
}

// start runs a subscription until the test ends.
func (e *env) start(t *testing.T, s rabbit.Subscription) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.Queue = e.n.queue()
	if s.Backoff == nil {
		s.Backoff = func(int) time.Duration { return time.Millisecond }
	}
	done, err := rabbit.Start(ctx, e.conn, s)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("consumer stopped with: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("consumer did not stop after its context was cancelled")
		}
	})
}

func message(typ string, payload string) outbox.Message {
	return outbox.Message{ID: ids.New(), ClinicID: ids.New(), Type: typ, Payload: []byte(payload), OccurredAt: time.Now().UTC()}
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func TestAMessageArrivesIntact(t *testing.T) {
	e := newEnv(t)
	got := make(chan outbox.Message, 1)
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("a")}, Handler: func(_ context.Context, m outbox.Message) error {
		got <- m
		return nil
	}})

	sent := message(e.n.event("a"), `{"consult_id":"c-1","amount_minor":150000}`)
	sent.OccurredAt = time.Date(2026, 12, 8, 9, 30, 15, 123456789, time.UTC) // sub-second precision must survive
	if err := e.pub.Publish(context.Background(), sent); err != nil {
		t.Fatal(err)
	}
	m := receive(t, got, "the event")
	if m.ID != sent.ID || m.ClinicID != sent.ClinicID || m.Type != sent.Type || !m.OccurredAt.Equal(sent.OccurredAt) {
		t.Errorf("got %+v, sent %+v", m, sent)
	}
	var a, b any
	if json.Unmarshal(m.Payload, &a) != nil || json.Unmarshal(sent.Payload, &b) != nil || fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("payload %s, sent %s", m.Payload, sent.Payload)
	}
}

func TestOnlySubscribedEventsAreDelivered(t *testing.T) {
	e := newEnv(t)
	got := make(chan outbox.Message, 4)
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("wanted")}, Handler: func(_ context.Context, m outbox.Message) error {
		got <- m
		return nil
	}})
	ignored := message(e.n.event("ignored"), `{}`)
	wanted := message(e.n.event("wanted"), `{}`)
	for _, m := range []outbox.Message{ignored, wanted} {
		if err := e.pub.Publish(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	if m := receive(t, got, "the wanted event"); m.ID != wanted.ID {
		t.Errorf("received %s, want the wanted event", m.Type)
	}
	select {
	case m := <-got:
		t.Errorf("also received %s", m.Type)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestAFailingHandlerGetsTheEventAgainUntilItWorks(t *testing.T) {
	e := newEnv(t)
	var calls atomic.Int32
	ok := make(chan struct{}, 1)
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("flaky")}, Handler: func(_ context.Context, m outbox.Message) error {
		if calls.Add(1) < 3 {
			return errors.New("not ready")
		}
		ok <- struct{}{}
		return nil
	}})
	if err := e.pub.Publish(context.Background(), message(e.n.event("flaky"), `{}`)); err != nil {
		t.Fatal(err)
	}
	receive(t, ok, "the third delivery")

	// Once acknowledged the queue is empty.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ch, _ := e.conn.Channel()
		q, err := ch.QueueInspect(e.n.queue())
		_ = ch.Close()
		if err == nil && q.Messages == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue still holds %d messages (err %v)", q.Messages, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if calls.Load() != 3 {
		t.Errorf("handler called %d times, want 3", calls.Load())
	}
}

// deadLetters captures what reaches the dead-letter exchange during a test. The real dead-letter
// queue is shared and these tests put events in it on purpose, so it is emptied afterwards: do not
// run this package's tests against a broker whose dead-letter queue holds events you want to keep.
func (e *env) deadLetters(t *testing.T) <-chan amqp.Delivery {
	t.Helper()
	ch, err := e.conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	if err := rabbit.Declare(ch); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ch.QueuePurge(rabbit.DeadQueue, false) })
	q, err := ch.QueueDeclare("", false, true, true, false, nil) // private, deleted when we leave
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.QueueBind(q.Name, "", rabbit.DeadExchange, false, nil); err != nil {
		t.Fatal(err)
	}
	ds, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func waitForDead(t *testing.T, ds <-chan amqp.Delivery, id ids.ID) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case d := <-ds:
			if d.MessageId == id.String() {
				return
			}
		case <-deadline:
			t.Fatalf("event %s never reached the dead-letter queue", id)
		}
	}
}

func TestAnEventThatKeepsFailingEndsInTheDeadLetterQueue(t *testing.T) {
	e := newEnv(t)
	dead := e.deadLetters(t)
	var calls atomic.Int32
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("poison")}, Retries: 2, Handler: func(context.Context, outbox.Message) error {
		calls.Add(1)
		return errors.New("always fails")
	}})
	m := message(e.n.event("poison"), `{}`)
	if err := e.pub.Publish(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	waitForDead(t, dead, m.ID)
	if calls.Load() != 3 {
		t.Errorf("handler called %d times, want 3 (the first try and 2 retries)", calls.Load())
	}
}

func TestAnUnreadableEventIsDeadLetteredAtOnce(t *testing.T) {
	e := newEnv(t)
	dead := e.deadLetters(t)
	var calls atomic.Int32
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("garbled")}, Handler: func(context.Context, outbox.Message) error {
		calls.Add(1)
		return nil
	}})

	ch, err := e.conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if err := ch.PublishWithContext(context.Background(), rabbit.Exchange, e.n.event("garbled"), false, false,
		amqp.Publishing{MessageId: "not-a-uuid", Body: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(15 * time.Second)
	select {
	case d := <-dead:
		if d.MessageId != "not-a-uuid" {
			t.Errorf("dead-lettered %q", d.MessageId)
		}
	case <-deadline:
		t.Fatal("the unreadable event never reached the dead-letter queue")
	}
	if calls.Load() != 0 {
		t.Errorf("the handler saw an unreadable event %d times", calls.Load())
	}
}

func TestPublishingToAnUnreachableBrokerReportsUnavailable(t *testing.T) {
	// No broker is needed: this address refuses connections.
	p := rabbit.NewPublisher("amqp://nobody:nothing@127.0.0.1:1/")
	err := p.Publish(context.Background(), message("a.b", `{}`))
	if !errors.Is(err, outbox.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestBadSubscriptionsAreRefused(t *testing.T) {
	conn, _ := testkit.RabbitMQ(t)
	ok := func(context.Context, outbox.Message) error { return nil }
	for name, s := range map[string]rabbit.Subscription{
		"no queue name":   {Keys: []string{"a.b"}, Handler: ok},
		"capital letters": {Queue: "Module.Consumer", Keys: []string{"a.b"}, Handler: ok},
		"one word":        {Queue: "consumer", Keys: []string{"a.b"}, Handler: ok},
		"no keys":         {Queue: "mod.consumer", Handler: ok},
		"no handler":      {Queue: "mod.consumer", Keys: []string{"a.b"}},
	} {
		if _, err := rabbit.Start(context.Background(), conn, s); err == nil {
			t.Errorf("%s: Start should fail", name)
		}
	}
}

// The whole path: an event written in a transaction reaches another module's handler once, even
// when the broker delivers it twice.
func TestFromTransactionToHandlerExactlyOnceEffect(t *testing.T) {
	e := newEnv(t)
	pool, schema := testkit.Postgres(t)
	ctx := context.Background()

	for _, ddl := range []func(string) (string, error){outbox.DDL, inbox.DDL} {
		sql, err := ddl(schema)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE "%s".effects (event_id uuid)`, schema)); err != nil {
		t.Fatal(err)
	}
	clk := clock.System{}
	writer, err := outbox.NewWriter(schema, clk)
	if err != nil {
		t.Fatal(err)
	}
	seen, err := inbox.New(schema)
	if err != nil {
		t.Fatal(err)
	}

	var handled atomic.Int32
	applied := make(chan struct{}, 4)
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("paid")}, Handler: func(ctx context.Context, m outbox.Message) error {
		handled.Add(1)
		defer func() { applied <- struct{}{} }()
		return seen.Handle(ctx, pool, "effects", m.ID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO "%s".effects (event_id) VALUES ($1)`, schema), m.ID)
			return err
		})
	}})

	// The producing side: a state change and its event, in one transaction.
	var id ids.ID
	if err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		var err error
		id, err = writer.Add(ctx, tx, outbox.Event{ClinicID: ids.New(), Type: e.n.event("paid"), Payload: map[string]string{"payment_id": ids.New().String()}})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	relay := &outbox.Relay{Pool: pool, Schemas: []string{schema}, Publisher: e.pub, Clock: clk}
	if n, err := relay.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("relay published %d, err %v", n, err)
	}
	receive(t, applied, "the first delivery")

	// Pretend the relay crashed before it recorded the publish: the event goes out a second time.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE "%s".outbox SET published_at = NULL WHERE id = $1`, schema), id); err != nil {
		t.Fatal(err)
	}
	if n, err := relay.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("relay published %d, err %v on the second run", n, err)
	}
	receive(t, applied, "the second delivery")

	var effects int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM "%s".effects`, schema)).Scan(&effects); err != nil {
		t.Fatal(err)
	}
	if handled.Load() != 2 || effects != 1 {
		t.Errorf("handler ran %d times with %d effects; want 2 deliveries and 1 effect", handled.Load(), effects)
	}
}

func TestSeveralWorkersHandleEventsAtOnce(t *testing.T) {
	e := newEnv(t)
	var running, peak atomic.Int32
	var wg sync.WaitGroup
	wg.Add(4)
	e.start(t, rabbit.Subscription{Keys: []string{e.n.event("busy")}, Workers: 4, Handler: func(context.Context, outbox.Message) error {
		defer wg.Done()
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(300 * time.Millisecond)
		running.Add(-1)
		return nil
	}})
	for i := 0; i < 4; i++ {
		if err := e.pub.Publish(context.Background(), message(e.n.event("busy"), `{}`)); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	receive(t, done, "all four events")
	if peak.Load() < 2 {
		t.Errorf("never more than %d handler(s) at once with 4 workers", peak.Load())
	}
}
