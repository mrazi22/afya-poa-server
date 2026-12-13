# A saga is stuck or failed

Alerts: `setup_step_failed`, `setup_step_stuck` (a clinic's creation), `exit_saga_stuck` (a clinic's export or erasure).

A saga is a list of steps that each stop safely and are repeated without harm. Nothing here needs to be undone: the way forward is always to press the same button again once the cause is gone.

## Creation: `setup_step_failed` or `setup_step_stuck`

1. `GET /v1/platform/clinics/{id}`: the setup shows each step (the Keycloak organisation, the clinic's key, the owner's invitation, and so on), which one is FAILED or PENDING, and since when. The step's error is a fixed sentence; the real reason is in the console's log line `tenancy: a clinic's setup step failed` with the same clinic id.
2. Find the cause in the log, not in the clinic. The usual ones: Keycloak or Infisical is down or its credentials changed (check their health first; ADR 0011), or the Keycloak admin client lost a role.
3. Fix the cause, then `POST /v1/platform/clinics/{id}/setup`. It re-runs only the steps not done and makes no duplicate. A step that was PENDING for over a day is picked up the same way.
4. If the owner's link was lost in the process, `POST /v1/platform/clinics/{id}/owner-invitation` makes a new one and voids the old (see `lost-owner.md`).
5. The alert clears when no step of a REAL clinic is FAILED and none has waited more than a day.

## Exit: `exit_saga_stuck`

CRITICAL because an erasure that stopped half-way leaves a clinic in a state nobody wants to leave for long. The design's rule holds: **the clinic's key is destroyed last**, so a stopped saga never leaves data that can no longer be read.

1. `GET /v1/platform/clinics/{id}/exit` shows the bundle (BUILDING, with each module's part DONE or FAILED) or the erasure (ERASING, with the steps done).
2. **A bundle stuck BUILDING:** a module's exporter fails. The log line `tenancy: a module could not write its part of an export` names the module. Fix it, then press Export again (`POST /v1/platform/clinics/{id}/exports`, or the owner presses theirs): only the parts not done are retried, and the owner is told nothing until the bundle is READY. A partial bundle is never offered as complete.
3. **An erasure stuck ERASING:** the log line `tenancy: the erasure stopped` names the step (a module's eraser, `storage` or `keys`). Fix the cause and press `POST /v1/platform/clinics/{id}/erase` again with the clinic's name typed and a fresh second factor. It resumes, repeats no finished step and writes no second "started" entry. Do not try anything by hand in the database or in the object store.
4. If a module's eraser keeps failing, **stop and do not skip it**. An erasure that skips a module is a breach of the promise made to the owner. Raise it with whoever owns that module.
5. The key's destruction is the last step: if the saga reports only that, the secrets store (Infisical) is the cause; see its status, then press Erase again.
