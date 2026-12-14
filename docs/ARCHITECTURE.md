# Architecture rules

One Go service with strict modules, plus worker processes. The full design is in the Afya Poa design documents; this file is the short version for working in the code.

## Layout

```
cmd/            api, console, worker (one binary, run with -role), migrate
internal/
  <module>/     tenancy identity audit payments consultation intake records messaging reviews
    doc.go api.go events.go module.go      public: what other modules may see
    internal/                              private: only this module can import it
      domain/ app/ ports/ adapters/ http/ jobs/   (plus inbox/, engine/, authz/ ... where a module needs them)
  platform/     shared libraries; they import no module
  wiring/       the only place modules meet
  arch/         the rules below, as tests
tools/newmodule  creates a module skeleton
openapi/modules  one API spec file per module
deploy/          compose files and, later, the nginx, Keycloak and Garage config and backup scripts
docs/adr         one short record per technical choice
docs/runbooks    one per alert
```

## Rules (enforced by `go test ./...`, see `internal/arch`)

1. A module never imports another module. They meet in `internal/wiring`.
2. The Go compiler stops anyone importing a module's `internal/` folder.
3. `internal/platform` imports no module and not `wiring`.
4. Inside a module: `domain` imports only the standard library, money and ids; `app` and `ports` never import `adapters`, `http`, `jobs` or `inbox`; `adapters` never import `app`, `http`, `jobs` or `inbox`. (The tests of `app` may import the module's own `adapters/fake`; the use case code may not.)
5. One file per use case in `app/`, one transaction per use case.
6. Every outside dependency (Keycloak, SMS, Daraja, Google, storage, malware scan) has a fake in `adapters/fake`.
7. The only shared transaction between modules is Consultation's handler run by Payments on confirmation. Everything else leaves as an outbox event.

## Adding a module

```
go run ./tools/newmodule <name> "<purpose>" [extra/folder ...]
```

Then write `api.go` and `events.go`, add its migrations (see Migrations below), its spec under `openapi/modules`, its audit actions to the catalogue and its runbook.

## Shared libraries a module uses

Each lives in `internal/platform`, imports no module, and has its own tests. A module that needs a table from one of them pastes the library's `DDL(schema)` output into its migration.

| Need | Library | In short |
|---|---|---|
| Amounts | `money` | Integer cents plus a currency, no floats. `ParseKES` reads decimal text exactly, `WholeShillings` is the M-Pesa rule, `Sub` never goes negative. |
| Ids | `ids` | UUID version 7: time-ordered, so new rows land at the end of an index. |
| Time | `clock` | Take a `clock.Clock`, never call `time.Now`. Tests move a `clock.Fake`. |
| A transaction | `db.InTx` | Commit if the function returns nil, roll back on an error or a panic. A use case is one call. |
| A clock that survives restarts | `timers` | One `<schema>.timer` table. `Set` and `Cancel` run in the use case's transaction. A `Runner` fires due timers with a row lock, in a savepoint, so a failing handler is undone and retried with backoff, then parked. |
| Who is acting | `principal` | The verified actor (kind, id, role, clinic, support grant, session) and the request (id, address, device) travel in the context: `principal.With`, `principal.From`. Identity's middleware sets them; nobody passes an actor as an argument. |
| Telling other modules | `outbox` | `Writer.Add` in the use case's transaction. A `Relay` (a worker role) publishes through a `Publisher`. Events carry ids and times only. At least once. |
| Hearing other modules | `inbox`, `rabbit` | `rabbit.Start` runs a handler over the events you subscribe to. Wrap the work in `inbox.Handle` so a duplicate is applied once. A failing event is retried, then lands in the dead-letter queue. |

How an event travels: use case transaction writes the change and `outbox.Add` together, the relay publishes it to the `afya.events` topic exchange (routing key = event type) and records it, each subscribed module's queue receives it, and its handler applies it inside `inbox.Handle`. See [ADR 0003](adr/0003-events-and-timers.md).

## Keeping clinics apart

Every table that holds a clinic's rows has a `clinic_id uuid NOT NULL` column and forced row-level security. A module does four things for each such table, in the migration that creates it:

```sql
CREATE TABLE payments.payment (id uuid PRIMARY KEY, clinic_id uuid NOT NULL, ...);
SELECT tenancy.enable_clinic_rls('payments.payment');                 -- RLS on, forced, the one standard policy
GRANT USAGE ON SCHEMA payments TO app_role;                           -- once per schema
GRANT SELECT, INSERT, UPDATE ON payments.payment TO app_role;         -- what the table needs, never TRUNCATE
```

and adds a seed for it in `internal/wiring/leak_seeds_test.go`. In code, find the clinic first (session, entry link, callback token, queue row), then `ctx = tenant.With(ctx, clinic)` and run the use case with `tenant.InTx(ctx, pool, func(tx pgx.Tx) error { ... })`. Nothing else may set the clinic, and the API connects as a member of `app_role`, never as the table owner. Queue tables that workers read across clinics, and tables that hold no clinic's rows, go on the reviewed lists in `internal/wiring/rls.go`. `task rls:check` (`tools/rlslint`) and `go test` fail the build for anything missed. See [ADR 0004](adr/0004-tenant-isolation.md).

## Recording what happened

Every action that discloses or changes something writes an audit entry in the same transaction, so the entry exists if and only if the action committed. A module takes an `audit.Audit` from wiring and does, inside `tenant.InTx`:

```go
if err := a.Record(ctx, tx, audit.Entry{
	Action:   audit.RecordsPatientPageOpened,                       // a key declared in actions_records.go (Records adds its own); a string does not compile
	Subject:  audit.Subject{Kind: "patient", ID: patientID},
	Sections: []string{"summary", "lab_results"},                    // only where the catalogue lists sections
}); err != nil {
	return err // a read that cannot be recorded does not happen
}
```

Call `Record` before returning any data. Who did it, in which clinic and in which request come from the context (`principal`), never from the arguments. A refusal is `RecordDenied(ctx, entry)`, which writes on its own connection so it survives the rollback of the request. SECURITY actions (sign-ins) are best effort and never fail the request; everything else fails closed.

A new action is a pull request to `internal/audit/actions_<module>.go`: its category, retention class, whether a reason is required, the subject kinds and the sections are decided there, not by the caller. The test of a module's use case uses `audit.NewFake()`, which applies the real catalogue and principal rules and keeps the entries in memory (`Recorded()`). The trail is append-only and nobody may rewrite it: the API role can only add and read, the table's owner is stopped by a trigger, and `tools/rlslint` fails the build if a role is ever given `UPDATE`, `DELETE` or a right on a monthly partition. See [ADR 0005](adr/0005-audit-write-path.md).

## Authorising

Every request is authenticated and authorised, and the default answer is no. A module asks Identity before it discloses or changes anything:

```go
if err := authz.Can(ctx, perm, authz.Resource{Kind: kind, ID: id, Clinic: clinic, Doctor: assignedDoctor}); err != nil {
	return err // identity.ErrForbidden (already written to the audit trail), or identity.ErrStepUp: sign in again with a second factor
}
```

The permissions are the variables declared in `internal/identity/permissions.go`, one per row of the design's permission table; a permission that is not declared does not compile, and adding one is a pull request that also adds its row to the matrix test (`permissions_test.go`, which tries every permission against every kind of actor and fails for any row it does not list). Identity's middleware builds the actor once per request from the database (roles come from the membership table on each request) and sets it with `identity.WithActor`, which also sets the principal the audit trail records. Rules are closed data (a role and a relationship such as "assigned doctor"), checked in a fixed order: the clinic, then the role and the relationship, then, for the sensitive actions (payments, refunds, reassigning or cancelling a consult, exports and legal holds, staff and role changes), a multi-factor sign-in no older than 15 minutes. A module cannot import Identity, so it names permissions as strings in its own port and wiring resolves them with `identity.LookupPermission` (an unknown name is a refusal).

Rate limits for sign-in (codes per phone, address and clinic, wrong dates of birth) are `app.Limiter` inside the Identity module: it counts allowed attempts per keyed hash, records all of them or none, and keeps its own transaction so a refused request does not erase them. Codes, cookie values and tokens exist in the database only as keyed hashes. See [ADR 0006](adr/0006-identity-rules-before-login.md).

### Patient sign-in

A patient is not a Keycloak user. `identity.Module.Patients()` is the whole of it, and the HTTP layer (not built yet) calls five things: `RequestCode` (a phone code, subject to the limits, the clinic's day of codes and, when things look risky, a proof of work the browser solves first), `VerifyCode` (a right code opens a PHONE_VERIFIED session and returns the cookie value once), `Authenticate` (on every request: cookie to actor, looked up in the database each time, so an ended session stops at once), `SignOut`, and for Intake `VerifiedPhone`, `DOBAttempt` (five dates of birth an hour for one phone) and `BindPatient`. `EndSessionsFor` lets another module end a patient's sessions with a reason from a closed list. A session proves a phone and nothing else until it is bound to a patient, and only a bound session carries the patient's id as the actor: until then the actor is the session itself, so the audit trail names an attempt and claims no more.

What sign-in needs from the other modules is a small interface in `identity/patients.go` that wiring satisfies: Messaging sends the code, Tenancy says whether a clinic is open and what its budget of codes is, the clinic keys seal the phone number, and Intake or Consultation say whether a phone has a booking. Until each exists `wiring.Identity` supplies a stand-in that refuses (no code is sent, no clinic is open), never one that allows. A module built without `Deps.Patients` answers every sign-in call with `ErrPatientSignInOff` and accepts no cookie. Its audit facts (`otp.requested`, `login.succeeded`, `login.failed`, `session.revoked`, `rate_limit.tripped`) are `identity.Fact`s that wiring maps to catalogue actions, and its alerts are events in Identity's own outbox. See [ADR 0007](adr/0007-patient-sign-in.md).

## Migrations

Each module owns one Postgres schema, named like the module, and its own migrations: plain `.sql` files (goose format, `-- +goose Up`) under `internal/<module>/internal/adapters/postgres/migrations`, named `0001_...sql`, `0002_...sql`. They only go forward.

Staff sign-in (Identity S2) is Keycloak's authorisation-code flow with PKCE (`/auth/login`, `/auth/callback`) ending in a server-side session: an opaque `__Host-` cookie whose hash is in `identity.staff_session`, with a 30-minute idle limit and a 10-hour absolute one. The ID token is checked once, in `adapters/keycloak`, with the standard library; a second factor is required, and the token's `auth_time` is what the 15-minute window for sensitive actions counts from. Keycloak says who the person is; `identity.membership` says what they may do at each clinic, and is read on every request. A person's clinics are listed before any clinic is chosen through a second reviewed `SECURITY DEFINER` door, `identity.clinics_of(uuid)`; the clinic they choose becomes the tenant context for row-level security. Staff are invited by single-use seven-day links, and an owner or admin changes the team through `/v1/admin/staff` under `staff.manage` (an admin only for doctors, nurses and reception; a clinic always keeps an owner). `identity.Module.Provisioner()` is what Tenancy's creation saga calls to make the clinic's Keycloak organisation and send the owner's invitation. A module built without `Deps.Staff` has no routes and refuses to provision. See [ADR 0009](adr/0009-staff-sign-in.md).

The clinic registry (Tenancy S1) is `tenancy.clinic`, an ordinary clinic table, with one deliberate door: `tenancy.resolve_slug(text)` finds a clinic from the exact address in a link before any clinic context exists, and the isolation lint reviews every `SECURITY DEFINER` function the way it reviews tables (`rlsDefiners` in `internal/wiring/rls.go`). `tenancy.Module` has an API side (read the registry as `app_role`, the public entry page, the clinic keys) and a console side (create clinics and run the saga as `console_role`); a process builds the sides it serves. The clinic keys live in Infisical behind the `Vault` port and seal data through `internal/platform/crypto.Sealer`. See [ADR 0008](adr/0008-clinic-registry.md).

The console (Tenancy S2) is its own process, `cmd/console`, connecting as a member of `console_role`, which cannot read clinical or Identity tables. Operators sign in with Keycloak's platform realm (code flow with PKCE, a required second factor) and are listed in `tenancy.operator`; a server-side session in `tenancy.console_session` (20-minute idle, 8-hour absolute limit) ends at once when an operator is disabled. Creating a clinic and re-running its setup need a second factor from the last 15 minutes. The console's own entries go to the platform's chain (the nil clinic) through a third reviewed `SECURITY DEFINER` door, `audit.record_platform`, written before the action they describe. The list, one clinic's detail and the health counts carry no owner address. See [ADR 0010](adr/0010-console-sign-in.md). The console reaches Identity through one more reviewed door, `identity.invite_first_owner`, which writes only a new clinic's OWNER invitation; the local stack has a real Keycloak and Infisical behind compose profiles. See [ADR 0011](adr/0011-real-services-and-the-console-door.md). With no Messaging module the operator is shown the owner's invitation link (once, no-store) and can ask for a fresh one, which replaces the old; `GET .../owner` tells whether the owner has joined. See [ADR 0012](adr/0012-owner-link-shown-to-the-operator.md).

Going live (Tenancy S3): a clinic opens when a checklist computed on the spot passes (Tenancy's own creation steps, each module's registered readiness, the operator's manual items), a REAL clinic additionally needs the platform's real-data gate open (two sign-offs and a typed phrase, fresh second factor), and the opening, with its audit entry and the `clinic.activated` event, is one transaction. A module that errors, panics or is slow is UNKNOWN and blocks. See [ADR 0013](adr/0013-tenancy-s3-go-live.md).

Billing (Tenancy S4): the operator sets plans and a clinic's subscription; a batch drafts one invoice per clinic per cycle, the operator issues drafts (gapless numbers, a fresh second factor), records payments and credit notes, and a clock moves a REAL clinic to PAST_DUE after 1 day late and SUSPENDED (NONPAYMENT) after 14, back to ACTIVE when nothing is late. Amounts are integer cents of KES. See [ADR 0014](adr/0014-tenancy-s4-billing.md).

Modes (Tenancy S5): every command has a class (READ, SIGN_IN, WORK, START, ADMIN, BILLING, EXPORT) and the clinic's mode decides which classes run; `tenancy.Guard(t, class, log)` refuses the rest with 423 before the handler, reading the mode on every request. The operator can suspend a REAL clinic for cause or incident (READ_ONLY) and reinstate it, with a fresh second factor and a note. See [ADR 0015](adr/0015-tenancy-s5-modes.md).

Content governance (Tenancy S6): safety content reaches clinics only through a release of exactly the version someone signed off (a SHA-256 in an append-only register); a country opens for patients only on a sign-off for that country; a closed list of platform settings is versioned and on the platform's audit chain. Other modules call `Tenancy.RequireSignoff`, `OpenCountries` and `Setting`. See [ADR 0016](adr/0016-tenancy-s6-content-governance.md).

The clean exit (Tenancy S7): a clinic leaves in steps that each stop safely. The owner closes it (SUSPENDED, reason CLOSURE, wind-down); each module that holds the clinic's data (a registered `ClinicExporter`) writes its parts into a bundle, sealed with the clinic's key, listed in a manifest with SHA-256 checksums; the owner downloads it (every part is opened and checked first, so a changed part or manifest sends nothing) and confirms by typing the clinic's name, which archives the clinic and starts 14 days of cooling-off. Then the operator, typing the name again with a fresh second factor, runs the erase saga: each module's `ClinicEraser` (idempotent, given a proof of who and when), then the object store's prefix, and only then the clinic's keys are destroyed and the clinic becomes a tombstone (slug and history kept, names and contacts blanked). A step that stops leaves the key alone; pressing Erase again resumes. A clinic 90 days suspended for non-payment or closure is archived by the clock. A demo can be reset, never erased, and a REAL clinic can never be reset. See [ADR 0017](adr/0017-tenancy-s7-exit.md).

The owner's way out over HTTP (Tenancy S7b): the same exit engine serves the clinic's owner, and only the owner, through `/v1/admin/clinic/...` routes behind Identity's sign-in guard (`Module.Guard`, wired late through `wiring.OwnerLink` because Tenancy is built before Identity). Looking needs `clinic.exit.view`; closing, building, confirming and downloading need `clinic.exit.manage`, which carries the fresh second factor. The clinic always comes from the session, never from the URL. Because the routes run on the API's database role, that role has a narrow write path to the registry, and the database itself (column grants and triggers, migration 0009) allows only the owner's moves: ACTIVE or PAST DUE to SUSPENDED for closure, SUSPENDED to ARCHIVED, an erasure waiting then cooling off for at least 14 days, a bundle built and confirmed, and the two outbox events. Each of the owner's three acts leaves an entry on the clinic's own audit chain in the same transaction. See [ADR 0018](adr/0018-tenancy-s7b-owner-routes.md).

Watching and attacking the walls (Tenancy S8): the console evaluates ten alert rules every five minutes over counts it may read (a stuck export or erasure, a failed or stuck creation step, an overdue invoice, a dead or stuck outbox event, a drifting clock, a destroyed key, a changed real-data gate, a clinic pending too long), writes each as a log line that names its runbook in `docs/runbooks/`, and serves the same list at `GET /v1/platform/alerts`; `tenant.InTx` raises the two tenant-context alerts itself. The isolation penetration test (`internal/wiring/isolation_pentest_test.go`, with the SQL sweep in `internal/arch`) attacks from the real database logins, from a signed-in clinic's requests and from the schema, and keeps every key between clinic tables carrying `clinic_id` (migration 0010). The one accepted limit, that arbitrary SQL as the API's login can name any clinic, and the input for the data protection impact assessment are in [ADR 0019](adr/0019-tenancy-s8-alerts-runbooks-isolation-test.md) and `docs/dpia/tenancy-input.md`.

The money core (Payments M0): `internal/payments` holds the payment and attempt state machines (domain, with property tests), `Decide`, the one rule every route to "paid" ends in, and `Confirm`, one transaction that locks the payment, then the attempt, then the clinic's receipt counter (always in that order), counts the money, numbers the receipt without gaps, runs the handler Consultation registers (`OnPaymentConfirmed`, the only synchronous call between two modules, in the same transaction), and writes the history, the audit fact and the events, or none of them. A second success for a paid consult becomes a duplicate with a refund request; a short payment leaves the payment open; callbacks are hints and nothing confirms by a callback alone. There is no route, job or Daraja adapter yet (M1 to M3). The decisions and where this differs from the design are in [ADR 0020](adr/0020-payments-m0-the-money-core.md).

To register them: the module's public package embeds that folder and exposes it as `Migrations() fs.FS`, and `internal/wiring/migrations.go` adds one line for it, in dependency order (tenancy, audit, identity, then the rest). `task migrate` (`cmd/migrate`) creates each schema if needed and applies what is pending. A module's version table lives inside its schema (`<module>.goose_version`), so dropping the schema removes the module completely. See [ADR 0002](adr/0002-migrations.md).

## Running locally

Docker Desktop must be running. `task up` starts Postgres (host port 5433) and RabbitMQ (5672, management page on 15672) from `deploy/compose.dev.yml`; `task migrate` applies the migrations; `task test:integration` runs every test, including those that need the real Postgres and RabbitMQ (without the stack they skip themselves, so plain `go test ./...` still works); `task down` stops the stack and `task reset` also deletes its data. The user created by the compose file owns the tables and bypasses row-level security, so the application must not connect as that user: `task db:logins` (after `task migrate`) creates `afya_app` and `afya_console`, plain members of the two roles the tenancy migration makes, and `task rls:check` runs the isolation check.

## Removing a module

Delete `internal/<module>/` and `internal/wiring/<module>.go`, build, remove each remaining reference the compiler lists, stop publishing and consuming its events, and drop its schema in a later migration (expand, then contract).
