# 0006: Identity S0 writes the rules before any login exists

Date: 2026-12-10. Status: accepted.

## Context

Identity S0 (design section 12) is "schema, keyed hashing, rate-limit helper, the authorisation catalogue and the permission matrix tests: the rules before any login exists". Every later module calls `Authz.Can` from its first use case, so the catalogue and its tests come first; the patient code login (S1), the staff sign-in (S2) and step-up (S3) then only have to build the actor and call it.

## Decisions

### The schema is the design's, with the checks the design only describes

- All tables of section 5 are created except `identity.inbox`, which waits for the first event Identity consumes. Coded columns are text with `CHECK`s, as in the audit schema (ADR 0005), not enums.
- Clinic tables (`membership`, `invitation`, `otp_challenge`, `patient_session`, `support_grant`) use `tenancy.enable_clinic_rls`, so the policy is the standard `clinic_rows`, not the design's hand-written `tenant_isolation`. Tables with no clinic are on the reviewed global list with a reason: `staff_user`, `doctor_registration`, `connected_account` (they belong to a person who may work at several clinics) and `rate_event` (counters keyed by hashes, limited across clinics on purpose).
- Invariants the design states in prose are now `CHECK`s: a nurse switch only on a NURSE membership and the clinic-wide switch only on DOCTOR (so "admins and reception never obtain clinical content" cannot be undone by a use case); a PHONE VERIFIED session has no patient and a BOUND one always has one; a code has at most 5 tries and may not be meant to live past 15 minutes (the use case makes it 10; the slack is for the few seconds between the server's clock and Postgres'); a support grant is at most 4 hours; every code, cookie, token and key is a 32-byte hash, so a value stored in the clear is refused; a VERIFIED doctor registration names who verified it.
- The API role gets `SELECT` on the five clinic tables and `SELECT, INSERT, DELETE` on `rate_event`, nothing else, and the console role nothing. Each later step grants itself what it writes when it first writes. A test pins this.

### Permissions are reviewed data, one file

- A `Permission` can only be made by `Catalogue.Define` (like the audit `ActionKey`), so a permission that is not in the catalogue does not compile; one from another catalogue is not honoured. The 18 permissions are declared in `internal/identity/permissions.go`. Adding one is a pull request.
- A rule is data, not code: roles with a condition from a closed list (`Assigned`, `AssignedActive`, `OwnActive`, `ClinicWideActive`, `ClinicalAccess`, `TargetBelowAdmin`, `Always`), "bound patient, own records", "platform operator", what a support grant must cover, and whether a fresh second factor is needed. Because the list is closed, the matrix test can cover every one.
- `Define` enforces the invariants of design section 4.2 at start-up: a clinical permission may be given to doctors and to nurses only through the clinic's switch, never to admin, owner or reception, never to the platform operator, and only a CLINICAL grant may reach it. Pairing a condition with a role it makes no sense for (a nurse switch on reception) is refused.
- `Can` follows design section 6.3 and its order: the clinic first (an actor of one clinic never reaches another's resource, and a resource with no clinic is for the platform only); then the catalogue and the relationship, deny by default; then, last, the second factor, so someone who may not do a thing is refused and not asked to sign in. The sensitive list is the design's: payments (confirm, reject, refund), reassigning or cancelling a consult, exports and legal holds, staff and role changes, and the console's own actions. The window is 15 minutes, inclusive, and a sign-in time in the future (a clock that went backwards) is not believed.
- The actor and the principal are one object: `identity.WithActor` sets both, the principal is derived from the actor, and `Can` refuses when they differ, so what is authorised and what the audit trail records cannot disagree. A person with several roles is named by the highest in the audit entry; choosing the active role per request is for S2.

### How the design's table was read

The design calls its table a "first cut". Where it was silent, the reading below is the conservative one, and each is a line in `permissions.go` that is easy to change:

- "Read clinical content of assigned consults: nurse, if granted": a nurse is never "assigned" to a consult, so the clinic's switch gives a nurse clinical reading across the clinic. Reading only; a nurse never does a doctor's work.
- "Invite staff, change roles, change clinic settings: admin, limited": the limit is that an admin may manage only doctors, nurses and reception (never an owner or another admin). Changing clinic settings is the owner's alone until the design says which settings an admin may change.
- The row "Edit forms, report template, test catalogue, controlled list, hours" has a doctor's "own availability" cell; it is its own permission, as is clinic settings. The row "Support access to a clinic, inside a grant" is not a permission: it is a kind of actor. A support actor holds only what a rule names for it: consult metadata with either scope, consult clinical content with a CLINICAL grant, nothing else, and nothing outside an unexpired grant of its own clinic.
- The "consult state" column of test T1 waits for Consultation to define the states; the relationships that exist today (assigned doctor, own records, the switches, the grant) are all in the matrix.

### A refusal is a SECURITY entry whose reason is the permission

Every refusal is written through `RecordDenied` as `identity.authz.refused` (SECURITY, best effort), with the name of the permission as the reason (a catalogue key, never free text; the audit module's own checks accept it) and the resource's kind and id as the subject. The kinds are a closed list that the audit action repeats; a test in `internal/wiring` keeps the two equal. A refusal that cannot be written is still a refusal. Two limits for now: the audit module writes only inside a clinic, so a refusal of the platform operator is logged but not recorded until the console's write path exists (Audit S2); and the flood summary after 20 denials a minute is still to come (Audit).

### Rate limits count allowed attempts, in the database, atomically

- `identity.rate_event` holds one row per allowed attempt, keyed by a keyed hash (scope as the purpose). `app.Limiter.Take` takes any number of buckets, each with any number of limits (5 an hour, 10 a day and a 30-second pause on one phone is three limits on one bucket), and either records one attempt on every bucket or none. A refusal uses up nothing, on that key or any other, and an attacker cannot extend their own lock-out by hammering.
- The Postgres store runs in its own transaction on its own connection, so an attempt counted for a request that is then refused and rolled back stays counted (a wrong date of birth must not be free to retry). It serialises each key with a transaction advisory lock taken in a fixed order, so two requests racing for the last place cannot both get it and requests locking several keys cannot deadlock. Forty racing requests against a limit of five give exactly five.
- The arithmetic is one pure function (`domain.Read`) used by the database store and the fake, and a test runs the same random sequence through both and requires identical answers.
- The helper returns the usage after the attempt, so a caller can raise the alert when a clinic's daily budget passes 80 percent (ID3). Nothing calls it yet; S1 does.

### Keyed hashing

Phones (after normalisation to +254 form, so retyping a number cannot dodge a limit), emails, codes, cookie values, invitation tokens and rate keys are each hashed with `platform/crypto.KeyedHasher` under their own purpose, so the same text hashed for two purposes is unrelated, and unrelated to the audit trail's hash of the same address. A code's hash includes the challenge id (the design hashes the code alone): the same six digits in two challenges differ, and a hash lifted from one row is useless in another. `app.Equal` compares in constant time and refuses two empty values, so a missing hash never matches another missing one.

## Consequences

- Other modules cannot import Identity, so each names the permissions it needs as strings in its own port, and `internal/wiring` turns the name into a permission with `identity.LookupPermission` (an unknown name is a refusal). The same will be true of audit action keys; the example in `docs/ARCHITECTURE.md` that shows a module naming `audit.RecordsPatientPageOpened` directly will need the same treatment when the first module records, and is an open question for that step.
- The staff sign-in must find a person's memberships across clinics before an active clinic is chosen, but `membership` has forced row-level security by clinic. S2 has to decide how (a function with a fixed search path that returns only the signed-in person's own rows, or a separate sign-in role). S0 leaves the table safe by default and the API role with read access inside a clinic only.
- "A clinic always has at least one active owner" is not yet enforced: it needs a rule in the use case that removes an owner (S2), under a lock.
- The jobs that prune `rate_event`, expire codes and sessions, and the process roles that run them wait for S6; until then the API role may delete from `rate_event`.
- Steps S1 to S7 each add their audit actions to `internal/audit/actions_identity.go` and their grants to a new migration.
