package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
)

// TestTheConsoleSignsAnOperatorInThroughARealKeycloak runs the console process's handler, the real
// database and the development Keycloak's platform realm together (task up:keycloak, then
// TEST_KEYCLOAK_URL=http://localhost:8180). It skips unless both are set up.
func TestTheConsoleSignsAnOperatorInThroughARealKeycloak(t *testing.T) {
	kc := testkit.KeycloakBase(t)
	testkit.Postgres(t)
	dsn := os.Getenv("TEST_DATABASE_URL")
	// The console's role without a separate login: the owner's connection asks for the role at start.
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode() + "&options=-c%20role%3Dconsole_role"
	migrated(t)

	env := map[string]string{
		"CONSOLE_DATABASE_URL": u.String(), "CONSOLE_WEB_BASE": "http://localhost:3001",
		"AFYA_HASH_KEY":           base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32)),
		"CONSOLE_KEYCLOAK_ISSUER": kc + "/realms/platform", "CONSOLE_KEYCLOAK_CLIENT_ID": "console",
		"CONSOLE_KEYCLOAK_CLIENT_SECRET": "console-dev-secret", "CONSOLE_KEYCLOAK_REDIRECT_URI": "http://localhost:8081/auth/callback",
		"CONSOLE_STAFF_KEYCLOAK_ISSUER": kc + "/realms/afya", "CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_ID": "afya-admin",
		"CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_SECRET": "afya-admin-dev-secret", "AFYA_WEB_BASE": "http://localhost:3000",
		"INFISICAL_URL": "http://localhost:8200", "INFISICAL_CLIENT_ID": "x", "INFISICAL_CLIENT_SECRET": "x",
		"INFISICAL_PROJECT_ID": "x", "INFISICAL_ENVIRONMENT": "dev",
	}
	cfg, err := load(func(k string) string { return env[k] }, needAll)
	if err != nil {
		t.Fatal(err)
	}
	h, _, closeAll, err := build(context.Background(), cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()
	// The redirect URI registered in the realm is localhost:8081, so serve there.
	ln, err := net.Listen("tcp", "127.0.0.1:8081")
	if err != nil {
		t.Skipf("port 8081 is in use: %v", err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	const base = "http://localhost:8081"

	signIn := func() (callback *http.Response) {
		resp, err := browser.Get(base + "/auth/login")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		to := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(to, kc+"/realms/platform/protocol/openid-connect/auth?") {
			t.Fatalf("/auth/login: %d to %q", resp.StatusCode, to)
		}
		cb := testkit.KeycloakSignIn(t, to, base+"/auth/callback", "operator.test", "dev-password-2")
		resp, err = browser.Get(base + "/auth/callback?" + cb.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}

	// Keycloak knows the operator; the console does not list them yet, so the visit is refused.
	if resp := signIn(); !strings.Contains(resp.Header.Get("Location"), "problem=failed") {
		t.Fatalf("an operator who is not listed was sent to %q", resp.Header.Get("Location"))
	}
	me, err := browser.Get(base + "/v1/platform/me")
	if err != nil {
		t.Fatal(err)
	}
	me.Body.Close()
	if me.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/v1/platform/me after a refused sign-in: %d", me.StatusCode)
	}

	// List them by their Keycloak id, as `console operator add` does, and sign in again.
	subject := keycloakSubject(t, kc, "platform", "operator.test")
	var out, errb bytes.Buffer
	getenv := func(k string) string { return env[k] }
	if code := run(context.Background(), []string{"operator", "add", subject, "Operator", "Test"}, getenv, &out, &errb); code != 0 {
		// Left over from an earlier run of this test (it disables the operator at the end): switch them back on.
		if !strings.Contains(errb.String(), "already listed") {
			t.Fatalf("operator add: %d %s", code, errb.String())
		}
		if code := run(context.Background(), []string{"operator", "enable", subject}, getenv, &out, &errb); code != 0 {
			t.Fatalf("operator enable: %d %s", code, errb.String())
		}
	}
	t.Cleanup(func() {
		_ = run(context.Background(), []string{"operator", "disable", subject}, func(k string) string { return env[k] }, io.Discard, io.Discard)
	})

	if resp := signIn(); !strings.HasPrefix(resp.Header.Get("Location"), "http://localhost:3001") || strings.Contains(resp.Header.Get("Location"), "problem=") {
		t.Fatalf("a listed operator was sent to %q", resp.Header.Get("Location"))
	}
	body := func(path string) (int, string) {
		resp, err := browser.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, b := body("/v1/platform/me"); code != 200 || !strings.Contains(b, `"name":"Operator Test"`) || !strings.Contains(b, `"fresh":true`) {
		t.Errorf("/v1/platform/me: %d %s", code, b)
	}
	if code, b := body("/v1/platform/clinics?limit=5"); code != 200 || !json.Valid([]byte(b)) {
		t.Errorf("/v1/platform/clinics: %d %s", code, b)
	}
	if code, b := body("/v1/platform/health"); code != 200 || !strings.Contains(b, `"operators"`) {
		t.Errorf("/v1/platform/health: %d %s", code, b)
	}
}

// keycloakSubject finds a user's Keycloak id with the master realm's admin account of the
// development stack (admin, admin_dev: a throwaway value published in deploy/compose.dev.yml).
func keycloakSubject(t *testing.T, kc, realm, username string) string {
	t.Helper()
	resp, err := http.PostForm(kc+"/realms/master/protocol/openid-connect/token", url.Values{
		"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {"admin"}, "password": {"admin_dev"}})
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&tok)
	resp.Body.Close()
	req, _ := http.NewRequest("GET", kc+"/admin/realms/"+realm+"/users?exact=true&username="+url.QueryEscape(username), nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Body.Close()
	var users []struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r2.Body).Decode(&users); err != nil || len(users) != 1 {
		t.Fatalf("looking up %s: %v, %d found", username, err, len(users))
	}
	return users[0].ID
}
