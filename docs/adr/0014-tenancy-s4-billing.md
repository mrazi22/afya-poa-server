# 0014: Billing: plans, invoices, recorded payments, and the PAST DUE and SUSPENDED clock

Date: 2026-12-13. Status: accepted.

## Context

The platform charges each REAL clinic a subscription (a setup fee, a platform fee, SMS plans) and gets paid outside the system (M-Pesa, bank, other). Tenancy S4 is the operator's side of that: plans, invoices without eTIMS (held for a later version), the billing-day batch, recorded payments, and the clock that moves a clinic to PAST DUE and SUSPENDED when an invoice is late (Build Plan Phase 4).

## Decision

**Money** is integer cents of KES everywhere. **Time** is the platform's fixed UTC+3 day (`domain.Day`). A clinic has a billing day from 1 to 28 (never later, so every month has it); a new subscription item takes the day it was made on, capped at 28, unless the clinic already has one.

**Plans** are global (kind SETUP, PLATFORM or SMS_PLAN; period ONCE, MONTHLY or YEARLY; price; SMS credits). A plan's kind never changes. A plan taken off offer cannot be given to a clinic again, but clinics that have it keep it. A **subscription item** links a clinic to a plan, with an optional price override and dates. Demo clinics and archived or deleted clinics take no billing.

**Drafting.** One batch (run by the console process every 15 minutes, idempotent, and also by the operator on demand) drafts at most one invoice per clinic per cycle. There is no proration: a recurring fee starts with the first cycle beginning on or after its start date; a one-off fee is billed in the cycle it falls in; a yearly plan bills twelve months. An item records how far it has been billed (`billed_through`), and a voided draft gives that back. A clinic whose draft fails is reported and logged and the others go on. The operator may edit a draft's lines (at most 30) or throw it away.

**Issuing** takes a batch of 1 to 200 drafts, needs a fresh second factor, and either numbers them all (`AP-INV-2026-000001`, gapless per year, from a counter row locked inside the issuing transaction) or none. The operator sends the number they saw; if another invoice was issued since, the answer is 409 `stale`. The due date is 7 days after issue. An issued invoice cannot be changed (database triggers refuse it; only ISSUED to PAID or VOID moves); an invoice with nothing to bill is not issued.

**Payments** are recorded by the operator with a fresh second factor: amount, method, reference, date received. A payment cannot exceed what is left, and a reference cannot be used twice (unique per method, so a double-pressed button or a repeated M-Pesa code is refused with 409). **Credit notes** (`AP-CN-2026-000001`) reduce what is owed; credit for what is left cancels an invoice nobody paid. Payments and credit notes are append-only. SMS credits are not taken back by a credit note.

**The clock** (`domain.ClockStep`) looks only at REAL clinics: ACTIVE becomes PAST_DUE when an invoice is 1 day late, and SUSPENDED (reason NONPAYMENT, mode WIND_DOWN) at 14; PAST_DUE or a NONPAYMENT suspension returns to ACTIVE when nothing is late. Other statuses, other suspension reasons and DEMO clinics are never touched. Each change is one transaction with a status-history row (reason OVERDUE, NONPAYMENT or PAID) and an outbox event. Recording a payment re-runs the clock for that clinic in the same transaction, so a clinic is back the moment it is paid. Reminders are raised at 1, 3 and 7 days late, each once per invoice; a clock that was not running reaches several at once and raises only the latest.

**Events** (outbox): `plan.changed`, `invoice.issued`, `invoice.overdue`, `invoice.paid` (with which lines add SMS credits, once), and `clinic.past_due`, `clinic.suspended` and `clinic.reinstated` when the clock moves a clinic. Nothing sends an email or SMS yet; that is Messaging's.

**Audit.** Eight platform-chain actions written in the action's own transaction: `tenancy.plan.changed`, `tenancy.clinic.billing_day_set`, `tenancy.clinic.subscription_changed`, `tenancy.invoice.edited`, `.voided`, `.issued`, `.payment_recorded` and `.credit_noted`. If the entry cannot be written, nothing changes. Drafting by the batch is not an operator decision and writes no entry.

## Tables and rights

Nine tables in migration 0005. Clinic tables have forced RLS and a `console_all` policy; `plan` and `invoice_counter` are global (reviewed lists in `wiring/rls.go`). Payments, credit notes and reminder milestones are append-only. The clinic's own admin role may read, by column, its plan, billing day, items and invoices (issued number, status, totals, dates, lines, payment reference and credit reason) and not who recorded anything, a draft's contents, the PDF key, plans' prices or the counter.

## Tests worth naming

Domain tests for every rule above; the fake and Postgres stores run the same contract tests; Postgres-only tests for the database refusals (rewriting an issued invoice, truncating, deleting), per-period uniqueness, concurrent issuing with a failing invoice (numbers stay gapless), a duplicate payment reference raced from two connections, and the clinic role's column limits; an end-to-end test on the real database through the HTTP routes with a fake clock (plan, subscription, batch, issue, PAST DUE, SUSPENDED, payment, reinstated, and the platform chain holding exactly the operator's entries); a ticker test for the jobs. Mutation checks on the clock thresholds, balance, payment and credit limits, batch limits and the operator guards found two untested limits (the payment limit after a part payment, the batch size), now covered. Billing tests in two packages take one advisory lock, because the batch looks at every clinic on the database.

## Not done, and not verified

- **No invoice PDF** (`pdf_object_key` is unused until the Documents worker exists) and **no email or SMS**; events only.
- **No clinic-side Billing endpoints** (`/v1/admin/billing`): they need staff authorisation; the role may already read the columns.
- **Invoice due days (7) and the suspension threshold (14) are constants,** not platform settings.
- **No proration, no tax lines, no eTIMS.**
- **Clock changes have no audit entry** (audit's platform door is operator-only); they have status history and an outbox event, and a payment-triggered reinstatement is covered by the operator's payment entry.
- **No 90-day archive** (S7), **no manual suspend or reinstate for cause and no mode reactions in other modules** (S5).
- **No web page.**
- **Editing a draft's lines links items by position and kind.**
- **The jobs are an in-process ticker** in the console; if two console processes ran, both would run them, which is safe because they are idempotent.
