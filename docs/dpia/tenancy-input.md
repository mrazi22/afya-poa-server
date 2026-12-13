# Input to the data protection impact assessment: Tenancy and the Console

Written for Tenancy S8 (2026-12-13). It states what the Tenancy module and the Console do with personal data, which protections are in the code and where they are tested, and what is not covered. It is **input** for whoever writes the assessment (the controller, with the platform's lawyer); it decides nothing about lawful basis, roles or retention periods, and it names the law only as "the data protection law that applies in Kenya (the Data Protection Act, 2019, to be confirmed by the lawyer)".

## 1. What this module is, and is not

Tenancy keeps the platform's registry of clinics, their keys, their plans and invoices, the platform operators' console, and the way a clinic leaves. It holds **no patient data and no clinical data**. Every clinical module (Intake, Consultation, Records, Messaging, Payments, Reviews) is separate and out of scope here, except that Tenancy is what keeps one clinic's data from another's (section 4) and orchestrates export and erasure across them (section 5). Those modules need their own input; none exists yet.

## 2. Personal data Tenancy holds

| Where | Data | Whose | Why | Kept |
| --- | --- | --- | --- | --- |
| `tenancy.clinic` | legal name, display name, address, public phone, contact e-mail, facility registration number, tax PIN | the clinic (a person where it is a sole practitioner) | to run the account, show the clinic's public page, invoice | until the clinic is erased; then names, address, phone, e-mails and numbers are blanked and the slug and history stay |
| `tenancy.clinic.owner_email` | the first owner's e-mail | the owner | to send the first invitation | cleared as soon as Identity has set the owner up (the saga step) |
| `tenancy.operator`, `console_session`, `console_login` | the operator's Keycloak subject, display name, last login; a keyed hash of the session cookie; sign-in state | platform staff | who may use the console | operators stay while listed; sessions expire (20 minutes idle, 8 hours at most); sign-in state is short-lived |
| `tenancy.status_history`, `manual_check_history`, `platform_setting_history`, invoices, payments, credit notes | who (an operator or `owner:<id>`), when, why, notes of up to 500 characters | operators and owners | the record that makes each change answerable | with the clinic; the history of a deleted clinic is kept (design TC13) |
| `tenancy.clinic_key` | the version and state of each clinic's key (the key itself is in the secrets store, Infisical) | the clinic | sealing the clinic's data | destroyed last in an erasure |
| `tenancy.export_bundle`, `export_part`, `erasure` | who asked and confirmed, times, a manifest (names, sizes and checksums of files, not their content) | owners and operators | the exit | the bundle expires after 30 days; an erasure row stays as the record |
| the platform audit chain and each clinic's chain (Audit) | an entry for each change, with the actor and the clinic id | operators and owners | accountability | Audit's retention, not Tenancy's |
| logs | the clinic id, a request id, an error; never a name, contact or message | | operation | the log store's retention (to be set) |

What is **not** kept: passwords or second factors (Keycloak holds them), a session cookie's value (only a keyed hash), an invitation link (only a hash), a module's error text (a fixed sentence is stored; the real text is in the log only).

## 3. Who can see it

- **A clinic's staff:** the API's database role can read only its own clinic's row, and of that row every column except the first owner's e-mail (which is cleared once used); what the API then shows a person is narrower still (the public page shows the name and phone; the staff pages the clinic's own details). Only the owner can see the exit and its bundles.
- **Platform operators:** every clinic's registry data through the console, which shows counts and statuses, never a clinic's clinical data (the console's database role has no right on a clinical table: test T16 and the rights check in `go run ./tools/rlslint`).
- **The people who run the database and the servers:** everything, as any administrator would. This is the largest residual risk and is not a software control (section 7).

## 4. Keeping one clinic's data from another's (isolation)

Controls: forced row-level security on every clinic table with one reviewed policy; the clinic of a request set in one place only (`tenant.InTx`, checked by an architecture test); two database roles that cannot become each other or the owner; a build-time check that fails a migration that forgets any of it; a generated leak test per table; composite keys so a row cannot point at another clinic's row; every SQL statement fixed text with values as parameters (checked by test); and a log line that names any call made with no clinic.

The isolation penetration test (Tenancy S8, `internal/wiring/isolation_pentest_test.go`) attacks these from the real database logins (not a superuser pretending), from a signed-in clinic's HTTP requests, and from the schema. Its findings and fixes are in ADR 0019. **What it found:** three foreign keys between clinic tables named only the parent's id, so one clinic could have pointed a row at another's export; they are fixed (migration 0010) and the test now lists every such key. **What it cannot remove:** anything able to run arbitrary SQL as the API's login can name any clinic. The assessment should treat the API's database credential as the key to every clinic's data in that database.

## 5. Export and erasure (the clinic's and the data subject's rights as far as Tenancy goes)

- **Export:** the owner can export the whole clinic at any time; each module writes its part, sealed with the clinic's key; a bundle is checked against a manifest before it is ever offered and again when downloaded; nothing is offered as complete unless every required module's part is.
- **Erasure:** after the owner's typed confirmation of a complete export and 14 days, an operator types the clinic's name again; each module erases its data, then the object store's files, and only then is the key destroyed. The key is destroyed last so that a stopped erasure never leaves data that can no longer be read.
- **Data subjects' own requests** (a patient asking for their records) are the clinical modules', not Tenancy's.
- **Not yet true:** no clinical module takes part yet. Until each registers an exporter and an eraser (and is added to the required list) production refuses to export or erase, which is the safe direction but means the promise is not yet kept.

## 6. Residual and open risks, for the assessment to rate

| # | Risk | State |
| --- | --- | --- |
| 1 | An administrator or an attacker with the API's database credential reads every clinic's data | Not removable by this module. Needs: the credential held only by the API process and rotated; a separate login per process (Identity S6); database access logged and reviewed; hosting terms (the sign-off is already a go-live gate) |
| 2 | **Backups.** A backup taken before an erasure holds the plain registry columns until the backup expires. Sealed data in a backup is unreadable once the key is destroyed, but only if the key is not in a backup too (Infisical's own backup) | **Not decided.** Needs a backup retention period and a statement of whether the secrets store is backed up |
| 3 | Plain registry data (contact details, tax PIN) is not sealed with the clinic's key because the registry is needed before the key and for the public page | Accepted for now. Needs the lawyer's view on whether a sole practitioner's details need more |
| 4 | An erasure that a module cannot finish stays stuck (alert `exit_saga_stuck`, a CRITICAL page, and a runbook) | Detected, not self-healing. A person presses Erase again; there is no deadline set for resolution |
| 5 | The long-stop when an owner never answers after an archive (design case 13) | A term for the processor agreement, not set |
| 6 | Operators can see and change every clinic's plans and invoices | Every operator action is on the platform audit chain with a fresh second factor; there is no review of the chain yet (Audit S8) |
| 7 | The console's session is a cookie in an operator's browser | 20-minute idle limit, 8-hour absolute limit, second factor on every sensitive action; a stolen live cookie is a stolen session until it expires or is revoked |
| 8 | A lost owner cannot be replaced (no "new owner" door) | A defect for a later step; the runbook says not to work around it in the database |
| 9 | Logs and Sentry could receive personal data if a future change logs more than ids | Rule: ids only; reviewed in each change; no automated check yet |
| 10 | Alerts exist and are written to the log, but nothing yet pages a person | Needs the log shipping and paging set up where the platform is hosted |

## 7. What would change this

A second hosting provider, a module that stores personal data in Tenancy's tables, a change that lets a clinic's staff see the registry columns now hidden from them, or any step that sends Tenancy's data outside Kenya (the secrets store and the object store are the two places to check first).
