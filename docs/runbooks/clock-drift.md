# The database's clock and the console's differ

Alert: `clock_drift` (CRITICAL, when they differ by more than a minute).

Billing days, due dates, the 90-day archive clock and the 14-day cooling-off all use server time (billing days in Africa/Nairobi). A clock that is wrong moves invoices, suspensions and erasures by the amount it is wrong, so do not run the billing jobs, issue invoices or erase a clinic until it is fixed.

1. On the console's host and on the database's host, compare the time with an NTP source. The console's log line `tenancy: alert firing` for `clock_drift` is in the console's own time.
2. Fix the host that is wrong: enable and restart the time service (`timedatectl set-ntp true`, `systemctl restart systemd-timesyncd` or chrony, according to the host). On a virtual machine a pause or a restore from a snapshot is the usual cause.
3. After the fix, check that nothing was moved wrongly while the clock was out: look at `GET /v1/platform/invoices` for invoices issued with a wrong date and at the clinics' histories for a status change in that window. A suspension that a wrong clock caused is `wrong-suspension.md`.
4. The alert clears on the next pass (within five minutes) when the difference is a minute or less.
