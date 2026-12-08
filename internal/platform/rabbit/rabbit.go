package rabbit

import (
	"fmt"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	// Exchange is where every module's events are published. It is a durable topic exchange and the
	// routing key is the event type, so a consumer subscribes to "payment.confirmed" or "payment.*".
	Exchange = "afya.events"

	// DeadExchange receives events a consumer gave up on. It is a fanout exchange feeding DeadQueue.
	// Alert when DeadQueue is not empty: a person has to look at those events.
	DeadExchange = "afya.events.dead"
	DeadQueue    = "afya.events.dead"
)

// Declare creates the exchanges and the dead-letter queue if they are missing. It is safe to call
// again and again, and the publisher and every consumer call it, so start order does not matter.
func Declare(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare(Exchange, amqp.ExchangeTopic, true, false, false, false, nil); err != nil {
		return fmt.Errorf("rabbit: declare exchange %s: %w", Exchange, err)
	}
	if err := ch.ExchangeDeclare(DeadExchange, amqp.ExchangeFanout, true, false, false, false, nil); err != nil {
		return fmt.Errorf("rabbit: declare exchange %s: %w", DeadExchange, err)
	}
	if _, err := ch.QueueDeclare(DeadQueue, true, false, false, false, nil); err != nil {
		return fmt.Errorf("rabbit: declare queue %s: %w", DeadQueue, err)
	}
	if err := ch.QueueBind(DeadQueue, "", DeadExchange, false, nil); err != nil {
		return fmt.Errorf("rabbit: bind queue %s: %w", DeadQueue, err)
	}
	return nil
}
