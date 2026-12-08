package rabbit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
)

// Publisher sends outbox messages to RabbitMQ and implements outbox.Publisher. It connects on
// first use and reconnects by itself after the connection drops. Publish returns only after the
// broker has confirmed the message (publisher confirms).
type Publisher struct {
	url string

	mu   sync.Mutex
	conn *amqp.Connection
	ch   *amqp.Channel
}

// NewPublisher returns a publisher for the broker at url, for example amqp://user:pass@host:5672/.
// It does not connect until the first Publish.
func NewPublisher(url string) *Publisher { return &Publisher{url: url} }

// Close closes the connection. The publisher can still be used afterwards; it reconnects.
func (p *Publisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reset()
}

func (p *Publisher) reset() error {
	var err error
	if p.conn != nil && !p.conn.IsClosed() {
		err = p.conn.Close()
	}
	p.conn, p.ch = nil, nil
	return err
}

func (p *Publisher) ensure() error {
	if p.conn != nil && !p.conn.IsClosed() && p.ch != nil && !p.ch.IsClosed() {
		return nil
	}
	_ = p.reset()
	conn, err := amqp.DialConfig(p.url, amqp.Config{Dial: amqp.DefaultDial(10 * time.Second)})
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return err
	}
	if err := ch.Confirm(false); err != nil {
		_ = conn.Close()
		return err
	}
	if err := Declare(ch); err != nil {
		_ = conn.Close()
		return err
	}
	p.conn, p.ch = conn, ch
	return nil
}

func unavailable(err error) error { return fmt.Errorf("%w: %v", outbox.ErrUnavailable, err) }

// Publish sends one message and waits for the broker's confirmation.
func (p *Publisher) Publish(ctx context.Context, m outbox.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensure(); err != nil {
		return unavailable(err)
	}
	confirmation, err := p.ch.PublishWithDeferredConfirmWithContext(ctx, Exchange, m.Type, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    m.ID.String(),
		Type:         m.Type,
		Timestamp:    m.OccurredAt,
		Headers: amqp.Table{
			"clinic_id":   m.ClinicID.String(),
			"occurred_at": m.OccurredAt.UTC().Format(time.RFC3339Nano), // AMQP timestamps are whole seconds
		},
		Body: m.Payload,
	})
	if err != nil {
		_ = p.reset()
		return unavailable(err)
	}
	acked, err := confirmation.WaitContext(ctx)
	if err != nil {
		_ = p.reset() // the channel may be broken, or the confirmation may still arrive; start clean
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return unavailable(err)
	}
	if !acked {
		return errors.New("rabbit: the broker did not accept the message")
	}
	return nil
}

var _ outbox.Publisher = (*Publisher)(nil)
