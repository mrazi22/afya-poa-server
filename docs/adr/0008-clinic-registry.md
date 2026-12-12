# 0008: Tenancy S1 is the clinic registry, its creation saga, the clinic keys and the entry page

Date: 2026-12-10. Status: accepted.

## Context

Tenancy S1 (build plan, Phase 1): the clinic registry, slugs, the creation saga, the clinic keys, the entry page with its closed states and the public phone field. Tenancy S0 made the roles and the isolation machinery; S1 writes the registry on top and gives the other modules the first real answers to "which clinic is this", "may its patients sign in" and "which key seals its data".

S1 is the module's use cases, stores and one public endpoint. It is not the console (S2), go-live (S3), plans and invoices (S4), the modes guard on commands (S5/S6) or the sign-off register (S7). Nothing here is reachable by an operator over HTTP yet: clinics are created by calling `tenancy.Platform` from Go.

## Decisions

### One table, read before any clinic is known

`tenancy.clinic` is keyed by `clinic_id` (the design says `id`), so it is an ordinary clinic table to the standard RLS policy, the default-deny lint and the generated leak test, with no exemption. An API request sees its own clinic's row and nothing else, and not the owner's email (a column-level grant leaves it out).

The one thing the API must do before it has a clinic is find it by the address in the link. That is `tenancy.resolve_slug(text)`: a `SECURITY DEFINER` function owned by the NOLOGIN role `tenancy_resolver`, which can read six columns (id, slug, kind, status, display name, public phone) through one policy (`resolver_read`). The function matches the slug exactly, returns at most one row, sets `search_path` and is executable by `app_role` and `console_role` only. It cannot list clinics. `internal/platform/rls` now reviews such functions the way it reviews tables: a `SECURITY DEFINER` function not on `rlsDefiners` in `internal/wiring/rls.go`, one with no fixed `search_path` and one executable by PUBLIC are build failures (three new rules, tested).

The deployment note: the migrator must be allowed to `ALTER FUNCTION ... OWNER TO tenancy_resolver` (a superuser, as in development, or a member of that role).

### Addresses

`^[a-z0-9][a-z0-9-]{2,40}$`, unique forever: a deleted clinic keeps its row (names blanked) so its address is never reused. About thirty words are reserved (`tenancy.slug_reserved`). A trigger enforces the reserved list and that a slug never changes, so a direct write is refused too, not only the use case. There is no rename and no redirect in S1.

### The entry page

`GET /v1/public/clinics/{slug}/entry` returns JSON for the Next.js page at `/c/{slug}`: `{"state": "OPEN" | "NOT_OPEN_YET" | "NOT_TAKING_NEW" | "UNAVAILABLE", ...}` with the display name and public phone for the first three. It is always 200. An unknown address, an archived clinic and a deleted one answer the same bytes (`{"state":"UNAVAILABLE"}`), never saying which. The closed copy never mentions payment: PAST_DUE looks exactly like ACTIVE, and SUSPENDED is "not taking new consultations" (sign-in stays open). Only a registry that cannot be read is an error (503 `try_again`). Nothing is cached: the design's 30-second `tenant/resolve` cache is not built, every request reads the registry, as Identity reads its sessions.

| Status | Entry page | Patients may sign in | May start a consultation |
| --- | --- | --- | --- |
| PENDING_SETUP | NOT_OPEN_YET | no | no |
| ACTIVE, PAST_DUE | OPEN | yes | yes |
| SUSPENDED | NOT_TAKING_NEW | yes | no |
| ARCHIVED, DELETED | UNAVAILABLE | no | no |

Unknown states fail closed.

### The creation saga

`Platform.CreateClinic` takes a caller-chosen clinic id, so pressing Create twice makes one clinic. It writes the registry row, its first history row and the step rows in one transaction, then runs the steps in order and stops at the first failure, recording it (attempts, a short error with no control characters). Steps: `registry` (done by the insert), `key`, `identity`, `announce`. A failure is in the result, not an error; running it again continues from the step that stopped. The clinic stays PENDING_SETUP until S3's go-live.

- `key`: the vault creates a 32-byte key for version 1, then the registry records it. The registry holds versions and statuses only.
- `identity`: Identity's `ProvisionClinic` (organisation and the owner's invitation). It is a port; until Identity S2 wiring supplies a stand-in that always fails, so in production no clinic can finish setup yet. The owner's email is held in `clinic.owner_email` only until this step is done, then cleared. This column is mine, not the design's.
- `announce`: `clinic.created` goes to Tenancy's outbox exactly once, however often or concurrently the step runs (the step row moves to DONE and the event is written in that one transaction, and only the call that made the move writes it). The payload is ids and public facts only.

Only a platform principal with a non-zero id may create or run a clinic's steps (`ErrNotAllowed` otherwise); the actor is recorded in `tenancy.status_history` as `platform:<id>`. That table is append-only: triggers refuse update, delete and truncate even for its owner, and the console role has no such grants.

### Clinic keys

One AES-256 key per clinic and version, in Infisical (`CLINIC_KEY_<id>_V<n>`, base64), through the `Vault` port and the adapter in `adapters/infisical` (v3 raw secrets API, Universal Auth; it was written as v4 from the documentation and corrected against the real server, ADR 0011). The adapter never relies on what a second create answers (the documentation does not say): it reads, creates, and on failure reads again. The key is never in an error, log or URL. Tenancy hands out keys with a 10-minute in-memory cache but checks the registry's record (a DESTROYED version stops at once) on every call.

`internal/platform/crypto.Sealer` seals with them: `format(1) | key version(4) | nonce(12) | ciphertext+tag`, with the header and the clinic id authenticated, so a value moved to another clinic's row, a flipped bit or a relabelled version does not open, and a version-1 value still opens after version 2 becomes current. `wiring.ClinicSealer` is Identity's `Sealer`, and `wiring.TenancyClinics` is its `Clinics` (unknown clinic: closed, not an error; an outage is an error). The code budget Identity gets is still its default number; the console sets it later.

### The API process

`internal/platform/httpx` is now more than a doc: a server-made request id (a client's is ignored), panic recovery that logs and answers a bare 500, and JSON/error writers with `no-store`. `wiring.APIHandler` mounts a module's routes behind them. `cmd/api` is not changed: it has no database or secrets configuration yet, so the entry endpoint is tested through `wiring.APIHandler` but not served by the binary.

## Not in S1, and open

- No console process or HTTP admin endpoints (S2); no audit entries for tenancy actions (ADR 0005 puts the console's write path in S2; `status_history` records the actor meanwhile); no go-live, checklist or manual items such as "public phone recorded" (S3); no plans or invoices (S4); no modes guard on commands (S5/S6); no sign-off register (S7).
- No slug rename or redirect; no key rotation or destruction jobs (rotation is modelled, not run).
- No rate limit on the entry endpoint.
- Infisical: the adapter is tested against a fake server written from the documentation, not a real one. `TestAgainstARealInfisical` runs when `TEST_INFISICAL_*` are set (see the test). It is unknown whether deleting a secret destroys its versions, which matters for the design's key-destruction item.
- Differences from the design: `clinic_id` for the key, the resolver door, `owner_email`, no resolve cache, the entry page as a JSON endpoint.
