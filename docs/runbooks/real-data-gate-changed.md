# The real-data gate was opened or closed

Alert: `real_data_gate_changed` (NOTICE, for a day after the change).

The gate (`real_data_allowed`) decides whether a REAL clinic may go live. Opening it needs two recorded sign-offs, a fresh second factor and a typed phrase that lists the clinics affected; closing it suspends no one but blocks new go-lives.

1. `GET /v1/platform/settings/real_data_allowed` and `GET /v1/platform/signoffs`: the current value, who changed it, when, and the sign-offs it rested on (the history keeps the evidence).
2. Check the change against what was agreed: the lawyer's and the physician's sign-offs are recorded for the version in force.
3. **If it was opened too early** (design case 14): close it (`PUT /v1/platform/settings/real_data_allowed`). No clinic is suspended; new go-lives are blocked. A clinic that already went live stays live: decide with the clinic's owner and the platform's lawyer whether to suspend it (`wrong-suspension.md` for the mechanics).
4. If it was meant, no action. The alert clears after a day.
