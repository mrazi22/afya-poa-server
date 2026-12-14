# afya-poa-server

The Go server for Afya Poa, a multi-clinic telehealth platform for Kenya.

**Status:** skeleton, a local stack, the Phase 0 shared libraries (money, ids, clock, transaction helper, durable timers, outbox and relay, inbox, RabbitMQ publisher and consumer) and Tenancy S0, the machinery that keeps clinics apart (database roles, the tenant context, forced row-level security with a build-time check and a generated leak test), and Audit S0, the append-only trail every module records into (`Record` and `RecordDenied`, the catalogue of actions, a monthly-partitioned table with a hash on every row), and Identity S0, the rules before any login exists (the identity schema, keyed hashing of codes, cookies, phones and emails, a rate-limit helper, and the catalogue of permissions (20 after S7b) with a matrix test that tries every permission against every kind of actor), and Identity S1, patient sign-in (a phone code with its limits, the clinic's daily budget of codes with a share kept for patients who have a booking, a proof of work for risky requests, sessions with an idle and an absolute limit, and the date-of-birth tries and binding Intake will call), and Tenancy S1, the clinic registry (addresses, the creation saga, the per-clinic keys kept in Infisical and the envelope sealer that uses them, and the public entry page's JSON endpoint), and Identity S2, staff sign-in (Keycloak's code flow with PKCE ending in a server-side session, a required second factor, memberships and the active clinic tied to row-level security, invitations and the clinic's team under `staff.manage`; run against the local stack's Keycloak, see ADR 0011), and Tenancy S2, the console (its own process and database role, operator sign-in with Keycloak and a required second factor, the clinic list and detail, the health counts, and the platform's own audit chain through a third reviewed door; `console operator add|enable|disable` lists who may sign in;; the console reaches Identity through one reviewed door to invite a clinic's first owner, and, until Messaging exists, the owner's invitation link is shown to the operator instead of mailed, see ADR 0012), and Tenancy S3, going live (a readiness checklist computed on the spot from each module's registered checks, the operator's manual items with note and evidence, the real-data gate with two sign-offs and a typed phrase, and the opening of a clinic with its typed address, all in one transaction; see ADR 0013), and Tenancy S4, billing (plans, a clinic's subscription items and billing day, invoices drafted by a daily batch and issued by the operator with gapless numbers, recorded payments, credit notes, and the PAST DUE and SUSPENDED clock; see ADR 0014), and Tenancy S5, modes that hold (the mode table by class of command, a guard that refuses a command the clinic's mode forbids, a banner code for restricted clinics that Identity carries to the staff page, and the operator's suspend and reinstate for cause; see ADR 0015), and Tenancy S6, content governance (the sign-off register, releases only for exactly the signed version, the country policy and the platform settings, with `RequireSignoff`, `OpenCountries` and `Setting` for every module; see ADR 0016), and Tenancy S7, the clean exit (the owner's closure, a sealed export bundle with a manifest and checksums, the owner's typed confirmation and the 14 days of cooling-off, the operator's erase saga that empties each module, then the object store, then destroys the clinic's key last and leaves a tombstone, the 90-day archive clock, and the demo reset that refuses a REAL clinic; see ADR 0017), and Tenancy S7b, the owner's routes for that exit (`GET /v1/admin/clinic/exit`, closure request, export, status, confirm and download, owner only, behind a shared sign-in guard, the permissions `clinic.exit.view` and `clinic.exit.manage`, three entries on the clinic's own audit chain, and the API role's own narrow write path guarded in the database; see ADR 0018), and Tenancy S8, alerts and the isolation penetration test (ten alert rules the console evaluates every five minutes and shows at `GET /v1/platform/alerts`, a runbook in `docs/runbooks/` for each, a penetration test of the database logins, the HTTP surface and the schema, composite keys that stop a row pointing at another clinic's row, a check that every SQL statement is fixed text, and `docs/dpia/tenancy-input.md` as input to the data protection impact assessment; see ADR 0019), and Payments M0, the money core (the payments schema with forced row-level security, the payment and attempt state machines with property tests, `Confirm` that makes a payment real in one transaction with a gapless receipt number and Consultation's handler, a fake Safaricom, and the concurrency tests; no route or job yet; see ADR 0020). The folder structure, the module skeletons, the architecture tests, a Postgres and RabbitMQ compose file and the migration runner are in place; there is little business code yet and no way to reach it over HTTP. `cmd/api` serves `GET /healthz` only (the entry page's route exists in `wiring.APIHandler` but the binary has no database configuration yet), and the only tables so far are the audit trail's, Identity's, Tenancy's and Payments' (the use cases write Identity's, nothing calls them yet); the tenancy module's migration creates roles and functions. `cmd/worker` exists as a stub that exits with "not implemented yet"; `cmd/console` serves the console's routes (see ADR 0010).

## Where things are

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the layout and the rules, and [docs/adr](docs/adr) for why. In short: one folder per module under `internal/`, one wall around each module, and one `internal/wiring` package where modules meet.

## Commands

Install [go-task](https://taskfile.dev) to use `task check` (format, build, vet, test), `task api`, `task module:new` and the local stack tasks below. Without it, the plain commands work:

```
go build ./...
go vet ./...
go test ./...
go run ./cmd/api              # set ADDR to change the default :8080
go run ./tools/newmodule <name> "<purpose>"
```

Local stack (Docker Desktop must be running):

```
task up          # Postgres on 127.0.0.1:5433, RabbitMQ on 5672 (management page on 15672)
task migrate     # apply every module's migrations
task db:logins   # the afya_app and afya_console logins (plain roles, so row-level security applies)
task rls:check   # fail if any table lacks the clinic isolation
task test:integration   # every test, including those that need the real Postgres and RabbitMQ
task psql        # a psql shell in the local database
task down        # stop, keep the data
task reset       # stop and delete the data
```

The database tests skip themselves when `TEST_DATABASE_URL` is not set, so plain `go test ./...` still works without Docker.

## Rules for this repo

- Synthetic data only. No real patient data, ever, until hosting and consent text are signed off.
- No secrets in git. Copy `.env.example` to `.env` (untracked) for local work; real secrets live in Infisical.
- `main` always builds. Work on short branches and merge through a pull request so CI runs.
