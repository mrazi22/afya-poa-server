# afya-poa-server

The Go server for Afya Poa, a multi-clinic telehealth platform for Kenya.

**Status:** skeleton, a local stack and the Phase 0 shared libraries (money, ids, clock, transaction helper, durable timers, outbox and relay, inbox, RabbitMQ publisher and consumer). The folder structure, the module skeletons, the architecture tests, a Postgres and RabbitMQ compose file and the migration runner are in place; there is no business code yet. `cmd/api` serves `GET /healthz` only, and no module has a migration yet. `cmd/worker` and `cmd/console` exist as stubs that exit with "not implemented yet".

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
