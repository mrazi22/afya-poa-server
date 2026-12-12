# 0011: Real Keycloak and Infisical in the local stack, and the console's door into Identity

Date: 2026-12-12. Status: accepted.

## Context

ADR 0009 and ADR 0010 listed what had only been tested against stand-ins: Keycloak (an in-process identity provider), Infisical (a fake server written from the documentation), and the console's setup of a clinic in Identity, which could not finish because the console's database role may not touch Identity's tables. Before Tenancy S3 these were taken in turn. This ADR records what running the real services showed and the one design addition, a third reviewed database door.

## What running the real Keycloak showed

The development stack now has Keycloak 26.4 (`task up:keycloak`, profile `keycloak`), with two realms imported from `deploy/dev/keycloak`: `afya` (staff, with the admin client for organisations) and `platform` (the console). Throwaway values only, published on purpose.

- **The second factor arrives as `acr: "2"`, not `amr`.** With a level-of-authentication flow (password level 1, one-time password level 2, asked every time) Keycloak 26.4 puts `acr` "2" and `auth_time` in the ID token and no `amr`. The adapter's default (`MFAACR` `["2", "mfa"]`) matches, so no adapter change was needed. The production realm needs the same flow; a stock realm yields `acr` "1" after a password and is refused. `deploy/dev/keycloak/gen_realms.py` is the reference.
- **An adapter bug that the stand-in could not show.** Keycloak requires organisation names to be unique, and the adapter named each organisation after the clinic's display name and treated any 409 as "already made". Two clinics called "Mercy Clinic" would have left the second without an organisation and without an error. The organisation is now named by the slug (unique and immutable), the display name is its description, and a 409 counts as success only when the existing organisation carries this clinic's id.
- **Verified against the real server:** the authorisation-code flow with PKCE (including a refused wrong verifier and a single-use code), the one-time password, the admin token, creating an organisation (with the `clinic_id` attribute), switching an account off and on with a partial update that leaves the other fields alone, and the console's sign-in end to end.
- **The flaky test.** `TestATokenThatDoesNotCheckIsRefused` (Identity's Keycloak adapter) depended on map iteration order: when the "unpublished key" case ran first, the test identity provider published that key itself. The key set is now fetched with a good token first. 80 consecutive runs pass.

## The console's door into Identity

The console role has no right on Identity's tables (ID15, enforced by the lint). Setting a clinic up still needs the first owner's invitation written there. As with the registry's address lookup and the sign-in's list of a person's clinics, the way through is one reviewed `SECURITY DEFINER` function: `identity.invite_first_owner(...)`, owned by the NOLOGIN role `identity_provisioner`, executable by `console_role` only.

- It writes an **OWNER** invitation and nothing else (the role is fixed in the function and in the policy), and only for a clinic with no active owner; otherwise it writes nothing and says so. The owner role can read three columns of the active owners (policy `provisioner_read`) and insert nine columns of an invitation (policy `provisioner_invite`); both are listed in the lint's door policies with their exact text.
- Everything that is not a database write stays in Go: the Keycloak organisation, sealing the owner's address with the clinic's key (read from Tenancy by the registry's read side, now built on the console's pool in this process), the token and the link. `identity.NewProvisioner` builds this for a process whose pool is the console's; `Module.Provisioner` remains the API-side one that needs a staff sign-in.
- Tenancy needs the provisioner to be built and the provisioner needs Tenancy (for the clinic's key), so `wiring.LateProvisioner` is given to Tenancy empty and filled in. It fails every call until filled in.
- `cmd/console` now also needs the staff realm's issuer and admin client and the clinics' web address (see `.env.example`).

Tested on the real database: the door writes only an OWNER invitation, writes nothing once an owner holds the role, writes again if that owner was revoked, and the console role can read or write nothing else in Identity; the API role cannot call the door. The whole saga runs against the real Keycloak.

## Infisical

The development stack has Infisical (`task up:infisical`, profile `infisical`, with its own Postgres and Redis; the image is about 2.5 GB). Infisical has no seed file, so the login, a project and a machine identity were made by hand in its web page (`deploy/dev/infisical/README.md`); the project id, client id and client secret are kept in a file outside the repository and read by the opt-in tests as `TEST_INFISICAL_*`.

Run against the real server (follow-up to the first version of this ADR):

- **The adapter was calling a route this Infisical does not have.** It used `/api/v4/secrets/{name}` with `projectId`, written from the documentation. The server in the `latest-postgres` image has no v4 secrets API; the working route is `/api/v3/secrets/raw/{name}` with `workspaceId` (the project id). Universal Auth login (`/api/v1/auth/universal-auth/login`) was right. The adapter and its fake now use the v3 raw route.
- **That mistake had hidden itself.** The adapter read any 404 as "the key does not exist", so a missing route looked like a missing key and the first read of the real test passed; only the create failed. The real server gives four different 404s: a missing secret ("Secret with name '...' not found"), a missing route, an environment or folder that is not there, and a project that is not there. Only the first now means "make the key"; the others are errors, so a setup mistake can no longer pass as an empty store (a test for each, and the check was mutation-tested).
- **Verified:** the adapter's create, read, and second-create-keeps-the-first-key against the real server, and a clinic set up through the console's saga with the real Keycloak and the real Infisical together (the key is made in Infisical, the organisation in Keycloak, the owner's invitation written). The tests skip unless the `TEST_INFISICAL_*` values are set.
- **Still not verified:** the production Infisical (its version may differ, so check the route there when it exists), token renewal against a real expiry, and the project-level role: the machine identity has the Developer role, and the narrowest role that can create and read secrets in one environment has not been worked out.

## Not verified, and not done

- **No mail is sent.** *(As merged in PR 11; settled in [ADR 0012](0012-owner-link-shown-to-the-operator.md): the console shows the link to the operator, and a fresh one can be asked for.)* The owner's invitation is written and the Keycloak organisation is made, but delivering the mail is Messaging's, which is not built. The console process uses a stand-in that refuses, so a clinic created through it stops at PENDING_SETUP with its identity step failed, and a retry writes a fresh invitation (the earlier link would have worked but nobody received it). With a recording mailer the whole saga completes (tested). What delivers the mail (the Messaging module, an SMTP adapter, or showing the link to the operator) is a decision for the user.
- The staff-side sign-in of the API process has not been run against the real Keycloak through HTTP: the adapters were, and the console's HTTP path was.
- The production Keycloak realm, its client registrations and the real host names do not exist yet.
- The owner's invitation is still not on the audit trail. *(Showing a fresh link is, ADR 0012; the first invitation is covered by the clinic's creation entry.)*
- Everything listed in ADR 0010 that this does not mention.
