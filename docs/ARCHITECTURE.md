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
docs/adr         one short record per technical choice
docs/runbooks    one per alert
```

## Rules (enforced by `go test ./...`, see `internal/arch`)

1. A module never imports another module. They meet in `internal/wiring`.
2. The Go compiler stops anyone importing a module's `internal/` folder.
3. `internal/platform` imports no module and not `wiring`.
4. Inside a module: `domain` imports only the standard library, money and ids; `app` and `ports` never import `adapters`, `http`, `jobs` or `inbox`; `adapters` never import `app`, `http`, `jobs` or `inbox`.
5. One file per use case in `app/`, one transaction per use case.
6. Every outside dependency (Keycloak, SMS, Daraja, Google, storage, malware scan) has a fake in `adapters/fake`.
7. The only shared transaction between modules is Consultation's handler run by Payments on confirmation. Everything else leaves as an outbox event.

## Adding a module

```
go run ./tools/newmodule <name> "<purpose>" [extra/folder ...]
```

Then write `api.go` and `events.go`, add its migrations under `adapters/postgres/migrations`, its spec under `openapi/modules`, its audit actions to the catalogue and its runbook.

## Removing a module

Delete `internal/<module>/` and `internal/wiring/<module>.go`, build, remove each remaining reference the compiler lists, stop publishing and consuming its events, and drop its schema in a later migration (expand, then contract).
