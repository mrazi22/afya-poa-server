package wiring_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests are the console whole: the real tenancy module on the real migrated database as the
// console's role, the real audit module writing the platform's own chain through its one door, the
// real HTTP layer, and stand-ins only for Keycloak, the secrets store and Identity.

const consoleWeb = "https://console.afyapoa.example"

// stubKeycloak is the platform realm: it answers the token exchange with whatever the test set.
type stubKeycloak struct {
	mu   sync.Mutex
	next tenancy.OIDCClaims
	err  error
}

func (k *stubKeycloak) AuthURL(a tenancy.AuthRequest) string {
	return "https://keycloak.test/realms/platform/auth?state=" + url.QueryEscape(a.State)
}
func (k *stubKeycloak) Exchange(context.Context, string, string, string) (tenancy.OIDCClaims, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.next, k.err
}
func (k *stubKeycloak) EndSessionURL(back string) string {
	return "https://keycloak.test/realms/platform/logout?back=" + url.QueryEscape(back)
}

type consoleEnv struct {
	t     *testing.T
	owner *pgxpool.Pool
	mod   *tenancy.Module
	kc    *stubKeycloak
	ident *recordingIdentity
	h     http.Handler
	now   func() time.Time
}

func newConsoleEnv(t *testing.T) *consoleEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{9}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	consolePool := asRole(t, "console_role")
	trail, err := audit.New(audit.Deps{Pool: consolePool, Hasher: hasher})
	if err != nil {
		t.Fatal(err)
	}
	e := &consoleEnv{t: t, owner: owner, kc: &stubKeycloak{}, ident: &recordingIdentity{}, now: time.Now}
	e.mod, err = wiring.Tenancy(wiring.TenancyDeps{
		Vault: &memVault{},
		Console: &tenancy.ConsoleDeps{
			Pool: consolePool, Identity: e.ident,
			SignIn: &tenancy.SignInDeps{OIDC: wiring.ConsoleOIDC(consoleOIDCAdapter{e.kc}), Facts: wiring.ConsoleFacts(trail.Audit()), Hasher: hasher, WebBase: consoleWeb},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = wiring.ConsoleHandler(nil, e.mod)
	return e
}

// consoleOIDCAdapter lets the stub stand where Identity's Keycloak adapter stands: ConsoleOIDC takes
// an identity.OIDC, and the test has no business with Identity's types, so it is bridged by the same
// shape in the test file.
type consoleOIDCAdapter struct{ k *stubKeycloak }

func (c consoleOIDCAdapter) AuthURL(a identity.AuthRequest) string {
	return c.k.AuthURL(tenancy.AuthRequest{State: a.State, Nonce: a.Nonce, Challenge: a.Challenge})
}
func (c consoleOIDCAdapter) Exchange(ctx context.Context, code, verifier, nonce string) (identity.Claims, error) {
	cl, err := c.k.Exchange(ctx, code, verifier, nonce)
	return identity.Claims{Subject: cl.Subject, Name: cl.Name, AuthTime: cl.AuthTime, MFA: cl.MFA}, err
}
func (c consoleOIDCAdapter) EndSessionURL(b string) string { return c.k.EndSessionURL(b) }

func (e *consoleEnv) addOperator(subject string) ids.ID {
	e.t.Helper()
	id, err := e.mod.Operators().Add(context.Background(), subject, "Old Name")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		ctx := context.Background()
		_, _ = e.owner.Exec(ctx, `DELETE FROM tenancy.console_session WHERE operator_id = $1`, id)
		_, _ = e.owner.Exec(ctx, `DELETE FROM tenancy.operator WHERE operator_id = $1`, id)
	})
	return id
}

type resp struct {
	*httptest.ResponseRecorder
}

func (e *consoleEnv) do(method, path, cookie string, body any) resp {
	e.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "198.51.100.7:5555"
	req.Header.Set("User-Agent", "console-test")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" {
		req.Header.Set("Origin", consoleWeb)
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "__Host-afya_console", Value: cookie})
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return resp{w}
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", r.Body.String(), err)
	}
	return m
}

// signIn runs the whole visit as the operator and returns the cookie, or the word the page was sent.
func (e *consoleEnv) signIn(subject string, authTime time.Time, mfa bool) (cookie, problem string) {
	e.t.Helper()
	w := e.do("GET", "/auth/login", "", nil)
	var state *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "__Host-afya_console_state" {
			state = c
		}
	}
	if w.Code != http.StatusFound || state == nil {
		e.t.Fatalf("login: %d", w.Code)
	}
	e.kc.mu.Lock()
	e.kc.next = tenancy.OIDCClaims{Subject: subject, Name: "Dr Operator", AuthTime: authTime, MFA: mfa}
	e.kc.mu.Unlock()
	req := httptest.NewRequest("GET", "/auth/callback?code=c&state="+url.QueryEscape(state.Value), nil)
	req.RemoteAddr = "198.51.100.7:5555"
	req.Header.Set("User-Agent", "console-test")
	req.AddCookie(state)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == "__Host-afya_console" && c.MaxAge >= 0 && c.Value != "" {
			return c.Value, ""
		}
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	return "", loc.Query().Get("problem")
}

// platformTrail returns what the platform's own chain holds for an operator, oldest first.
func (e *consoleEnv) platformTrail(op ids.ID) []trailRow {
	e.t.Helper()
	rows, err := e.owner.Query(context.Background(), `
		SELECT action, category, actor_kind, coalesce(subject_kind, ''), subject_id, request_id, ip_hash IS NOT NULL, ua_hash IS NOT NULL,
		       row_hash IS NOT NULL, clinic_id
		  FROM audit.entry WHERE actor_id = $1 ORDER BY id`, op)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []trailRow
	for rows.Next() {
		var r trailRow
		if err := rows.Scan(&r.Action, &r.Category, &r.ActorKind, &r.SubjectKind, &r.Subject, &r.Request, &r.IP, &r.UA, &r.Hash, &r.Clinic); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

type trailRow struct {
	Action, Category, ActorKind, SubjectKind string
	Subject, Request                         *ids.ID
	IP, UA, Hash                             bool
	Clinic                                   ids.ID
}

func newSubject() string { return "kc-" + ids.New().String() }

func TestTheOperatorSignsInCreatesAClinicAndIsOnThePlatformsOwnChain(t *testing.T) {
	e := newConsoleEnv(t)
	subject := newSubject()
	op := e.addOperator(subject)

	cookie, problem := e.signIn(subject, time.Now(), true)
	if cookie == "" {
		t.Fatalf("sign-in refused: %q", problem)
	}
	me := e.do("GET", "/v1/platform/me", cookie, nil)
	if me.Code != 200 || me.json(t)["name"] != "Dr Operator" || me.json(t)["fresh"] != true {
		t.Fatalf("me: %d %s", me.Code, me.Body.String())
	}

	id := ids.New()
	form := map[string]any{
		"id": id.String(), "slug": "mercy-" + id.String()[24:], "kind": "REAL", "legal_name": "Mercy Medical Services Ltd",
		"display_name": "Mercy Clinic", "owner_email": "owner@mercy.example", "public_phone": "0722 000 000",
	}
	t.Cleanup(func() { (&tenancyEnv{t: t, owner: e.owner}).remove(id) })
	created := e.do("POST", "/v1/platform/clinics", cookie, form)
	if created.Code != http.StatusCreated || created.json(t)["done"] != true {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	if len(e.ident.asked) != 1 || e.ident.asked[0].Clinic != id {
		t.Errorf("Identity was asked %+v", e.ident.asked)
	}

	detail := e.do("GET", "/v1/platform/clinics/"+id.String(), cookie, nil)
	d := detail.json(t)
	steps, _ := d["steps"].([]any)
	if detail.Code != 200 || d["status"] != "PENDING_SETUP" || len(steps) != 4 || d["key_version"] != float64(1) || strings.Contains(detail.Body.String(), "owner@") {
		t.Fatalf("detail: %d %s", detail.Code, detail.Body.String())
	}
	list := e.do("GET", "/v1/platform/clinics?status=PENDING_SETUP&kind=REAL&limit=200", cookie, nil)
	if list.Code != 200 || !strings.Contains(list.Body.String(), id.String()) || strings.Contains(list.Body.String(), "owner@") {
		t.Fatalf("list: %d", list.Code)
	}
	health := e.do("GET", "/v1/platform/health", cookie, nil)
	if health.Code != 200 || health.json(t)["operators"].(float64) < 1 {
		t.Fatalf("health: %d %s", health.Code, health.Body.String())
	}

	// The platform's chain holds the sign-in and the creation, as this operator, with the request and
	// the hashes of where it came from, and nothing is on any clinic's chain.
	trail := e.platformTrail(op)
	if len(trail) != 2 || trail[0].Action != "tenancy.console.login.succeeded" || trail[1].Action != "tenancy.clinic.create_requested" {
		t.Fatalf("the trail: %+v", trail)
	}
	for _, r := range trail {
		if r.Category != "PLATFORM" || r.ActorKind != "PLATFORM" || r.Clinic != (ids.ID{}) || !r.IP || !r.UA || !r.Hash || r.Request == nil {
			t.Errorf("entry %+v", r)
		}
	}
	if trail[1].SubjectKind != "clinic" || trail[1].Subject == nil || *trail[1].Subject != id {
		t.Errorf("the creation's subject: %+v", trail[1])
	}
	// Reads are not on the trail: they are counts and statuses, not patient data.
	if n := len(e.platformTrail(op)); n != 2 {
		t.Errorf("%d entries after reading", n)
	}
}

func TestOnlyAListedOperatorWithASecondFactorGetsIn(t *testing.T) {
	e := newConsoleEnv(t)
	subject := newSubject()
	op := e.addOperator(subject)
	now := time.Now()
	for name, tc := range map[string]struct {
		subject string
		at      time.Time
		mfa     bool
	}{
		"a person Keycloak knows who is not an operator": {newSubject(), now, true},
		"the operator without a second factor":           {subject, now, false},
		"a second factor from the future":                {subject, now.Add(time.Hour), true},
	} {
		if cookie, problem := e.signIn(tc.subject, tc.at, tc.mfa); cookie != "" || problem != "failed" {
			t.Errorf("%s: cookie %q, problem %q", name, cookie, problem)
		}
	}
	if n := len(e.platformTrail(op)); n != 0 {
		t.Errorf("%d entries for sign-ins that were refused", n)
	}

	// Disabling an operator ends their session at once.
	cookie, _ := e.signIn(subject, now, true)
	if r := e.do("GET", "/v1/platform/me", cookie, nil); r.Code != 200 {
		t.Fatalf("me: %d", r.Code)
	}
	if err := e.mod.Operators().Disable(context.Background(), subject); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/v1/platform/me", cookie, nil); r.Code != http.StatusUnauthorized {
		t.Errorf("a disabled operator's session still works: %d", r.Code)
	}
	if cookie, problem := e.signIn(subject, now, true); cookie != "" || problem != "failed" {
		t.Errorf("a disabled operator signed in: %q %q", cookie, problem)
	}
	if err := e.mod.Operators().Enable(context.Background(), subject); err != nil {
		t.Fatal(err)
	}
	if cookie, _ := e.signIn(subject, now, true); cookie == "" {
		t.Error("an enabled operator was refused")
	}
	if err := e.mod.Operators().Disable(context.Background(), "kc-nobody"); !errors.Is(err, tenancy.ErrNotFound) {
		t.Errorf("disabling someone who is not listed: %v", err)
	}
	if _, err := e.mod.Operators().Add(context.Background(), subject, "Again"); !errors.Is(err, tenancy.ErrOperatorExists) {
		t.Errorf("listing an account twice: %v", err)
	}
}

func TestASensitiveActionNeedsASecondFactorFromTheLastFifteenMinutesAndLeavesNoEntry(t *testing.T) {
	e := newConsoleEnv(t)
	subject := newSubject()
	op := e.addOperator(subject)
	// Keycloak says the second factor was given 20 minutes ago (an old single sign-on session).
	cookie, problem := e.signIn(subject, time.Now().Add(-20*time.Minute), true)
	if cookie == "" {
		t.Fatalf("refused: %q", problem)
	}
	id := ids.New()
	form := map[string]any{"id": id.String(), "slug": "stale-" + id.String()[24:], "kind": "REAL", "legal_name": "L", "display_name": "D", "owner_email": "o@x.example"}
	t.Cleanup(func() { (&tenancyEnv{t: t, owner: e.owner}).remove(id) })
	r := e.do("POST", "/v1/platform/clinics", cookie, form)
	if r.Code != http.StatusForbidden || !strings.Contains(r.Body.String(), `"step_up"`) {
		t.Fatalf("create: %d %s", r.Code, r.Body.String())
	}
	if got := e.do("GET", "/v1/platform/clinics/"+id.String(), cookie, nil); got.Code != http.StatusNotFound {
		t.Errorf("the clinic exists: %d", got.Code)
	}
	if n := len(e.platformTrail(op)); n != 1 { // the sign-in only
		t.Errorf("%d entries, want just the sign-in", n)
	}
}

func TestTheConsoleAndTheAPIServeDifferentRoutes(t *testing.T) {
	e := newConsoleEnv(t)
	api := wiring.APIHandler(nil, e.mod) // a module with no API side has no API routes, and never the console's
	for _, path := range []string{"/v1/platform/clinics", "/v1/platform/health", "/v1/platform/me", "/auth/login", "/auth/callback"} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("the API served %s: %d", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/public/clinics/mercy/entry", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("the console served the public entry page: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/healthz: %d", rec.Code)
	}
}

func TestAConsoleBuiltWithoutSignInHasNoRoutesButKeepsItsOperators(t *testing.T) {
	mod, err := wiring.Tenancy(wiring.TenancyDeps{Vault: &memVault{}, Console: &tenancy.ConsoleDeps{Pool: asRole(t, "console_role")}})
	if err != nil {
		t.Fatal(err)
	}
	if len(mod.ConsoleRoutes()) != 0 {
		t.Error("a console with no sign-in has routes")
	}
	// The command line lists operators before any sign-in exists.
	subject := newSubject()
	id, err := mod.Operators().Add(context.Background(), subject, "Listed From The Command Line")
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := migratedPool(t)
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `DELETE FROM tenancy.operator WHERE operator_id = $1`, id)
	})
	// A module with no console side has no operators to manage.
	api, err := wiring.Tenancy(wiring.TenancyDeps{Vault: &memVault{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.Operators().Add(context.Background(), "x", "y"); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("an API-only process manages operators: %v", err)
	}
	if _, err := wiring.Tenancy(wiring.TenancyDeps{Vault: &memVault{}, Console: &tenancy.ConsoleDeps{Pool: asRole(t, "console_role"), SignIn: &tenancy.SignInDeps{}}}); err == nil {
		t.Error("a half-given sign-in started")
	}
}

// A fresh owner link is an operator's action on the platform's chain, written before the link is made.
func TestAFreshOwnerLinkIsOnThePlatformChainBeforeItIsMade(t *testing.T) {
	e := newConsoleEnv(t)
	subject := newSubject()
	op := e.addOperator(subject)
	cookie, problem := e.signIn(subject, time.Now(), true)
	if cookie == "" {
		t.Fatalf("sign-in refused: %q", problem)
	}
	id := ids.New()
	t.Cleanup(func() { (&tenancyEnv{t: t, owner: e.owner}).remove(id) })
	form := map[string]any{
		"id": id.String(), "slug": "link-" + id.String()[24:], "kind": "REAL", "legal_name": "Mercy Medical Services Ltd",
		"display_name": "Mercy Clinic", "owner_email": "owner@mercy.example", "public_phone": "0722 000 000",
	}
	if created := e.do("POST", "/v1/platform/clinics", cookie, form); created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	got := e.do("POST", "/v1/platform/clinics/"+id.String()+"/owner-invitation", cookie, nil)
	inv, _ := got.json(t)["owner_invitation"].(map[string]any)
	if got.Code != 200 || !strings.Contains(fmt.Sprint(inv["link"]), "/staff/accept?token=fresh") || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("a fresh link: %d %s", got.Code, got.Body.String())
	}
	trail := e.platformTrail(op)
	if len(trail) != 3 || trail[2].Action != "tenancy.clinic.owner_link_issued" || trail[2].SubjectKind != "clinic" || trail[2].Subject == nil || *trail[2].Subject != id {
		t.Fatalf("the trail: %+v", trail)
	}
}
