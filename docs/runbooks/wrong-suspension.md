# A clinic is suspended, or about to be, and should not be

Alert: `invoice_overdue` (an issued invoice is more than 7 days past its due date). Also the page for "a clinic was suspended by mistake" (design case 6).

The billing clock moves a clinic to PAST DUE one day after an invoice is late and to SUSPENDED for non-payment (WIND_DOWN: consults already paid finish, nothing new starts) at 14 days. It lifts either when nothing is late. Reinstating is immediate and everything is in the history.

## `invoice_overdue`: before it becomes a suspension

1. `GET /v1/platform/invoices?...` for the clinic, or `GET /v1/platform/clinics/{id}/billing`: which invoice, how late, and whether a payment is recorded against it.
2. Ask the clinic's owner or admin (not through this system) whether they have paid. If they have, record it: `POST /v1/platform/invoices/{id}/payments` with the reference, the amount and the date. Recording a payment re-runs the clock for that clinic at once; a PAST DUE clinic goes back to ACTIVE.
3. If the invoice is wrong, do not wait for the clock: issue a credit note (`POST /v1/platform/invoices/{id}/credit-note`). A credit note that clears the amount has the same effect as a payment. A draft (never issued) is voided instead.
4. If the clinic cannot pay yet and you agree to wait, there is no "pause" button by design: the clock follows the invoice. Record the agreement in the clinic's detail and decide the day to act; the 14th day is the last you can wait without the suspension happening.

## A suspension that is wrong

First read the history (`GET /v1/platform/clinics/{id}`): the reason is shown (`NONPAYMENT`, `CAUSE`, `INCIDENT` or `CLOSURE`).

- **`NONPAYMENT`:** a hand reinstatement would be undone by the clock on its next run, so it is refused. Fix the invoice as above (a recorded payment or a credit note); the clinic is ACTIVE again on that run and the banner goes.
- **`CAUSE` or `INCIDENT` (an operator's suspension):** `POST /v1/platform/clinics/{id}/reinstate` with a note of why. Needs a fresh second factor. The modules return to normal on `clinic.reinstated`. A clinic that is also late for payment is not let off: the clock looks at it again on its next run.
- **`CLOSURE`:** the owner asked for it. It is not a mistake to correct here; if the owner changed their mind, the clinic's state is the exit's (`stuck-saga.md`, and ADR 0017 for what can be reopened and until when).

## What the clinic's staff see meanwhile

A suspended clinic's staff can still sign in and the owner can still export; user commands are refused by the guard even if a module missed the event (design case 8). By design (case 7) money that arrives is still recorded by Payments; that module is not built yet. Tell the owner what happened and when it ends; the console's clinic detail has the exact times.
