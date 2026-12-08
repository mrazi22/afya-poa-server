# afya-poa-server

The Go server for Afya Poa, a multi-clinic telehealth platform for Kenya.

**Status:** skeleton. The folder structure, the module skeletons and the architecture tests are in place; there is no business code yet. `cmd/api` serves `GET /healthz` only. `cmd/worker`, `cmd/console` and `cmd/migrate` exist as stubs that exit with "not implemented yet".

## Where things are

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the layout and the rules, and [docs/adr](docs/adr) for why. In short: one folder per module under `internal/`, one wall around each module, and one `internal/wiring` package where modules meet.

## Commands

Install [go-task](https://taskfile.dev) to use `task check` (format, build, vet, test), `task api` and `task module:new`. Without it, the plain commands work:

```
go build ./...
go vet ./...
go test ./...
go run ./cmd/api              # set ADDR to change the default :8080
go run ./tools/newmodule <name> "<purpose>"
```

## Rules for this repo

- Synthetic data only. No real patient data, ever, until hosting and consent text are signed off.
- No secrets in git. Copy `.env.example` to `.env` (untracked) for local work; real secrets live in Infisical.
- `main` always builds. Work on short branches and merge through a pull request so CI runs.
