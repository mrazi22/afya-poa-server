# A clinic has been waiting to go live for more than 30 days

Alert: `clinic_pending_too_long` (NOTICE).

Nothing is broken; the clinic's setup is not finished or it is not ready to open.

1. `GET /v1/platform/clinics/{id}/checklist`: which automatic checks fail and which manual ones are not yet recorded.
2. If the owner has not joined, see `lost-owner.md`. If a creation step failed, see `stuck-saga.md`.
3. If the clinic has gone quiet, ask the person who signed it up whether they still want it. A clinic that will not open can be left PENDING_SETUP at no cost, or removed as a demo would be if it never held real data; a REAL clinic with no data can be exited like any other (ADR 0017).
4. The alert clears when the clinic goes live or is archived.
