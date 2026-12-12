# 0012: The console shows the first owner's link instead of mailing it

Date: 2026-12-12. Status: accepted (for now; Messaging replaces the hand-over later).

## Context

Setting a clinic up writes an invitation for its first owner (ADR 0011). Delivering it by mail is Messaging's, and Messaging is not built, so the console process had a mailer that refused and a new clinic stopped at PENDING_SETUP. The user's decision: for now the operator is shown the link and passes it on; and the operator should be able to tell when the owner has taken it up.

## Decision

- **The link goes back to the operator.** With no mailer, Identity's `SetUpClinic` writes the invitation and returns the link. The saga carries it in its answer (`Provisioning.OwnerInvitation`), and the console's create and setup responses include `owner_invitation: {link, expires_at}`. The answer is `Cache-Control: no-store` (the shared middleware already says so for every response; the handlers say it again because this one carries a credential), and the link is not logged.
- **It is shown once.** Identity stores only a hash of the token, so a link cannot be read back. A call that finds the work already done returns no link. The link is set in the answer even when a later saga step failed, since it exists nowhere else.
- **A fresh link replaces the old one.** `POST /v1/platform/clinics/{id}/owner-invitation` makes a new link for a clinic whose owner has not joined: for when the page was closed, the link ran out, or it went to the wrong place. It needs the same fresh second factor as creating a clinic and is written to the platform's chain (`tenancy.clinic.owner_link_issued`) before the link is made; the link itself is in no entry. The database copies the sealed address from the clinic's latest owner invitation, so Tenancy, which cleared the address after the first set-up, does not have to keep it. For a clinic whose owner has joined it answers `{"joined": true}` and writes nothing. A clinic whose set-up never wrote an invitation answers 409 `no_invitation` (run its setup).
- **Only one owner link is live.** Both door functions void the clinic's unused OWNER invitations (their end moves to just after their start) before writing the new one, so asking again kills a link that may have leaked. A used invitation is left as the record of how the owner joined. This was found by a test: the first version let an earlier unused link keep working.
- **Where the owner stands.** `GET /v1/platform/clinics/{id}/owner` answers `none`, `waiting` (with when the link runs out), `expired` or `joined` (with when). It reads one more reviewed door function, `identity.owner_state`, and carries no address and no link. This is the "notification" for now: the operator sees `joined` when they look. A push to the operator waits for Messaging.

## The door, extended

Two more `SECURITY DEFINER` functions on the same narrow owner role as `invite_first_owner`: `identity.reinvite_first_owner` and `identity.owner_state`. The role gains: read of OWNER invitations (policy `provisioner_read`, seven columns), the creation time of an active owner's membership, and update of one column (`expires_at`) on unused OWNER invitations (policy `provisioner_void`). All are in the lint's door-policy list with their exact text, and the functions are in its definer list. The console role still has no right on any Identity table; a test tries nine ways to read or write them directly.

## What the owner does with the link

Nothing changed on the owner's side: the link opens `/c/{slug}/staff/accept?token=…`, the owner signs in with Keycloak and a second factor, and the invitation is accepted. A test runs both processes over one database: the console shows the link, the API process takes the owner in with the fresh one, the first is refused, and the console then reads `joined`.

## Not verified, and not done

- **No push notification.** Nothing tells the operator when the owner joins; the operator has to look at `/owner`. That needs Messaging (or a platform inbox).
- The console's web page that shows the link does not exist yet; the endpoints are tested, the page is the web lane's.
- The invitation expires after seven days (`InvitationLifetime`); the operator is not warned before then.
- The staff accept page has never been driven by a real browser against the real Keycloak; the adapters and the HTTP handlers were each exercised, not the whole visit.
- A link in an answer is as safe as the operator's session and screen. It is a credential for the owner role until used or replaced; it should be passed on privately and the operator should ask for a fresh one if in doubt.
