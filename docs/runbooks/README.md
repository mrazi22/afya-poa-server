# Runbooks

One page for each alert the platform raises, plus the named cases the Tenancy design lists (a stuck saga, a wrong suspension, a lost owner). The alerts are Tenancy S8's (ADR 0019); the rules are in `internal/tenancy/internal/domain/alerts.go` and a test fails when an alert has no runbook here or a runbook here has no alert.

## How an alert reaches you

- The console process reads its counts every five minutes and writes one log line for each alert that begins to fire (`tenancy: alert firing`, with `alert`, `severity`, `count`, the first clinics' ids and the runbook), says it again every hour while a CRITICAL one stays (every six hours for a WARNING, never for a NOTICE), and writes `tenancy: alert cleared` when it ends. Ship these lines to Sentry or the log store and alert on `severity=CRITICAL` first.
- The same list is at `GET /v1/platform/alerts` for a signed-in operator: key, severity, a fixed sentence, a count, the clinics' ids and the runbook's path. No name, contact or message from a module is in it.
- Two alerts come from the API process's log and not from the console: `missing_tenant_context` and `tenant_context_changed` (see `missing-tenant-context.md`). A failing row-level-security check is a failing build (`go run ./tools/rlslint`), not a log line.

## The pages

| Alert | Severity | Page |
| --- | --- | --- |
| `exit_saga_stuck` | CRITICAL | `stuck-saga.md` |
| `outbox_dead` | CRITICAL | `outbox-stuck.md` |
| `clock_drift` | CRITICAL | `clock-drift.md` |
| `setup_step_failed`, `setup_step_stuck` | WARNING | `stuck-saga.md` |
| `invoice_overdue` | WARNING | `wrong-suspension.md` |
| `outbox_stuck` | WARNING | `outbox-stuck.md` |
| `clinic_pending_too_long` | NOTICE | `clinic-pending-too-long.md` |
| `key_destroyed` | NOTICE | `key-destroyed.md` |
| `real_data_gate_changed` | NOTICE | `real-data-gate-changed.md` |
| `missing_tenant_context`, `tenant_context_changed` (API log) | ERROR line | `missing-tenant-context.md` |
| a clinic's owner cannot get in | | `lost-owner.md` |

## Ground rules for every page

- **Look before you touch.** Read the clinic's detail (`GET /v1/platform/clinics/{id}`) and its history first. Everything the console does is on the platform's audit chain with your name.
- **The console's pages are the web lane's**, so the steps below name the endpoints. Each one that changes something needs a second factor no older than 15 minutes.
- **Never run SQL as the table owner to "fix" a clinic's status.** The triggers and the audit chain are the record; a status changed behind them is a lie in the history. The one exception on these pages is requeuing parked events in `outbox-stuck.md`, which changes no clinic data.
- **Never put a clinic's name, contact or message into a ticket or a chat.** Use the clinic's id.
