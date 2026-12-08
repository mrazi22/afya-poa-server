package rabbit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
)

// attemptHeader counts how many times handling an event has failed. The broker's own redelivery
// count is not used: RabbitMQ does not count a basic.nack with requeue against a delivery limit,
// so a failing event would loop forever.
const attemptHeader = "afya-failures"

// Subscription says which events a handler wants and what to do when it fails.
type Subscription struct {
	// Queue is this consumer's queue, named module.consumer, for example "consultation.payments".
	Queue string
	// Keys are the event types to receive, for example "payment.confirmed"; "payment.*" matches
	// one more word and "payment.#" any number of words.
	Keys []string
	// Handler applies one event. Make it idempotent: wrap the work in inbox.Handle, which also
	// makes the handler's writes and the "seen" record commit together. An error means "try this
	// event again later".
	Handler func(ctx context.Context, m outbox.Message) error

	// Workers is how many events are handled at once (default 1).
	Workers int
	// Retries is how many times a failed event is tried again before it is moved to the
	// dead-letter queue (default 4, so five tries in all).
	Retries int
	// Backoff is how long to wait after the nth failure of an event before trying it again
	// (default 1 second doubling, up to 30 seconds). The worker waits, so keep it short.
	Backoff func(failures int) time.Duration
	Logger  *slog.Logger
}

var queueName = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

func (s *Subscription) backoff(failures int) time.Duration {
	if s.Backoff != nil {
		return s.Backoff(failures)
	}
	return min(time.Second<<min(failures-1, 5), 30*time.Second)
}

func (s *Subscription) retries() int {
	if s.Retries > 0 {
		return s.Retries
	}
	return 4
}

// consumer is one running subscription.
type consumer struct {
	s   Subscription
	log *slog.Logger

	retryMu sync.Mutex
	retryCh *amqp.Channel // in confirm mode; used only to put a failed event back on the queue
}

// Start declares the consumer's queue and bindings, begins handling events and returns once the
// consumer is running, so a caller that publishes afterwards cannot miss its own events. The
// returned channel receives one value when the consumer stops: nil after ctx is cancelled, or an
// error if the connection was lost, in which case the caller reconnects and starts again.
//
// When the handler fails, the event is put back on this consumer's queue after a backoff with its
// failure count raised, and after Retries retries it goes to the dead-letter queue (DeadQueue).
// An event that cannot even be read goes there at once. Delivery is at least once.
//
// Events published before a consumer's queue first exists are not delivered to it (that is how a
// topic exchange works), so start consumers when deploying, before the producers they listen to
// are busy.
func Start(ctx context.Context, conn *amqp.Connection, s Subscription) (<-chan error, error) {
	if !queueName.MatchString(s.Queue) {
		return nil, fmt.Errorf("rabbit: queue name %q should be module.consumer in lower case", s.Queue)
	}
	if len(s.Keys) == 0 || s.Handler == nil {
		return nil, errors.New("rabbit: a subscription needs at least one key and a handler")
	}
	workers := max(s.Workers, 1)
	c := &consumer{s: s, log: s.Logger}
	if c.log == nil {
		c.log = slog.Default()
	}

	ch, err := conn.Channel()
	if err != nil {
		return nil, fmt.Errorf("rabbit: open channel: %w", err)
	}
	retryCh, err := conn.Channel()
	if err != nil {
		_ = ch.Close()
		return nil, fmt.Errorf("rabbit: open channel: %w", err)
	}
	c.retryCh = retryCh
	fail := func(err error) (<-chan error, error) {
		_ = ch.Close()
		_ = retryCh.Close()
		return nil, err
	}

	if err := retryCh.Confirm(false); err != nil {
		return fail(fmt.Errorf("rabbit: confirm mode: %w", err))
	}
	if err := Declare(ch); err != nil {
		return fail(err)
	}
	if _, err := ch.QueueDeclare(s.Queue, true, false, false, false, amqp.Table{"x-dead-letter-exchange": DeadExchange}); err != nil {
		return fail(fmt.Errorf("rabbit: declare queue %s: %w", s.Queue, err))
	}
	for _, key := range s.Keys {
		if err := ch.QueueBind(s.Queue, key, Exchange, false, nil); err != nil {
			return fail(fmt.Errorf("rabbit: bind %s to %s: %w", s.Queue, key, err))
		}
	}
	if err := ch.Qos(workers, 0, false); err != nil {
		return fail(fmt.Errorf("rabbit: set prefetch: %w", err))
	}
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	deliveries, err := ch.ConsumeWithContext(ctx, s.Queue, "", false, false, false, false, nil)
	if err != nil {
		return fail(fmt.Errorf("rabbit: consume %s: %w", s.Queue, err))
	}

	done := make(chan error, 1)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range deliveries {
				c.process(ctx, d)
			}
		}()
	}
	go func() {
		wg.Wait() // the deliveries channel closes when ctx is cancelled or the connection drops
		var result error
		if ctx.Err() == nil {
			result = fmt.Errorf("rabbit: consumer %s stopped", s.Queue)
			select {
			case e := <-closed:
				if e != nil {
					result = fmt.Errorf("rabbit: consumer %s lost its connection: %w", s.Queue, e)
				}
			default:
			}
		}
		_ = ch.Close()
		_ = retryCh.Close()
		done <- result
	}()
	return done, nil
}

func (c *consumer) process(ctx context.Context, d amqp.Delivery) {
	m, err := decode(d)
	if err != nil {
		c.log.Error("rabbit: unreadable event, dead-lettering it", "queue", c.s.Queue, "error", err)
		_ = d.Nack(false, false)
		return
	}
	herr := c.s.Handler(ctx, m)
	if herr == nil {
		_ = d.Ack(false)
		return
	}

	failures := 1
	if n, ok := d.Headers[attemptHeader].(int64); ok {
		failures = int(n) + 1
	}
	c.log.Warn("rabbit: handler failed", "queue", c.s.Queue, "event", m.ID.String(), "type", m.Type, "failures", failures, "error", herr)
	if failures > c.s.retries() {
		c.log.Error("rabbit: giving up on an event, moving it to the dead-letter queue", "queue", c.s.Queue, "event", m.ID.String(), "type", m.Type)
		_ = d.Nack(false, false)
		return
	}
	select {
	case <-ctx.Done():
		_ = d.Nack(false, true) // shutting down: leave it for the next start
		return
	case <-time.After(c.s.backoff(failures)):
	}
	if err := c.putBack(ctx, d, failures); err != nil {
		c.log.Warn("rabbit: could not put the event back, requeueing it as it was", "queue", c.s.Queue, "event", m.ID.String(), "error", err)
		_ = d.Nack(false, true)
		return
	}
	_ = d.Ack(false) // only after the copy is safely on the queue
}

// putBack publishes a copy of the delivery to this consumer's own queue, with the failure count
// raised, and waits for the broker to confirm it.
func (c *consumer) putBack(ctx context.Context, d amqp.Delivery, failures int) error {
	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	headers[attemptHeader] = int64(failures)

	c.retryMu.Lock()
	defer c.retryMu.Unlock()
	// The default exchange delivers to the queue named by the routing key, and to no other queue.
	conf, err := c.retryCh.PublishWithDeferredConfirmWithContext(ctx, "", c.s.Queue, false, false, amqp.Publishing{
		ContentType: d.ContentType, DeliveryMode: amqp.Persistent, MessageId: d.MessageId,
		Type: d.Type, Timestamp: d.Timestamp, Headers: headers, Body: d.Body,
	})
	if err != nil {
		return err
	}
	acked, err := conf.WaitContext(ctx)
	if err != nil {
		return err
	}
	if !acked {
		return errors.New("the broker did not accept the copy")
	}
	return nil
}

func decode(d amqp.Delivery) (outbox.Message, error) {
	id, err := ids.Parse(d.MessageId)
	if err != nil {
		return outbox.Message{}, fmt.Errorf("message id: %w", err)
	}
	clinicText, _ := d.Headers["clinic_id"].(string)
	clinic, err := ids.Parse(clinicText)
	if err != nil {
		return outbox.Message{}, fmt.Errorf("clinic_id header: %w", err)
	}
	occurredText, _ := d.Headers["occurred_at"].(string)
	occurred, err := time.Parse(time.RFC3339Nano, occurredText)
	if err != nil {
		occurred = d.Timestamp.UTC() // an older publisher without the precise header
	}
	typ := d.Type // the routing key of a put-back copy is the queue name, so the type travels as a property
	if typ == "" {
		typ = d.RoutingKey
	}
	return outbox.Message{ID: id, ClinicID: clinic, Type: typ, Payload: d.Body, OccurredAt: occurred}, nil
}
