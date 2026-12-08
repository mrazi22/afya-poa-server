package testkit

import (
	"os"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

// RabbitMQ returns a connection to the test broker (TEST_AMQP_URL) and its address, and closes the
// connection when the test ends. The test skips itself when TEST_AMQP_URL is not set.
//
// The broker is shared, so a test must use names (queues, event types) that no other test uses.
func RabbitMQ(t testing.TB) (*amqp.Connection, string) {
	t.Helper()
	url := os.Getenv("TEST_AMQP_URL")
	if url == "" {
		t.Skip("TEST_AMQP_URL is not set; start the stack with `task up` and run `task test:integration`")
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatalf("connect to the test broker: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, url
}
