# 0003: Events through a per-module outbox, timers as rows, retries counted by us

Date: 2026-12-08. Status: accepted.

## Context

Modules must not call each other, yet a payment confirmation has to reach Consultation, Messaging and Records without ever being lost or invented. The designs also need clocks that survive restarts and never fire twice. One person builds and runs all of it.

## Decision

- **Events:** a use case writes its change and an event row to its own module's `<schema>.outbox` in one transaction. A relay (a worker role) publishes the rows to RabbitMQ and records them. Delivery is at least once, so every consumer records the event id in its own `<schema>.inbox` inside the transaction that applies the event.
- **Events carry ids and times only**, never names, phone numbers or clinical text, capped at 16 KB. That is also why the outbox, inbox and timer tables are on the reviewed list of tables exempt from row-level security: the relay and the timer runner read across clinics.
- **One exchange, one queue per consumer:** `afya.events` is a durable topic exchange and the routing key is the event type. A consumer's queue is named `module.consumer`.
- **Retries are counted by us.** RabbitMQ's quorum-queue delivery limit does not count a `basic.nack` with requeue: in a test a failing handler was redelivered more than 1,400 times in 15 seconds and never dead-lettered. So a failed event is put back on its own queue after a backoff with a failure counter in a header, and after `Retries` retries it is rejected into the dead-letter exchange. A copy is confirmed by the broker before the original is acknowledged, so a crash between the two causes a duplicate, never a loss.
- **A broker that is down is not the event's fault.** The relay stops its pass on `ErrUnavailable` and charges nothing to the events, so a long outage cannot park them. Only an event the broker refuses is retried and, after `MaxAttempts`, parked in `dead_at`.
- **Timers are rows,** one pending per subject and kind, claimed with `FOR UPDATE SKIP LOCKED`. The handler runs in a savepoint inside the claim transaction: a failure undoes the handler's writes, records the attempt and a retry time, and keeps the lock. After `MaxAttempts` a timer is parked and shows up in `Store.Stuck`.
- **Money is integer cents plus a currency code,** with no floating point anywhere; parsing is exact text parsing.

## Consequences

- A module that publishes pastes `outbox.DDL`, and one that listens pastes `inbox.DDL`, into a migration. There is no shared schema.
- Events published before a consumer's queue first exists are not delivered to it. Start consumers at deploy time, before the producers they listen to are busy.
- The dead-letter queue (`afya.events.dead`) and `outbox.Stats().Dead`, `timers.Store.Stuck` and `Store.Lag` are the numbers the alerts watch.
- Holding a database transaction open while publishing a batch is fine for batches of about 100; if that ever hurts, lower `BatchSize`.
- Queues are classic durable queues with persistent messages. Move to quorum queues only when there is more than one broker node.
