# Development Infisical

Infisical holds each clinic's key. `task up:infisical` starts it on <http://localhost:8200> with its
own Postgres and Redis. The encryption values in `compose.dev.yml` are throwaway development ones.

Infisical has no seed file, so the first start needs you to make three things by hand. They are
credentials and I (Claude) do not make accounts or handle passwords. Menu names can differ a little
between Infisical versions.

1. **The login.** Open <http://localhost:8200>, choose to sign up with an email and a password of your
   own, and make an organisation (any name).
2. **A project and its id.** Make a project of the "Secrets Management" kind, for example
   `afya-poa-dev`. Open Project Settings and copy the **Project ID**. The environment `dev`
   ("Development") exists by default; the key paths use `/`.
3. **A machine identity.** Organisation settings, Access Control, Machine Identities, Create. Name it
   `afya-server`, role Member. Open it, add the **Universal Auth** method, and create a **client secret**;
   copy the **Client ID** and the **Client Secret** (the secret is shown once). Then open the project,
   Access Control, Machine Identities, add `afya-server` with a role that can create and read secrets
   in the `dev` environment (Developer is enough).

Keep the three values (project id, client id, client secret) somewhere private. Do not put them in the
repository or in `.env.example`. To run the test of the real adapter, set them in your own shell (or load
them from a file kept outside the repository):

```powershell
$env:TEST_INFISICAL_URL = "http://localhost:8200"
$env:TEST_INFISICAL_PROJECT_ID = "<project id>"
$env:TEST_INFISICAL_CLIENT_ID = "<client id>"
$env:TEST_INFISICAL_CLIENT_SECRET = "<client secret>"
$env:TEST_INFISICAL_ENV = "dev"
go test ./internal/tenancy/internal/adapters/infisical/ -run Real -count=1 -v
```

With `TEST_KEYCLOAK_URL=http://localhost:8180` also set, `go test ./internal/wiring/ -run RealInfisical` sets a
clinic up with both real services. The adapter uses `/api/v3/secrets/raw/{name}`; the `latest-postgres` image
has no v4 route.

The console process reads the same values as `INFISICAL_URL`, `INFISICAL_PROJECT_ID`,
`INFISICAL_CLIENT_ID`, `INFISICAL_CLIENT_SECRET` and `INFISICAL_ENVIRONMENT` (see `.env.example`).
For production they come from the secrets store of the host, never from a file in the repository.
