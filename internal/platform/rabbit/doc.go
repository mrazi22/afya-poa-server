// Package rabbit connects the outbox and inbox to RabbitMQ: a Publisher for the relay, and Start,
// which runs a handler over the events a module subscribes to.
//
// Shared library. It imports no module and not internal/wiring.
package rabbit
