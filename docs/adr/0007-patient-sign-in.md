# 0007: Identity S1 is patient sign-in, with the numbers the design left open chosen and listed

Date: 2026-12-10. Status: accepted.

## Context

Identity S1 (build plan, Phase 1) is "patient code login and sessions with a fake Messaging, a reserved share of the daily code budget, a self-hosted proof-of-work challenge, return-to after re-verification". Patients are not Keycloak users (ID1): a phone code opens a session that proves a phone, and the session is bound to a patient only after the date of birth matches. S0 wrote the schema, the keyed hashing, the limiter and the permission catalogue; S1 writes the use cases on top and the database privileges they need.

S1 is the server's use cases and their adapters. It is not the HTTP layer (see "Not in S1"), so nothing can be reached over the network yet.

## Decisions

### A code, and one answer to every failure

- Six digits, ten minutes, single use, five tries (ID2). Only the newest code for a phone can be tried: asking again replaces the one before, so a patient who is sent two codes uses the second. The newest challenge row is read `FOR UPDATE`, so tries that arrive together are counted one after the other: twenty wrong codes at once leave exactly five tries recorded, and twenty right ones at once make exactly one session (both tests run on the real database and on the in-memory store).
- A wrong, expired, used, never-asked-for or malformed code, a bad phone number typed at the code step and a number that is not a Kenyan mobile are the one error `ErrInvalidCode` (test T3). The check hashes and compares whether or not a challenge exists, so the time taken does not say which phones asked for a code. Asking for a code looks the same for every number: Identity does not know which numbers belong to patients, and the audit entry is the same for all of them.
- What does differ, deliberately, because the patient needs it: a number that is not a Kenyan mobile (before anything is sent), "too many tries, try again in N" (a limit of theirs ran out), "we can't send new codes right now" (the clinic's day of codes is used up, and none of the patient's own limits is what stopped them), "we could not send the code" (Messaging failed). The design's T3 asks for failures to be indistinguishable; I read that as "failures of the code and the session", not "every message on the page". The page copy for these cases is the UX briefs' (UX-P2-3, UX-P2-7); if you want any of them merged into one, it is one line in `refused` and `RequestCode`.
- A code is hashed with its challenge's id, as in S0. The challenge row holds no phone number in any readable form: only the keyed hash it is looked up by. (`phone_enc`, which S0 made `NOT NULL`, is now nullable and the challenge leaves it empty; Messaging gets the number in the message at send time and the session seals its own copy.)

### The numbers

The design gives the phone limits (30-second pause, 5 an hour, 10 a day), the code, the session times and five dates of birth an hour. The rest are my proposals, all in `app.DefaultTuning` and one place to change:

| What | Number | Why |
| --- | --- | --- |
| Codes asked for from one address | 60 an hour, 300 a day | Many patients share one mobile gateway address, so it has to be generous; it stops a script on one machine, not a campaign |
| Codes tried from one address | 120 an hour | A patient types a code a few times; a clinic's waiting room is one address |
| A proof of work is asked for when | the address has had 10 codes in an hour, the phone has had 2, or the clinic has used half of what its patients can use | "An invisible bot challenge when risk rises" (ID3); a phone's third request in an hour is where the pause between codes already shows the page is being pushed |
| The proof of work | 18 leading zero bits (about 260 thousand hashes), valid 2 minutes | About a second on a phone; to tune with real devices |
| A limit running out is noted | once an hour for each limit and key | A flood of refused requests is one audit entry and one alert, not thousands |
| Default budget of codes | 200 a day, 20 percent kept for patients with a booking | The design says the budget exists and is per clinic; the number is the console's to set (Tenancy S1), this is the default when none is set |

Phones, addresses and clinics are counted as keyed hashes, and a refusal on one limit spends nothing on the others.

### The day's budget of codes, with a reserved share

The clinic's bucket is one counter for the Nairobi day (a fixed UTC+3 zone: Kenya has no daylight saving). Its limit is the whole budget for a phone that has an open consult or an appointment in the next 24 hours (asked of Intake and Consultation through `Bookings`), and the budget less the reserved share for everyone else, counting the same codes (UX-P2-7). So a campaign of fake numbers is turned away at 160 codes and the 40 left are for people who have booked. When Bookings cannot say, the phone is treated as having none: the reserved share is a kindness and its failure must not become a failure to sign in.

The clinic's admin is told twice a day at most: at 80 percent of what patients without a booking can use, and when it is all used, as `identity.code_budget_threshold` events (the percentages are of that number because it is the one that matters to the admin). Messaging turns them into the alert later.

### A proof of work with nothing from a third party

The challenge is a signed token (no state on the server): the clinic, the expiry, the difficulty and a nonce, signed together with the phone it was made for, so a solution for one phone or clinic is no use for another and the phone is not in the token. The browser finds a number that, hashed with the token, has enough leading zero bits. A solution can be used again for the same phone until it expires; that is no loss, because a phone gets one code in thirty seconds whatever it has solved, and the point is to make a script that spreads requests over many phones pay for each.

### Sessions

- PHONE_VERIFIED proves a phone and opens no record. BOUND is a verified phone and a patient whose date of birth matched. The actor is the session's own id until it is bound and the patient's id after, with the session id carried either way, so the audit trail names an attempt before the patient is known and never claims more.
- The cookie value is 256 random bits, shown once; only its keyed hash is stored. Every cookie that cannot be used (none, a guess, the wrong clinic's, idle, past its limit, ended) is the one error `ErrNoSession`.
- Fifteen idle minutes and two hours in all, each ending the session at the moment it is reached, the absolute limit winning when both have passed. Only the patient doing something extends the idle time: a page that checks a payment in the background does not keep a session alive on a phone nobody is holding (UX-X-3). A session found past a limit is ended on the spot with the reason.
- The session is looked up in the database on every request. The design allows a cache of up to a minute; not caching is stricter, costs one indexed read, and means an ended session stops at once. It can be added behind `Authenticate` if the read ever shows in a profile.
- Binding is `BindSession`: it succeeds for a session that is not over and is bound to nobody or to the same patient, and fails for any other. `EndSessionsFor` ends every session of a patient at the clinic in the context, for a reason from a closed list (PHONE_CHANGED, MERGED, ADMIN_REVOKED, SUPPORT_REVOKED), and records it.
- Five dates of birth an hour are counted for the phone, not the session, so signing in again does not give a fresh five. The sixth is refused without the lookup and, once an hour, writes an audit entry, raises `identity.dob_locked` for the clinic's admin and `auth.anomaly` for the platform. The event names no phone.

### Return-to after re-verification

The page the patient was on is checked when the code is asked for (one slash, then not a slash or a backslash; printable ASCII only; no backslash, no scheme, at most 200 characters), stored with the challenge and handed back by `VerifyCode`, so the server never has to ask whether a client-supplied address can be trusted. The same rule is a `CHECK` on the column, and a test runs the same values through the Go rule and the database and requires the same answer.

After a re-verification the date of birth is asked again, as it is for any new session: UX-X-3's wording does not say whether a patient who has just proved their phone again may skip it, and skipping it would let a phone prove a patient. This does not weaken anything; if you want it the other way, it needs a design decision, not a code change.

### Audit and events

- Five SECURITY facts: `otp.requested`, `login.succeeded`, `login.failed`, `session.revoked` and `rate_limit.tripped` (`internal/audit/actions_identity.go`). Their subject is an id (challenge, session or patient) and their one reason is a fixed word (a limit's scope, an end reason): no entry holds a phone number, an address, a code or a cookie. Identity records `identity.Fact`s through a port and `internal/wiring` maps each to its action; a test keeps the two lists equal and runs every shape the use cases record through the catalogue.
- Nobody is identified before a code is right, and the audit kinds of actor have no "visitor", so the entries made before that name a PATIENT whose id is the challenge (or the request, when there is none). The alternative is a new actor kind, which is an audit migration; I did not want to widen the audit schema for one module's pre-login moments. If you would rather have it, it is a small change in S2.
- The events go through a new `identity.outbox`, the table `platform/outbox` creates, added to the reviewed list of tables exempt from row-level security with its reason (a queue read by the relay across clinics, ids and times only). The API role may insert into it and nothing else; the relay's own role is later work.

### Neighbours and the fail-closed rule

Sign-in needs Messaging (to send the code), Tenancy (is the clinic open, and its budget), the clinic keys (to seal the phone number so Identity can give it to Intake) and Bookings. None exists yet, so each is a small interface in `identity/patients.go`, with an in-memory fake in the tests and, in `internal/wiring`, a stand-in that refuses: no code is sent, no phone is sealed and no clinic is open to patients. A stand-in that said yes would be a hole; one that says no is only a missing feature. A module built without patient sign-in answers `ErrPatientSignInOff` and accepts no cookie, and a half-configured one (a pool without a hasher) does not build.

### Privileges

The API role may now `INSERT` codes and sessions and `UPDATE` only the columns that change as sign-in goes on: a code's tries and time of use, a session's state, patient, last activity and ending. It still cannot delete, change a hash, lengthen a session or a code, change the number of tries allowed, or move a row to another clinic; a test as `app_role` pins each. A session that has ended now says why, from the closed list, and one that has not does not (`CHECK`).

## Open questions for you

1. **Pre-login audit entries are attributed to a PATIENT whose id is the challenge.** Right for now, or add a visitor kind?
2. **The date of birth is asked again after a re-verification.** Say if UX-X-3 meant otherwise.
3. **Different messages for a bad number, too many tries and the clinic's day used up**, against T3's "indistinguishable".
4. **The numbers above** are mine. The ones most worth a look are the 18-bit puzzle and the 200 a day default.
5. **No 60-second session cache.** Every request reads the session.

## Not in S1

- The HTTP layer: routes, the cookie, the proof-of-work page, the middleware that calls `Authenticate`. It needs Tenancy S1 (a clinic from the address) and the process and `httpx` work, so the use cases are built and tested without it.
- The lost-phone path (REBIND, an email code), staff sign-in (S2), step-up (S3), invitations, doctor registration, support grants (S4 to S5).
- The jobs: pruning `rate_event`, expiring and cleaning codes and sessions, the denied-flood summary (S6). Until then the API role may still delete from `rate_event`.
- A real Messaging `SendNow`, the clinic keys, a real Tenancy policy and Bookings: stand-ins that refuse, as above.
- The process database roles and the outbox relay's role.
- A refusal of the platform operator is still logged but not recorded, until the console's write path exists (Audit S2).

## Consequences

- A code that is requested and then fails to send is kept and counted: the limits and the budget are spent whether or not the SMS arrived, because the attempt cost money before the provider answered.
- Guessing a particular patient's code is 5 tries in a million per code and at most 10 codes a day per phone, so about one in 20,000 a day for an attacker who can make the phone receive codes; the design accepts this (ID2) and the limits above bound the rest.
- The first migration with grants for writes (`0002_patient_login.sql`) is the model for the later steps: each grants itself exactly what it writes, by column where the table has columns that must never change.
