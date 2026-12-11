# 0009: Identity S2 is staff sign-in with Keycloak, memberships, the active clinic and the team

Date: 2026-12-11. Status: accepted.

## Context

Identity S2 (build plan, Phase 1): staff sign-in with Keycloak, memberships and roles, invitations, the active clinic and its tie to row-level security. S0 made the schema and the permission catalogue; S1 made patient sign-in. S2 lets a person who works at a clinic prove who they are, choose where they work, and lets the owner build the team.

S2 is the module's use cases, stores, the Keycloak adapters, the HTTP endpoints and the wiring. It is not doctor registration or `DoctorActive` (S4), Google (S5), support grants and the process roles (S6), or the web pages. `cmd/api` still has no database or Keycloak configuration, so nothing is served by the binary yet; the end-to-end tests drive `wiring.APIHandler` directly.

## Decisions

### Keycloak says who, the membership table says what (ID7)

Keycloak authenticates. The roles at each clinic are in `identity.membership` and are read from the database on every request, so a removed role or a deactivated person stops working at once. Roles are additive (a solo doctor holds owner, admin and doctor). A membership is revoked, never deleted; a role that comes back is a new grant.

### The flow

`GET /auth/login` -> Keycloak (authorisation code with PKCE, S256) -> `GET /auth/callback` -> the web app. The visit is stored in `identity.staff_login` (hash of the state, the nonce and the PKCE verifier; ten minutes; deleted when used). The browser also holds the state in a `__Host-` cookie, and a callback whose cookie is not the state is refused (login CSRF). The ID token is verified once, in the adapter, with the standard library: RS256 only, signature against the realm's key set, issuer, audience (and `azp` when there are several), expiry, `iat`, nonce. The key set is fetched once and again only when a token names a key not held, at most every 30 seconds, so forged key ids cannot make this a client of Keycloak's key endpoint.

A second factor is mandatory (ID5/ID6): the sign-in is refused unless the token shows one. The adapter reads it from `amr` (`otp`, `mfa`, `hwk`, `swk`, `webauthn`) or `acr` (`2`, `mfa`); both lists are configuration. The token's `auth_time` is stored with the session and is what the 15-minute window for sensitive actions (`authz.StepUpWindow`) counts from. `staff.manage` is such an action.

Every failure of a finished visit is one answer (`ErrLoginRefused`) and the browser goes to `{web}/staff/sign-in?problem=failed|invitation|try_again`: one fixed word, never a reason. The log gets the reason without personal data.

### Deviation from the design: server-side sessions, not access tokens

The design lets the API validate Keycloak access tokens. I used a server-side session instead (an opaque cookie, only its hash stored, in `identity.staff_session`), because the design also says revocation must be immediate and a bearer token cannot be revoked before it expires. The cookie is `__Host-afya_staff`: Secure, HttpOnly, SameSite=Lax, no Domain, Path `/`. Idle limit 30 minutes (only a request that is the person doing something moves it; the page's own polling sends `X-Afya-Background: 1` and does not), absolute limit 10 hours (ID5). Every request that is not a GET must carry the web app's `Origin`. This assumes the browser reaches the API under the web app's address (the web app's server forwards `/auth` and `/v1`); if the API is served from another site, the cookie scheme must change.

### Memberships before a clinic is chosen: a second reviewed door

Row-level security hides every clinic's rows until one is chosen, and the sign-in must list a person's clinics to let them choose. The way through is the same as Tenancy's `resolve_slug`: `identity.clinics_of(uuid)`, a `SECURITY DEFINER` function owned by the NOLOGIN role `identity_directory`, which can read four columns of `membership` through one policy. It returns the clinics and roles of the one person asked about and cannot list anyone else. The lint's "door policy" check, which was written for the resolver, is now a list (`doorPolicies` in `internal/platform/rls`) and covers both. Invitations need no door: the link carries the clinic's address, Tenancy turns it into the clinic, and the token is looked up inside that clinic's transaction.

`staff_session` and `staff_login` are global tables (reviewed in `rlsGlobal`): they belong to a person and are found by a hash before any clinic is known. `staff_login` has `invite_clinic`, not `clinic_id`, because the leak suite treats any table with a `clinic_id` column as a clinic table.

### The active clinic (ID8)

A person at exactly one clinic starts there; at several they choose, and `PUT /v1/staff/active-clinic` changes it. Every request re-reads the membership at that clinic, asks Tenancy whether the clinic can be worked in, and builds the `authz.Actor` and the tenant context from the result; nothing about roles is cached in the session. A sealed (archived) clinic is open to its owner only; a deleted or unknown one is closed; WIND_DOWN and READ_ONLY do not stop staff. A Tenancy that cannot be read is an error, never "closed". Every time a session starts working in a clinic, `staff.login.succeeded` is written to that clinic's trail (the trail is per clinic, so the entry needs a transaction of that clinic: after the first transaction for a returning person, inside the invitation's own for a new one).

### Invitations and the team

An invitation is single-use and lasts seven days (ID11). Its token is 43 random characters, only its hash is stored, and its address is sealed with the clinic's key. Accepting it needs a second-factor sign-in whose verified email is the invited address; acceptance is one conditional update, so of two people racing for one link exactly one wins (tested on the database with eight racers). A link that does not work, for whatever reason, is one answer.

`POST /v1/admin/staff/invitations`, `GET /v1/admin/staff`, `PUT /v1/admin/staff/{id}/roles`, `POST /v1/admin/staff/{id}/revoke-sessions` all ask `staff.manage` for each role they touch, so an admin can manage doctors, nurses and reception but not owners or admins (`TargetBelowAdmin`). Listing is gated by `staff.manage` too (and so needs a fresh second factor) because no non-sensitive permission for it exists in the catalogue. A change replaces the whole set of roles and the two switches; an empty set removes the person. The clinic always keeps an active owner: the owners' rows are locked first (`FOR UPDATE`), so two changes that would each leave one owner cannot both go through (tested on the database). The person's sessions at that clinic end in the same transaction; someone who no longer works anywhere is marked DEACTIVATED, all their sessions end, and their Keycloak account is switched off (a Keycloak that cannot be reached is logged, and the person can still do nothing here because they have no membership).

### What the trail records

Seven facts, each a catalogue action: `staff.login.succeeded`, `staff.login.failed` and `staff.session.revoked` (SECURITY), and `staff.invited`, `staff.joined`, `staff.roles_changed`, `staff.removed` (ADMIN, retained like clinical records). Reasons are fixed words (the highest role, or the end reason), never an address. **`staff.login.failed` exists in the catalogue but nothing writes it yet**: a refused sign-in is logged with a fixed reason and no personal data, because a failed attempt has no clinic until it names an invitation, the trail is per clinic, and recording a failure for an unknown actor needs a decision about whom the entry is attributed to. It is listed below.

### Tenancy provisions through Identity

`identity.Module.Provisioner()` is what Tenancy's creation saga calls (`wiring.IdentityProvisioner`): it makes the clinic's Keycloak organisation (the slug as its alias) and sends the owner's invitation, and only for a platform principal with an id. Called again before the owner joins it sends a fresh link (an old link cannot be recovered to resend; the earlier one keeps working until it expires); after, it does nothing. It writes no audit entry, because the trail's write path for the console is Tenancy S2's. It runs on the pool Identity is given, because the console role may not touch Identity's tables (the lint refuses any console privilege outside Tenancy) until the process roles of S6.

A staff member's own address (`staff_user.email_enc`) is sealed with the platform's key (`crypto.PersonSealer` over `crypto.StaticKeys`), not a clinic's, because one person can work at several clinics. It is bound to the zero id, so a clinic's sealed value never opens as a person's.

## Not verified, and not done

- **Keycloak itself was not run.** I pulled no image. The adapter is tested against an in-process identity provider that follows the standards (PKCE, nonce, signature, key rotation). What is assumed and must be checked against the real realm: that the ID token carries `auth_time` and `amr` or an `acr` the lists above recognise (Keycloak's behaviour for the authenticator-app step differs by version and by flow configuration); that `email_verified` is true for invited users; the realm export, client settings and the redirect URI registration; and the Keycloak 26 organisations endpoint and body used by `Admin.EnsureOrganisation` and the partial user update used by `SetEnabled`.
- Step-up (asking for the second factor again when `step_up` is answered) is the web's work (design S3); the API answers `403 step_up`.
- Doctor registration and `DoctorActive` (S4), Google (S5), support grants (S6): not here.
- No job removes `staff_login` rows that were never used (they are ten-minute rows; the cleanup belongs to the jobs step).
- Duplicate owner invitations are possible when a send failed and the saga is run again (described above).
- `staff.login.failed` is never written (above).
- Choosing a clinic is on the trail; the person's later requests are not (no per-request trail).
- `cmd/api` has no database, Keycloak or messaging configuration; nothing serves these routes until it does.
- No patient HTTP layer exists yet, so none of this is shared with it.

## Consequences

`wiring.Identity` turns staff sign-in on when it is given a `WebBase` and an `OIDC` (and the pool and hasher); a half-given set stops the build. Its other neighbours default to stand-ins that refuse. `wiring.APIHandler` takes any modules that have routes. The architecture test lets the HTTP layer's tests use the module's fakes, as the use cases' tests do.
