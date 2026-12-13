# 0019: Alerts, runbooks and the isolation penetration test (Tenancy S8)

Date: 2026-12-13. Status: accepted.

## Context

Design section 12 gives S8 three jobs and one purpose: alerts that tell the operator when the platform's own machinery has stopped, a runbook for each way it can be stuck, a penetration test of the walls between clinics, and an input to the data protection impact assessment. It is "needed before real patient data". Until now the console showed counts (S2's health page) but nothing watched them, and the isolation had been tested one table at a time (the generated leak test) and never attacked as a whole.

## Decision

### Alerts

**Rules over what the console can read.** Ten rules, each a pure function of a `Signals` value (`domain.Evaluate`), so the thresholds are tested at their edges without a database. The signals come from one repeatable-read, read-only transaction as the console's database role (`ConsoleReads.Signals`), so an alert can never be built from something the console is not allowed to read. Every alert carries only a key, a severity, a fixed sentence, a count and up to ten clinic ids; never a name, contact or module text.

| Key | Severity | Fires when |
| --- | --- | --- |
| `exit_saga_stuck` | critical | an export bundle has been BUILDING, or an erasure ERASING, for more than 24 hours |
| `outbox_dead` | critical | an outbox event has been parked as dead |
| `clock_drift` | critical | the database's clock and the console's differ by more than a minute (timers, due dates and the audit chain's times all lean on it) |
| `setup_step_failed` | warning | a REAL clinic has a creation step that failed |
| `setup_step_stuck` | warning | a REAL clinic has a creation step pending for more than a day |
| `invoice_overdue` | warning | an issued invoice of a REAL clinic is more than 7 days past due (Nairobi date) |
| `outbox_stuck` | warning | the oldest unpublished event has waited more than 15 minutes |
| `key_destroyed` | notice | a clinic's key was destroyed in the last 24 hours |
| `real_data_gate_changed` | notice | the real-data setting changed in the last 24 hours |
| `clinic_pending_too_long` | notice | a REAL clinic has been in PENDING SETUP for more than 30 days |

Demo clinics never raise a clinic alert: the platform's own demos are allowed to be broken.

**Delivery.** Two ways, both cheap and both already there: a pass every five minutes in the console process writes log lines (`tenancy: alert firing` with the key, severity, count, clinic ids and the path of the runbook, at ERROR, WARN or INFO by severity, and `tenancy: alert cleared`), and `GET /v1/platform/alerts` (operator session) returns the same list as JSON. A new alert is announced once; a critical alert is repeated hourly, a warning every six hours, a notice never. The announce state is in memory, so a restart announces what is still firing again, which is the safe direction. A failed read changes nothing: it neither raises nor clears. Nothing pages a person yet; that is where the platform is hosted (open item in the DPIA input).

**The alerts that live elsewhere.** `missing_tenant_context` and `tenant_context_changed` are raised where they happen, in `tenant.InTx`, as ERROR log lines that name the runbook, because they are the API's and the console cannot see them.

**Design alerts not built, and why.** "Readiness items UNKNOWN for a day": readiness is computed on the spot and kept nowhere, and no module has registered a check yet, so there is nothing to age. "Key rotation failure": there is no rotation yet. "Console actions burst": the console may not read the audit trail, and a count would need a fourth reviewed door into Audit; it is a Phase 5 item with the audit review. Each is recorded in the runbook index so the gap is visible.

**`outbox_stuck` fires today.** The relay that publishes the outbox is not run by any process (`cmd/worker` is a stub), so any event older than 15 minutes raises it. That is true and intended: it is the alert the worker's absence deserves, and its runbook says so.

### Runbooks

`docs/runbooks/` now holds one file for each alert that names a failure (stuck saga, wrong suspension, key destroyed, real-data gate changed, clock drift, outbox stuck, clinic pending too long), plus the two the design names that no alert maps to (lost owner, missing tenant context) and an index. A test fails if an alert names a runbook that does not exist, if the runbook does not name its alert, or if a runbook is neither used by an alert nor on the short list of extras. Each runbook says what to look at, what the safe move is, what not to do (never to edit the registry by hand to get past a stuck step), and when to stop and ask.

### The isolation penetration test

`internal/wiring/isolation_pentest_test.go` and `internal/arch/sql_sweep_test.go`. The test attacks from the three places a foothold can come from.

- **From the database logins.** It connects as the development logins `afya_app` and `afya_console` (members of `app_role` and `console_role`, no superuser, no BYPASSRLS; the test refuses to run as anything that could skip the rules and creates them if missing). Neither can become the owner, the other role, or `pg_read_server_files`; neither can switch off row security, replication-role triggers, a policy or a trigger; neither can create a schema, table, function, view, trigger, policy, extension or role; neither can read a file, run a program, import a large object, read `pg_authid`, change a role or the server's settings; GRANT and REVOKE are no-ops; and neither can TRUNCATE any table of the three modules (TRUNCATE ignores row security, so it is the one command that could empty every clinic). With `row_security = off` a query that row security would filter is refused, not run unfiltered.
- **From a clinic's HTTP session.** With two real clinics and their owners signed in through the wired API: forged `X-Clinic-ID`, `X-Tenant-ID`, `Host`, `X-Forwarded-Host`, `Referer` headers and a clinic named in the query or the body change nothing (the body that names a clinic is refused, the invitation made without it goes to the caller's clinic); one owner choosing the other's clinic as the active one is refused and the active clinic does not move; roles and sessions of the other clinic's person cannot be changed and the answer is the one a person who does not exist would get; closing one clinic with the other's id in a header closes only the first.
- **Through the public entry page.** An unknown address, an erased clinic, a reserved word, a path climb, a 5000-character address, an id, a different case and an SQL fragment all answer the same bytes.
- **From the schema.** Every foreign key between two clinic tables must carry `clinic_id` on both sides; every unique index on a clinic table must either carry it or be on a short reviewed list with the reason it is global (the clinic's address, hashes of 256-bit tokens, the platform's own invoice and credit note numbers and payment references, an invoice line's position inside an invoice). Both lists are checked in both directions, so a new key or index that does neither fails the build. The `sql_sweep` architecture test finds every `Exec`, `Query` or `QueryRow` with arguments and requires the statement to be built of literals and package constants only; the eleven places where an identifier or a fixed fragment is joined in are listed with their reasons (every table name goes through `db.Ident`), and a new one fails until it is reviewed.

**Finding 1, fixed: three foreign keys that did not carry the clinic.** `invoice_line.item_id`, `export_part.bundle_id` and `erasure.bundle_id` named only the parent's own id. A foreign key's check does not go through row-level security, so a session that offered another clinic's id would be told yes or no, which is a window into the other clinic; and through the API role's S7b write path, arbitrary SQL could have pointed its own clinic's erasure at another clinic's export. Migration 0010 adds `UNIQUE (bundle_id, clinic_id)` on `export_bundle` and `UNIQUE (item_id, clinic_id)` on `subscription_item` and replaces the three keys with composite keys that include the clinic. A test inserts a pointer across clinics and expects the key to refuse it.

**Finding 2, reviewed and kept: global unique indexes.** Seven unique indexes on clinic tables do not carry the clinic. All are either the platform's own (console-only tables the API role cannot write), 256-bit hashes, or the slug that is global by definition, so an insert clash teaches nothing that is not already public or already the console's. They are listed in the test with the reason, so a change is a decision.

**Finding 3, accepted and pinned: the GUC design's limit.** The clinic of a session is whatever `app.clinic_id` says, and the API's login may set it. Anything that can run arbitrary SQL as that login can therefore name any clinic and read it; `TestArbitrarySQLAsTheAPILoginCanNameAnyClinic` pins this, so that if it ever stops being true (because the design changes) the test says so and this paragraph is updated. The walls against it are not in the database: only `tenant.InTx` may set the variable (an architecture test), no statement is built from input (the sweep), the login holds only the rights of its role, and the credential is held by the API process alone. It is the first line of the DPIA input's residual risks.

**What was not tried.** A person with the database's administrator login, the host, the backups, or the secrets store; the browser-side attacks on the web app (the web repository has none of this yet); timing differences; and denial of service. The first four are in the DPIA input; the last two have no test and should have one before launch.

### The input to the data protection impact assessment

`docs/dpia/tenancy-input.md`: what personal data Tenancy holds and for how long, who can see it, the isolation controls and what the test found, the export and erasure rights as far as Tenancy goes, ten residual risks with what each needs, and what would change the picture. It is input for the controller and the lawyer; it decides nothing about lawful basis or retention periods.

## Consequences

- An operator now finds out within five minutes, from a log line with a runbook path, that a saga is stuck or a clock has drifted, instead of finding out when a clinic phones.
- The isolation claim is now a set of failing tests, not a sentence: a migration that adds a key without the clinic, a statement built from text, or a login that gains a right fails the build.
- The test's database logins are created in the development and test database only (`task db:logins` makes the same two). Production logins are made by whoever deploys; the password values in the test are throwaway.
- The console process now runs a second job (alerts every five minutes next to the daily billing batch); both stop with the process's context.
- Open: paging a person from the log lines; the three design alerts above; a per-process login for each process (Identity S6); a denial-of-service and timing pass.

## Checks

Mutation testing of the new code: 47 deliberate breaks of the alert rules and boundaries, severities, repeat intervals, clearing, SQL conditions, the route's session check and mapping, and the tenant log lines. The first pass killed 38; the nine that lived showed missing cases (a finished bundle or erasure that must not count, a step that is done, an invoice exactly seven days late, a live event that must not count as dead, a parked event that must not count as waiting, a notice that must never repeat, the severity of each alert), and each now has a test; a second pass killed all 47. The penetration test itself was checked by its own finding: the key test failed on the three old keys before migration 0010 and passes after.
