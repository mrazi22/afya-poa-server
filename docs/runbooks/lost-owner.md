# A clinic's owner cannot get in, or no one is left to be the owner

There is no alert for this: the owner or the admin tells you.

## The owner never joined, or the link was lost or expired

1. `GET /v1/platform/clinics/{id}/owner` answers `none`, `waiting` (with when the link runs out), `expired` or `joined`. It shows no address and no link.
2. For `waiting` or `expired`: `POST /v1/platform/clinics/{id}/owner-invitation` (a fresh second factor). It makes a new link for the same owner address, voids any unused link at once (so a link that leaked stops working) and writes `tenancy.clinic.owner_link_issued` on the platform chain. The link is shown once, in the answer; it is a credential, so pass it on privately and never paste it into a ticket. Invitations last seven days.
3. Ask the owner to open the link and sign in with their second factor. `GET .../owner` then reads `joined`.

## The owner joined but cannot sign in

- **Keycloak:** the account exists there or it does not. A forgotten password or a lost second factor is reset in Keycloak by the platform's Keycloak administrator, not in this system; Afya Poa never holds either.
- **The clinic's state:** a sealed (ARCHIVED) clinic admits its owner and no one else (the exit's download still works). A DELETED clinic admits nobody. `GET /v1/platform/clinics/{id}` shows the status.
- **A wrong address:** if the invitation went to an address the owner cannot read, there is no way to change the owner's address in the console today. Do not edit the database. Raise it as a defect, and in the meantime the owner can only be reached by a fresh link to the same address.

## The owner has left and there is no one to take over

The clinic's admins cannot become owner (owner is a role only an owner can give, by design). Today there is **no** path to give a clinic a new owner without the old one. Do not work around it in the database. If it happens, decide with the clinic's legal contact what they are entitled to (the processor agreement's long-stop, section 15 of the design) and treat it as a defect to be built: a reviewed "replace the owner" door with two operators and the clinic's written request.

## What to record

Write the clinic's id, the date, who asked and how you checked it was the owner (a call back on the number the clinic registered, never one given in the request) in your own ticket. The console keeps the platform chain entry; it keeps no free-text note for this.
