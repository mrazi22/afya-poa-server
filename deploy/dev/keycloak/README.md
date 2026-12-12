# Development Keycloak

`task up:keycloak` starts Keycloak 26.4 on <http://localhost:8180> and imports two realms from this
folder on first start. **Everything in them is a throwaway development value, published on
purpose.** Nothing here is used in production.

| | Staff realm `afya` | Console realm `platform` |
|---|---|---|
| Sign-in client | `afya-api`, secret `afya-api-dev-secret`, redirect `http://localhost:8080/auth/callback` | `console`, secret `console-dev-secret`, redirect `http://localhost:8081/auth/callback` |
| Test user | `dr.test`, password `dev-password-1` | `operator.test`, password `dev-password-2` |
| Admin client | `afya-admin`, secret `afya-admin-dev-secret` (organisations and users) | none |
| Admin console | <http://localhost:8180>, user `admin`, password `admin_dev` (master realm) | same |

Both test users have a one-time-password device whose secret is `afya-dev-only-totp-secret`
(`internal/platform/testkit` computes the codes, so the tests need nothing from you). To sign in by
hand, add that secret to an authenticator app as a manual key, entering the text as is.

## How the second factor shows up in the token

The browser flow of both realms is a level-of-authentication flow: the password is level 1 and the
one-time password is level 2, asked for on every sign-in (`loa-max-age` 0), and the clients default to
level 2. Keycloak 26.4 then puts `"acr": "2"` and `auth_time` in the ID token and **no `amr`**, which
is what `keycloak.Config.MFAACR` (default `["2", "mfa"]`) recognises. A stock realm without this flow
issues `acr` "1" after a password, and Identity refuses that sign-in. When the production realm is
made, it needs the same flow; `gen_realms.py` is the reference.

## Changing the realms

Edit `gen_realms.py`, run `python gen_realms.py`, then `task reset` (deletes the local data) and
`task up:keycloak`. The import skips a realm that already exists.

## The tests that use it

```
task up:keycloak
task test:real
```

`TEST_KEYCLOAK_URL=http://localhost:8180` makes the opt-in tests run: a staff sign-in and an operator
sign-in with a real one-time password, the admin API (organisations, switching an account off), a clinic
set up through the saga, and the console's whole sign-in. Without it they skip.
