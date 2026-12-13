# A database call ran with no clinic, or the clinic changed during it

Not a console alert: the API logs it. Search the logs for `alert=missing_tenant_context` or `alert=tenant_context_changed` (log level ERROR, with the runbook's path).

Design case 9: with no clinic set, row-level security returns no rows and writes fail, so **nothing leaks**. The line is how you learn that a route forgot to put the clinic in the context. `tenant_context_changed` is rarer and worse: code inside a clinic's transaction changed the clinic setting, so it may have worked on another clinic's rows; the transaction was rolled back.

1. Take the `request_id` from the line and find the request in the access log: its route and its status (a missing context is a 500 or an empty answer where one was expected).
2. **`missing_tenant_context`:** find the route's handler. A route for a signed-in person gets the clinic from the session guard; a route for a patient from the entry link; a job or webhook from the row it is working on. The fix is a code change plus a test that calls the route with a session of the right clinic. Until it is fixed the route is broken, not exposed.
3. **`tenant_context_changed`:** treat as an incident. Find the code that set `app.clinic_id` (only `tenant.InTx` may; an architecture test forbids anything else), fix it, and check that clinic's audit trail for the window. The rolled-back transaction wrote nothing.
4. A burst across many routes after a deploy means a shared piece (the guard, the pool setup) changed: roll the deploy back first.
5. Also check CI: `go run ./tools/rlslint` must pass on the migrated database, and the generated leak tests must be green. A failed check is a failed build and cannot ship (design case 10).
