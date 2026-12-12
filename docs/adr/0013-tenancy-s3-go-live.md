# 0013: Going live: the readiness checklist, the real-data gate, and the opening

Date: 2026-12-12. Status: accepted.

## Context

A clinic created by the console sits in PENDING_SETUP (ADR 0010 to 0012). Tenancy S3 is what takes it out: the checklist of what a clinic needs, the things only the operator can confirm, the platform-wide switch that keeps real patients' data out until the legal work is done, and the opening itself (design TC4, UX-C-3, UX-C-7, UX-A4-1).

## Decision

**The checklist is computed when it is asked for and never stored as a pass.** Each module that has something to say registers a `ReadinessSource` (module name + `Checks(ctx, clinic)`); the console asks all of them in parallel, each with its own timeout (five seconds). A check has a module, a key, a title, a short detail, an optional link inside the platform, whether it is required, and a status of PASS, FAIL or UNKNOWN. Tenancy sets the module name, so a module cannot answer for another; text is trimmed and cut; a link must be a path of this site; a status or key Tenancy does not understand becomes UNKNOWN; a module can add at most 50 checks. **An error, a panic, a timeout or nonsense is UNKNOWN and required, so it blocks**: an error is never read as ready. The reason shown is ours; the module's error text is only logged. Advisory (not required) checks are shown and block nothing.

Tenancy's own check is `setup_complete` (every creation step done). Only Identity has registered a source so far: `owner_joined`, read through the existing `identity.owner_state` door, so the console role gained nothing. Other modules register theirs when they are built.

**Manual items** are what only the operator can confirm: processor agreement, consent text version, facility registration, the clinic's own controller registration, setup invoice, first small real payment, and the clinic's public phone. The first six apply to REAL clinics only; a DEMO clinic holds synthetic data, has no invoice and takes no real payment, so they are not asked and recording one is refused. The public phone applies to both. Each record has a note and an evidence reference (a text pointer: a file upload waits for the documents library); the latest record counts, every record is kept in an append-only history, and "done = false" takes one back (the note then says why). Recording needs the operator's session, not a fresh second factor, because it opens nothing by itself, and it is audited.

**The real-data gate** is a platform setting, `real_data_allowed`: no row means closed, anything but `true` is closed, every change is a version with its history. **Opening** needs a fresh second factor, two sign-offs (hosting and consent text: signer, role, reference, date signed, not in the future and not older than two years) and a typed phrase, `open real data for N clinics`, where N is the number of REAL clinics waiting now. If that number changed since the page was read the answer is 409 `stale` (the store counts again inside the change). **Closing** needs a fresh second factor only, suspends nobody and only stops further go-lives. Asking for the state the gate is already in changes nothing and writes no entry. The sign-offs are kept in the setting's history as JSON; a proper register of them is S6's.

**Going live** needs a fresh second factor and the clinic's own address typed (checked before anything is read, so a wrong one reveals nothing); the clinic must be in PENDING_SETUP; every required check and every applicable manual item must pass; a REAL clinic needs the gate open. A refusal lists every blocker at once (409 `not_ready`, with `blockers`). The opening is one transaction: lock the clinic row, read the gate row `FOR SHARE` for a REAL clinic (so closing the gate waits for a go-live that already passed it, and one after the close sees it closed), set ACTIVE and `activated_at`, add a status-history row (`GO_LIVE`, the operator), add the `clinic.activated` outbox event, and write the audit entry. If the entry cannot be written, none of it happens. A second press finds the clinic no longer in setup and does nothing.

**Audit.** Four new platform-chain actions, written in the same transaction as what they describe (older console actions are written before): `tenancy.clinic.manual_check_recorded`, `tenancy.clinic.went_live` (subject the clinic), `tenancy.platform.real_data_opened` and `.closed` (no subject: the gate is the platform's). None carries what the operator typed; the note, evidence and sign-offs are in the history tables.

## Tables and rights

`tenancy.manual_check` and `manual_check_history` are clinic tables (forced RLS, `console_all` policy). The history is append-only, enforced by triggers that also stop the table's owner, and the console role has no UPDATE or DELETE on it. The clinic's own admin role may read four columns of the state table (`clinic_id, key, done, recorded_at`) and nothing of the note, evidence or who. `tenancy.platform_setting` and its history are global (reviewed lists in `wiring/rls.go`) and the API role has no right on them.

## Tests worth naming

A test runs both processes over one database: the console creates a clinic and shows the link, the owner joins through the API process, the console's checklist (through the real Identity door) turns the owner check to PASS, the operator records the seven items, opens the gate, goes live, and the platform chain holds exactly those entries. The fake and Postgres stores run the same contract tests. The tests of two behaviours that need real concurrency run against Postgres: eight simultaneous presses open the clinic once with one event, and a gate close waits for a go-live that already read it as open. Tests that touch the global gate take an advisory lock (`testkit.Exclusive`) and leave the gate untouched.

## Not done, and not verified

- **No clinic-admin Setup page endpoint.** The admin's "what is left" read (`/v1/admin/clinic/readiness`) needs staff authorisation and waits for it; the state table is readable by the API role for that.
- **No evidence file upload**; evidence is a text reference.
- **The clinics list shows no "5 of 9" progress**; only the checklist endpoint has it.
- **Only Identity has a readiness source.** Doctors, services, payments, Google and the rest add theirs as they are built, so today a clinic can go live with only the owner joined and the manual items done. That is a limitation of the order of building, not a decision.
- **Sign-offs are stored on the gate's history** until the S6 register.
- **No push notification** when a clinic goes live; the event is in the outbox for whoever listens.
- A go-live's checks are read once and the activation is not atomic with them (a module's answer can change in between); only the gate is re-read under a lock. A module that must be exact at the instant of opening has to say so and be re-checked inside the activation.
- The web page for all of this does not exist; the endpoints are tested, the page is the web lane's.
