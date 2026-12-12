# 0010: Tenancy S2 is the console process, operator sign-in, the clinic list and the health counts

Date: 2026-12-11. Status: accepted.

## Context

Tenancy S2 (build plan, Phase 2; design v0.4): the console process, its role and sign-in, the clinic list and health views. S1 made the registry and the creation saga; S2 gives the platform's operators a way in, and something to look at once they are in.

S2 is the use cases, stores, HTTP endpoints, wiring and the `cmd/console` binary. It is not the console's web pages (web lane, C1), going live, suspending, archiving or plans (S3 and later), or the process roles of Identity S6. The end-to-end tests drive `wiring.ConsoleHandler` directly.

## Decisions

### Keycloak says who, `tenancy.operator` says whether they may operate the platform

Sign-in is Keycloak's authorisation-code flow with PKCE, against a separate platform realm and client, with a mandatory second factor. It reuses Identity's verified-ID-token adapter through a new public constructor (`identity.NewKeycloak`); `wiring.ConsoleOIDC` bridges its claims to Tenancy's own type, because a module may not import another module's internals. The ID token is checked in the adapter exactly as for staff (ADR 0009). Someone Keycloak knows who is not in `tenancy.operator` is refused with the same answer as a failed token. Disabling an operator ends their sessions in the same transaction, and a disabled operator's cookie stops working at once because the operator's status is read on every request.

Operators are added, enabled and disabled by Keycloak subject, with `console operator add|enable|disable`. That command needs the database alone, so the first operator can be listed before any sign-in exists.

### Deviation from the design: server-side sessions, in the tenancy schema

As for staff (ADR 0009), an opaque cookie and a stored session, so a disabled operator is cut off at once. The sessions are in `tenancy.console_session`, not Identity's tables, because the console role may not touch Identity (ID15, enforced by the lint). Only the keyed hash of the cookie is stored. `tenancy.console_login` holds a visit to Keycloak (state hash, nonce, PKCE verifier, ten minutes, deleted when used, with one statement that deletes and returns so two browsers cannot both use it).

| | |
|---|---|
| Idle limit | 20 minutes. Only the operator's own actions move it; the page's polling sends `X-Afya-Background: 1` and does not. The store write is throttled to once per 30 seconds. |
| Absolute limit | 8 hours |
| Fresh second factor | 15 minutes, counted from the token's `auth_time` |
| Sign-in visit | 10 minutes |
| Cookies | `__Host-afya_console` and `__Host-afya_console_state`: Secure, HttpOnly, SameSite=Lax, no Domain, Path `/` |

Every request that is not a GET must carry the console web app's `Origin`. The web app's server forwards `/auth` and `/v1/platform` to this process, as for staff.

### Sensitive actions need a fresh second factor

Creating a clinic and running a clinic's setup again answer `403 step_up` unless the session's `auth_time` is within 15 minutes. Reads need a session and nothing more. A session whose sign-in used an old single sign-on authentication therefore can read at once and must sign in again to create. Every use case is guarded at its door: without the context `Authenticate` builds, nothing runs, so a handler that forgot to authenticate fails closed.

### The platform's own chain, through one door

The trail's `clinic_id` is not null, and the console role may not touch the audit schema. Platform-wide entries use the nil clinic id, "the platform's own chain", and are written through a second reviewed door, `audit.record_platform(...)`: `SECURITY DEFINER`, fixed `search_path`, owned by the NOLOGIN role `audit_platform`, executable by `console_role` only (not PUBLIC). It fixes the clinic to the nil id and the actor kind to PLATFORM, and accepts only the PLATFORM and SECURITY categories. The role has one insert-only policy (`platform_chain`) limited to the nil clinic, which the lint now checks with the other two door policies (`doorPolicies`). The module-facing call is `Audit.RecordPlatform`, which insists on a platform principal with an id.

Three actions are in the catalogue: `tenancy.console.login.succeeded`, `tenancy.clinic.create_requested` and `tenancy.clinic.setup_run`. All are PLATFORM entries and fail closed. The sign-in entry is written in the same transaction as the session insert, so there is no session without its entry and no entry without its session. The two clinic entries are written before the action, in the console's own transaction ("intent recorded first"): if the entry cannot be written, nothing is done. Repeating Create with the same id repeats the entry; that is the trail of what was pressed.

### What the console shows

`GET /v1/platform/clinics` (keyset paging on creation time and id, filters by status and kind, a flag when a setup step has failed), `GET /v1/platform/clinics/{id}` (the clinic, its steps in saga order, its status history and its active key version, read at repeatable-read so it is one snapshot) and `GET /v1/platform/health`. None carries the owner's address; the lists show the clinic's names, status and kind only. Health is counts: real clinics by status, demo clinics apart, clinics pending longer than 30 days, failed steps, setups stuck more than a day, active operators, live sessions. Reads are not on the trail: they hold no patient data.

### The binary

`cmd/console` reads its configuration from the environment (see `.env.example`), names every missing variable and prints no value, and serves `wiring.ConsoleHandler`: the console's routes and `GET /healthz`, nothing else. A second `serve` argument or an unknown command prints the usage and touches nothing. The database address must be a login that is a member of `console_role`.

## Not verified, and not done

- **Keycloak was not run.** *(Resolved in [ADR 0011](0011-real-services-and-the-console-door.md): it now has been, and the token carries `acr` "2" and `auth_time`.)* The platform realm, the client and its redirect URI, and whether the token for the console carries `auth_time` and an `amr` or `acr` the adapter recognises are assumed from ADR 0009's adapter and its in-process provider, not checked against a real server. Nothing was pulled.
- **The console cannot finish setting a clinic up.** *(Resolved in ADR 0011 through a reviewed database door; only mail delivery, which is Messaging's, is missing.)* The invitation of a clinic's owner is Identity's provisioner, which needs Identity's tables, and the console's role cannot touch them. `cmd/console` therefore gives Tenancy a stand-in that fails that step: the clinic stops at PENDING_SETUP with its step failed, the console shows it so, and the setup can be run again once something that can do it exists (Identity S6, the process roles). The owner's invitation is also still unaudited (as in ADR 0009). Until then this is the first thing to settle before a real clinic is created.
- **Failed console sign-ins are only logged**, with a fixed reason and no personal data. A failure has no operator to attribute it to, and the same decision as `staff.login.failed` (ADR 0009) is needed for both.
- **Intent is recorded, not outcome.** The two clinic entries say the operator asked; the registry's status history says what happened. No second entry records the result.
- The IP stored (as a hash) is the connection's own `RemoteAddr`. Behind a proxy the proxy layer must supply the real address; nothing here reads `X-Forwarded-For`.
- No job removes `console_login` rows that were never used (ten-minute rows) or expired sessions; both belong to the jobs step.
- Health has no other module's counts, because none yet exposes a counts-only view.
- The console's web pages, and the step-up screen that answers `403 step_up`, are the web lane's (C1).
- Going live, suspending, archiving, plans and prices are S3 and later.
- `staff.login.failed` is still unwritten (carried over from ADR 0009).

## Consequences

`wiring.Tenancy` builds the console's sign-in when it is given `ConsoleDeps.SignIn` (an OIDC, the facts to record, the hasher and the web address; all required, so a half-given set stops the build). A console built without it has no routes but still keeps its operators, so the command line works first. A module with no console side answers `ErrNotConfigured` to the operator methods. The audit module gains one write path (`RecordPlatform`) and the lint one more door policy; both are pinned by tests.
