// Package outbox writes events in the same transaction as the change and relays them to RabbitMQ.
//
// Shared library. It imports no module and not internal/wiring.
package outbox
