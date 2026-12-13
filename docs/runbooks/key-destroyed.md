# A clinic's key was destroyed

Alert: `key_destroyed` (NOTICE, for a day after the destruction).

Destroying a clinic's key is the last step of an erasure and is irreversible: the clinic's sealed data can never be read again. The alert exists so a second person knows it happened and that it was meant.

1. Open the clinic (`GET /v1/platform/clinics/{id}`): the status is DELETED, the history shows the archive, the owner's confirmation and the operator's erase, and the platform chain has `tenancy.clinic.erasure_started`, `tenancy.clinic.erased` and `tenancy.key.destroyed`, in that order.
2. Check that the operator who erased is the one who should have, and that the owner confirmed an export at least 14 days before (the erasure row shows the bundle and the cooling-off end).
3. **If it was not meant** (the clinic is not in the exit path, or the entries are missing): stop. Treat it as a security incident: revoke the operator's access (`console operator disable <subject>`), keep the logs, and tell the clinic's owner. A destroyed key cannot be brought back; the only remedy is the clinic's own export, if it made one.
4. If it was meant, no action. The alert clears after a day.
