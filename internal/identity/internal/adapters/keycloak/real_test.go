package keycloak_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/keycloak"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

// These tests run the adapters against the real Keycloak of the development stack
// (`task up:keycloak`). They skip unless TEST_KEYCLOAK_URL is set, for example
// TEST_KEYCLOAK_URL=http://localhost:8180. The users, clients and secrets are the throwaway ones in
// deploy/dev/keycloak/gen_realms.py; there is nothing to configure.

// realClient makes the adapter for one development realm.
func realClient(t *testing.T, realm, clientID, secret, redirect string) *keycloak.OIDC {
	t.Helper()
	o, err := keycloak.New(keycloak.Config{Issuer: testkit.KeycloakBase(t) + "/realms/" + realm, ClientID: clientID, ClientSecret: secret, RedirectURI: redirect})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestARealKeycloakSignsAStaffMemberInWithASecondFactor(t *testing.T) {
	const redirect = "http://localhost:8080/auth/callback"
	o := realClient(t, "afya", "afya-api", "afya-api-dev-secret", redirect)
	const state, nonce, verifier = "state-1", "nonce-1", "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	authURL := o.AuthURL(ports.AuthRequest{State: state, Nonce: nonce, Challenge: challengeOf(verifier)})
	q := testkit.KeycloakSignIn(t, authURL, redirect, "dr.test", "dev-password-1")
	if q.Get("state") != state || q.Get("code") == "" {
		t.Fatalf("callback query = %v", q)
	}
	got, err := o.Exchange(context.Background(), q.Get("code"), verifier, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject == "" || got.Email != "dr.test@afyapoa.example" || !got.EmailVerified || got.Name != "Dr Test" {
		t.Errorf("claims = %+v", got)
	}
	if !got.MFA {
		t.Errorf("a password and a one-time password did not count as a second factor: %+v (check what Keycloak puts in amr and acr)", got)
	}
	if d := time.Since(got.AuthTime); d < 0 || d > time.Minute {
		t.Errorf("auth_time = %v, %v ago", got.AuthTime, d)
	}
	// The code is single use.
	if _, err := o.Exchange(context.Background(), q.Get("code"), verifier, nonce); err == nil {
		t.Error("an authorisation code was used twice")
	}
	// A wrong verifier is refused by Keycloak itself (PKCE).
	q2 := testkit.KeycloakSignIn(t, o.AuthURL(ports.AuthRequest{State: "s2", Nonce: "n2", Challenge: challengeOf(verifier)}), redirect, "dr.test", "dev-password-1")
	if _, err := o.Exchange(context.Background(), q2.Get("code"), "not-the-verifier-but-long-enough-to-be-a-verifier-0000", "n2"); err == nil {
		t.Error("a code was exchanged with the wrong PKCE verifier")
	}
}

func TestARealKeycloakSignsAnOperatorInToThePlatformRealm(t *testing.T) {
	const redirect = "http://localhost:8081/auth/callback"
	o := realClient(t, "platform", "console", "console-dev-secret", redirect)
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	q := testkit.KeycloakSignIn(t, o.AuthURL(ports.AuthRequest{State: "st", Nonce: "nn", Challenge: challengeOf(verifier)}), redirect, "operator.test", "dev-password-2")
	got, err := o.Exchange(context.Background(), q.Get("code"), verifier, "nn")
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject == "" || !got.MFA || got.Email != "operator.test@afyapoa.example" {
		t.Errorf("claims = %+v", got)
	}
}

func TestARealKeycloaksAdminAPIMakesOrganisationsAndSwitchesAccountsOff(t *testing.T) {
	base := testkit.KeycloakBase(t)
	a, err := keycloak.NewAdmin(keycloak.AdminConfig{Issuer: base + "/realms/afya", ClientID: "afya-admin", ClientSecret: "afya-admin-dev-secret"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	clinic := ids.New()
	alias := "real-" + clinic.String()[24:]
	if err := a.EnsureOrganisation(ctx, clinic, alias, "Real Test Clinic"); err != nil {
		t.Fatalf("making the organisation: %v", err)
	}
	if err := a.EnsureOrganisation(ctx, clinic, alias, "Real Test Clinic"); err != nil {
		t.Errorf("making it again (a 409 is what was wanted): %v", err)
	}
	// Two clinics may share a display name: each still gets its own organisation.
	clinic2 := ids.New()
	alias2 := "real-" + clinic2.String()[24:]
	if err := a.EnsureOrganisation(ctx, clinic2, alias2, "Real Test Clinic"); err != nil {
		t.Fatalf("a second clinic with the same display name: %v", err)
	}
	// Another clinic asking for the first one's alias is refused, not quietly accepted.
	if err := a.EnsureOrganisation(ctx, ids.New(), alias, "Someone Else"); err == nil {
		t.Error("an organisation of another clinic was taken as this clinic's own")
	}
	// Keycloak's search matches names, not aliases, so list them and find ours.
	var orgs []struct {
		ID    string `json:"id"`
		Alias string `json:"alias"`
	}
	if err := json.Unmarshal([]byte(adminGet(t, base, "/organizations?search=real-&max=200")), &orgs); err != nil {
		t.Fatal(err)
	}
	var found string
	for _, o := range orgs {
		if o.Alias == alias {
			found = o.ID
		}
	}
	if found == "" {
		t.Fatalf("the organisation %q is not among %d Keycloak lists", alias, len(orgs))
	}
	if one := adminGet(t, base, "/organizations/"+found); !strings.Contains(one, clinic.String()) {
		t.Errorf("the organisation does not carry the clinic id: %s", one)
	}

	var users []struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(adminGet(t, base, "/users?username=dr.test&exact=true")), &users); err != nil || len(users) != 1 {
		t.Fatalf("looking up the test user: %v, %d found", err, len(users))
	}
	t.Cleanup(func() { _ = a.SetEnabled(ctx, users[0].ID, true) })
	if err := a.SetEnabled(ctx, users[0].ID, false); err != nil {
		t.Fatalf("switching the account off: %v", err)
	}
	if got := adminGet(t, base, "/users/"+users[0].ID); !strings.Contains(got, `"enabled":false`) {
		t.Errorf("the account after switching it off: %s", got)
	}
	if err := a.SetEnabled(ctx, users[0].ID, true); err != nil {
		t.Fatalf("switching it back on: %v", err)
	}
	if got := adminGet(t, base, "/users/"+users[0].ID); !strings.Contains(got, `"enabled":true`) {
		t.Errorf("the account after switching it on: %s", got)
	}
	// The switch left the other fields alone.
	if got := adminGet(t, base, "/users/"+users[0].ID); !strings.Contains(got, `"email":"dr.test@afyapoa.example"`) {
		t.Errorf("a partial update changed the account: %s", got)
	}
}

// adminGet reads the staff realm's admin API with a token of the admin client.
func adminGet(t *testing.T, base, path string) string {
	t.Helper()
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {"afya-admin"}, "client_secret": {"afya-admin-dev-secret"}}
	resp, err := http.PostForm(base+"/realms/afya/protocol/openid-connect/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	req, _ := http.NewRequest("GET", base+"/admin/realms/afya"+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	b, _ := io.ReadAll(r2.Body)
	if r2.StatusCode != 200 {
		t.Fatalf("GET %s answered %d: %s", path, r2.StatusCode, b)
	}
	return string(b)
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
