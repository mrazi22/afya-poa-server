# afya-poa-server

The Go server for Afya Poa, a multi-clinic telehealth platform for Kenya.

**Status:** skeleton. `cmd/api` serves `GET /healthz` and nothing else yet. Run it with `go run ./cmd/api` (set `ADDR` to change the default `:8080`).

## Shape

- One Go package and one Postgres schema per module under `internal/`. Modules talk through ports and outbox events, never through each other's tables.
- Shared libraries (money type, durable timers, outbox relay and inbox) live under `internal/platform/`.
- `cmd/api` is the clinic-facing API; `cmd/worker` runs timers, the outbox relay and documents.
- `migrations/` holds one folder per module schema. `openapi/` is the contract the web repo generates its client from.

## Rules for this repo

- Synthetic data only. No real patient data, ever, until hosting and consent text are signed off.
- No secrets in git. Copy `.env.example` to `.env` (untracked) for local work; real secrets live in Infisical.
- `main` always builds. Work on short branches and merge through a pull request so CI runs.

## Local work

Needs Go, Docker Desktop (Postgres and RabbitMQ, added with the first module) and Git.
