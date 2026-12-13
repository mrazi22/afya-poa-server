package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func full(dsn string) map[string]string {
	return map[string]string{
		"CONSOLE_DATABASE_URL": dsn, "CONSOLE_WEB_BASE": "https://console.afyapoa.example",
		"AFYA_HASH_KEY":           base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)),
		"CONSOLE_KEYCLOAK_ISSUER": "https://keycloak.example/realms/platform", "CONSOLE_KEYCLOAK_CLIENT_ID": "console",
		"CONSOLE_KEYCLOAK_CLIENT_SECRET": "s3cret-value", "CONSOLE_KEYCLOAK_REDIRECT_URI": "https://console.afyapoa.example/auth/callback",
		"CONSOLE_STAFF_KEYCLOAK_ISSUER": "https://keycloak.example/realms/afya", "CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_ID": "afya-admin",
		"CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_SECRET": "s3cret-admin", "AFYA_WEB_BASE": "https://afyapoa.example",
		"INFISICAL_URL": "https://infisical.example", "INFISICAL_CLIENT_ID": "id", "INFISICAL_CLIENT_SECRET": "secret",
		"INFISICAL_PROJECT_ID": "proj", "INFISICAL_ENVIRONMENT": "prod",
	}
}

func TestTheConfigurationNamesEverythingThatIsMissingAndNeverTheValues(t *testing.T) {
	_, err := load(env(nil), needAll)
	if err == nil {
		t.Fatal("an empty environment was accepted")
	}
	for _, name := range []string{"CONSOLE_DATABASE_URL", "CONSOLE_WEB_BASE", "AFYA_HASH_KEY", "CONSOLE_KEYCLOAK_ISSUER", "CONSOLE_KEYCLOAK_CLIENT_SECRET", "CONSOLE_STAFF_KEYCLOAK_ADMIN_CLIENT_SECRET", "AFYA_WEB_BASE", "INFISICAL_CLIENT_SECRET", "INFISICAL_PROJECT_ID"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("%s is not named in %q", name, err)
		}
	}
	for _, optional := range []string{"CONSOLE_ADDR", "INFISICAL_SECRET_PATH"} {
		if strings.Contains(err.Error(), optional) {
			t.Errorf("%s is optional but is named as missing", optional)
		}
	}

	m := full("postgres://console:pw@db/afya")
	cfg, err := load(env(m), needAll)
	if err != nil || cfg.Addr != ":8081" || len(cfg.HashKey) != 32 {
		t.Fatalf("a full environment: %+v, %v", cfg, err)
	}
	m["AFYA_HASH_KEY"] = "not base64 !!"
	if _, err := load(env(m), needAll); err == nil || strings.Contains(err.Error(), "not base64") {
		t.Errorf("a bad key: %v", err) // the message names the variable and never prints its value
	}
	// The operator commands need the database and nothing else.
	if cfg, err := load(env(map[string]string{"CONSOLE_DATABASE_URL": "postgres://x"}), needDatabase); err != nil || cfg.DatabaseURL == "" {
		t.Errorf("database only: %v", err)
	}
	if _, err := load(env(nil), needDatabase); err == nil {
		t.Error("no database address was accepted")
	}
}

func TestBadArgumentsPrintTheUsageAndTouchNothing(t *testing.T) {
	for _, args := range [][]string{{"nonsense"}, {"serve", "extra"}, {"operator"}, {"operator", "add"}, {"operator", "add", "only-a-subject"},
		{"operator", "remove", "x"}, {"operator", "disable"}, {"operator", "enable", "a", "b"}} {
		var out, errb bytes.Buffer
		if code := run(context.Background(), args, env(nil), &out, &errb); code != 2 || !strings.Contains(errb.String(), "usage:") || out.Len() != 0 {
			t.Errorf("%v: exit %d, stderr %q", args, code, errb.String())
		}
	}
	var errb bytes.Buffer
	if code := run(context.Background(), []string{"operator", "disable", "x"}, env(nil), &bytes.Buffer{}, &errb); code != 2 || !strings.Contains(errb.String(), "CONSOLE_DATABASE_URL") {
		t.Errorf("no database: exit %d, %q", code, errb.String())
	}
	if code := run(context.Background(), []string{"serve"}, env(nil), &bytes.Buffer{}, &errb); code != 2 {
		t.Errorf("serving with no configuration: exit %d", code)
	}
}

func migrated(t *testing.T) string {
	t.Helper()
	testkit.Postgres(t) // skips without a test database
	dsn := os.Getenv("TEST_DATABASE_URL")
	if err := db.Migrate(context.Background(), dsn, wiring.Migrations()); err != nil {
		t.Fatal(err)
	}
	return dsn
}

func TestTheOperatorCommandsListEnableAndDisable(t *testing.T) {
	dsn := migrated(t)
	e := env(map[string]string{"CONSOLE_DATABASE_URL": dsn})
	subject := "kc-" + ids.New().String()
	t.Cleanup(func() {
		pool, _ := testkit.Postgres(t)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tenancy.operator WHERE subject = $1`, subject)
	})
	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		return run(context.Background(), append([]string{"operator"}, args...), e, &out, &errb), out.String(), errb.String()
	}
	if code, out, errs := do("add", subject, "Dr", "Operator"); code != 0 || !strings.Contains(out, "done") {
		t.Fatalf("add: %d %q %q", code, out, errs)
	}
	if code, _, errs := do("add", subject, "Again"); code != 1 || !strings.Contains(errs, "already listed") {
		t.Errorf("add twice: %d %q", code, errs)
	}
	if code, _, errs := do("disable", subject); code != 0 {
		t.Errorf("disable: %d %q", code, errs)
	}
	if code, _, errs := do("enable", subject); code != 0 {
		t.Errorf("enable: %d %q", code, errs)
	}
	if code, _, errs := do("disable", "kc-nobody"); code != 1 || !strings.Contains(errs, "no operator is listed") {
		t.Errorf("disable a stranger: %d %q", code, errs)
	}
	if code, _, errs := do("add", "", "Name"); code != 1 {
		t.Errorf("add no subject: %d %q", code, errs)
	}
}

func TestTheConsoleBuildsAndServesItsOwnRoutesOnly(t *testing.T) {
	dsn := migrated(t)
	cfg, err := load(env(full(dsn)), needAll)
	if err != nil {
		t.Fatal(err)
	}
	h, _, closeAll, err := build(context.Background(), cfg, slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/login", nil))
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || !strings.HasPrefix(loc, "https://keycloak.example/realms/platform/protocol/openid-connect/auth?") ||
		!strings.Contains(loc, "code_challenge_method=S256") || strings.Contains(loc, "s3cret-value") {
		t.Errorf("login: %d to %q", rec.Code, loc)
	}
	for _, path := range []string{"/v1/platform/clinics", "/v1/platform/health"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", path, rec.Code)
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/public/clinics/mercy/entry", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("the console serves the public entry page: %d", rec.Code)
	}

	// A configuration that cannot work stops the build, with the reason and without the secret.
	bad := full(dsn)
	bad["CONSOLE_KEYCLOAK_ISSUER"] = "not a url"
	if cfg, err := load(env(bad), needAll); err == nil {
		if _, _, _, err := build(context.Background(), cfg, slog.Default()); err == nil {
			t.Error("a bad issuer was accepted")
		}
	}
	bad = full(dsn)
	bad["INFISICAL_URL"] = "http://infisical.example" // http is only for localhost
	cfg, _ = load(env(bad), needAll)
	if _, _, _, err := build(context.Background(), cfg, slog.Default()); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("an insecure secrets store: %v", err)
	}
}
