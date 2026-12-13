# 0015: Modes, the guard, restricted-mode banners, and suspension for cause

Date: 2026-12-13. Status: accepted.

## Context

A clinic's status decides a mode (ADR 0008, `ModeOf`): NORMAL, WIND_DOWN (suspended for non-payment or closure), READ_ONLY (suspended for cause or incident) and SEALED (archived). Until now the mode was computed and Identity read it for sign-in, but nothing refused a command because of it, nothing told staff they were restricted, and the operator could not suspend a clinic by hand. Tenancy S5 makes a suspension hold (design 4.3, 6.1, TC6; Build Plan Phase 4).

## Decision

**Every command belongs to one class, and the mode decides which classes run** (`domain.Class`, `Mode.Allows`):

| Mode | READ | SIGN_IN | WORK | START | ADMIN | BILLING | EXPORT |
|---|---|---|---|---|---|---|---|
| NORMAL | yes | yes | yes | yes | yes | yes | yes |
| WIND_DOWN | yes | yes | yes | no | yes | yes | yes |
| READ_ONLY | yes | yes | no | no | no | yes | yes |
| SEALED | no | yes | no | no | no | yes | yes |

WORK is changing clinical data of something already under way (finishing a paid consultation, its notes and thread); START is beginning something new (a consultation, a draft, a broadcast); ADMIN is the clinic's own settings and team. The design says "nothing new" for WIND_DOWN and "read only" for READ_ONLY; it does not say whether settings may change in READ_ONLY, so ADMIN is refused there (fails closed). An unknown mode or class allows nothing.

**The guard.** `tenancy.Guard(t, class, log)` is the middleware of design 6.1: it reads the clinic from the request's tenant context, asks Tenancy for its mode on every request (no cache, as in ADR 0008: a suspension holds the moment it is made), and answers `423 {"error":{"code":"clinic_locked","mode":"..."}}` before the handler runs. No clinic or an unknown one is 404; a registry that cannot be read is 503 and the command does not run; an undefined class is refused. Each module wraps its routes with the class of what they do. The event `clinic.suspended` only drives timers and workers: a module that misses it is still held by the guard (design failure mode 8).

**Banners.** `Tenancy.Banner(clinic)` returns a code: WIND_DOWN, READ_ONLY and SEALED first, then PAST_DUE (design: "a banner telling the owner to pay"), then DEMO, else none. It is a code, not words, and says nothing of why beyond the mode. Identity carries it in `GET /v1/staff/me` for each clinic.

**Identity's reaction.** Identity cannot import Tenancy, so the wiring fills two new fields of its `StaffClinic` port: `Banner` and `Locked` (the mode does not allow ADMIN). While locked, inviting staff and giving a person roles answer `423 clinic_locked`. Taking a person's roles away and ending their sessions stay allowed: in an incident they protect. Sign-in and the existing sealed rule (owner only) are as before.

**Suspension by the operator.** `POST /v1/platform/clinics/{id}/suspend {reason: CAUSE|INCIDENT, note}` and `POST .../reinstate {note}`, each needing a fresh second factor and a note (1 to 500 characters). Only a REAL clinic that is ACTIVE or PAST_DUE can be suspended, or one suspended for non-payment (the stricter mode then applies; the clock never lifts a CAUSE or INCIDENT suspension and a payment does not either). NONPAYMENT is the clock's and CLOSURE belongs to the exit path (S7), so neither can be given by hand. Only a CAUSE or INCIDENT suspension can be reinstated by hand; a non-payment suspension ends by payment or a credit note, because a hand reinstatement would be undone by the clock on its next run. After reinstating, the clock looks at the clinic again on its next run, so a clinic that is also late for payment is not let off. Each change is one transaction: the clinic row is locked, the status, `suspended_at`, a history row with the note, the `clinic.suspended` or `clinic.reinstated` outbox event (reason and mode) and the platform audit entry (`tenancy.clinic.suspended`, `tenancy.clinic.reinstated`, subject the clinic) are written together, and a failing entry undoes all of it. The history row's new `note` column (migration 0006) is shown in the console's clinic detail.

## Tests worth naming

The mode table is tested cell by cell, with unknown modes and classes. The guard is tested with a stub for each answer the registry can give. An end-to-end test on the real database suspends a clinic through the console routes and checks the guard (every class), Identity's `Locked` and `Banner`, the outbox event, the history note, that the billing clock does not lift it after seven weeks, the reinstatement, and the platform trail; it also sets PAST_DUE and a non-payment suspension and checks both. The Postgres store has contract tests shared with the fake, and a race of six operators suspending at once suspends once. Mutation checks cover the matrix, the banner priorities, the lifecycle rules, the operator guards, the guard's fail-closed branches and Identity's locked paths.

## Not done, and not verified

- **No module other than Identity serves commands yet** (Consultation, Intake, Records, Payments, Messaging are not built), so the guard is applied to nothing else. Each module must wrap its routes with a class when it is built; nothing yet fails the build if one forgets. A route-table test that every non-public route has a class is the way to enforce it once there are routes.
- **Workers and webhooks** are not guarded by design ("money that arrives is still recorded"); their reaction to `clinic.suspended` belongs to each module when it has timers.
- **Patients:** the entry page and patient sign-in already follow the status (ADR 0008); the per-command classes for patient routes arrive with the modules that have them.
- **ARCHIVED and SEALED** exist as a mode but nothing archives a clinic yet (S7), so the sealed rows of the table are tested but not reachable.
- **Closure** (SUSPENDED/CLOSURE) is S7's.
- **The banner shows no amount or days late**; it is a code, and the Billing page has the figures.
- **The page** (the banner component, the "this clinic is read only" screen) is the web lane's.
