# Tenancy's events are not being sent

Alerts: `outbox_stuck` (the oldest event has waited more than 15 minutes), `outbox_dead` (events were parked after too many failures).

Tenancy raises events (a clinic created, suspended, archived, erased) into its own outbox in the same transaction as the change; a relay sends them to the broker. Other modules act on them. A guard still refuses forbidden commands when an event is late (design case 8), so a late event is a delay, not a breach; but a module that never hears `clinic.erased` has not erased.

## `outbox_stuck`

1. Is the relay running? Today the relay belongs to the worker process (`cmd/worker`), which is not built yet: until it exists this alert **will** fire whenever any event has sat for 15 minutes. That is true, not a false alarm; start the relay when it exists.
2. Is the broker up (RabbitMQ)? The relay stops its pass when the broker is unavailable and charges nothing to the events, so a long outage does not park them (ADR 0003).
3. When the relay and the broker are healthy, the events go on their own and the alert clears within five minutes.

## `outbox_dead`

1. The events in `tenancy.outbox` with `dead_at` set were refused by the broker repeatedly. The `last_error` column of the parked row (an id, a type and a time are all it holds, never a patient's data) and the relay's log line `outbox: pass failed` give the reason; an event the broker refuses is usually an unknown type or a missing exchange.
2. Fix the cause. Then requeue them (the one place in these pages where a person uses the table owner's login, with a second person watching, because it changes no clinic data):

```sql
UPDATE tenancy.outbox SET dead_at = NULL, attempts = 0, next_attempt_at = now()
 WHERE published_at IS NULL AND dead_at IS NOT NULL;
```

3. The alert clears when none is parked. Do not delete an event: it is the record that a module was told.
