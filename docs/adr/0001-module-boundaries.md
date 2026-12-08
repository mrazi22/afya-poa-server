# 0001: Module boundaries are enforced by the compiler and by tests

Date: 2026-12-08. Status: accepted.

## Context

The design calls for a modular monolith: one Go service with strict modules, each with its own Postgres schema. Each module's design lists a package layout. A lint rule alone can be bypassed or left red.

## Decision

- Each module's private code lives in its own `internal/` folder, so the Go compiler refuses imports from other modules. This differs from the design documents' flat layout; the folder and file names inside are unchanged.
- Modules meet only in `internal/wiring`.
- `internal/arch` holds the remaining rules as tests that run with `go test ./...`: modules do not import each other, shared libraries import no module, and layers inside a module import downwards.
- `tools/newmodule` creates module skeletons so that every module has the same shape.

## Consequences

- Removing a module is a folder delete plus the compile errors it causes.
- One extra folder level per module.
- A new rule is a new test, not a lint plugin.
