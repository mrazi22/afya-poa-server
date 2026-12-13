package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	tenancyhttp "github.com/mrazi22/afya-poa-server/internal/tenancy/internal/http"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

const web = "https://console.afyapoa.example"

type rig struct {
	t      *testing.T
	h      nethttp.Handler
	store  *fake.Store
	cs     *fake.ConsoleStore
	oidc   *fake.OIDC
	facts  *fake.Facts
	reader *fake.Reader
	ident  *fake.Identity
	ready  *fake.Readiness
	clock  *clock.Fake
	logs   *bytes.Buffer
	op     domain.Operator
	// content is the register, the countries and the settings behind the console.
	content *fake.Content
	blobs   *fake.Blobs
	intake  *fake.Module
	notes   *fake.Module
	exit    *app.Exit
}

func newRig(t *testing.T) *rig { return newRigWith(t, nil) }

// newRigWith is the rig with the exit changed before it is built.
func newRigWith(t *testing.T, tweak func(e *app.Exit)) *rig {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC))
	r := &rig{t: t, store: fake.NewStore(clk.Now), cs: fake.NewConsoleStore(), oidc: &fake.OIDC{Issuer: "https://kc.example/realms/platform"},
		facts: &fake.Facts{}, reader: &fake.Reader{Details: map[ids.ID]domain.ClinicDetail{}}, ident: fake.NewIdentity(), clock: clk, logs: &bytes.Buffer{}}
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{7}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	vault := fake.NewVault()
	prov, err := app.NewProvisioner(&app.Provisioner{Console: r.store, Vault: vault, Identity: r.ident, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r.ready = &fake.Readiness{}
	r.ready.Answer(domain.Check{Key: "owner_joined", Title: "The clinic's first owner has joined", Required: true, Status: domain.CheckPass})
	live, err := app.NewGoLive(&app.GoLive{Clinics: r.store, Store: r.store, Clock: clk,
		Sources: []ports.ReadinessSource{{Module: "identity", Readiness: r.ready}}})
	if err != nil {
		t.Fatal(err)
	}
	r.content = fake.NewContent()
	bill, err := app.NewBilling(&app.Billing{Clinics: r.store, Store: r.store, Settings: r.content, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	r.blobs, r.intake, r.notes = fake.NewBlobs(), fake.NewModule("intake"), fake.NewModule("records")
	exitDeps := &app.Exit{
		Clinics: r.store, Store: r.store, Vault: vault, Blobs: r.blobs,
		Participants: []ports.Participant{r.intake.Participant(), r.notes.Participant()}, Required: []string{"intake", "records"}, Clock: clk,
	}
	if tweak != nil {
		tweak(exitDeps)
	}
	exit, err := app.NewExit(exitDeps)
	if err != nil {
		t.Fatal(err)
	}
	r.exit = exit
	ct, err := app.NewContent(&app.Content{Store: r.content, Gate: r.store, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := app.NewConsole(&app.Console{Store: r.cs, Reader: r.reader, OIDC: r.oidc, Facts: r.facts, Secrets: app.Secrets{Hasher: hasher}, Prov: prov, Live: live, Bill: bill, Content: ct, Exit: exit, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewJSONHandler(r.logs, nil))
	routes, err := tenancyhttp.ConsoleRoutes(svc, tenancyhttp.ConsoleConfig{WebBase: web, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	r.h = httpx.Handler(log, nethttp.NotFoundHandler(), routes...)
	r.op = domain.Operator{ID: ids.New(), Subject: "kc-op", DisplayName: "Operator", Status: domain.OperatorActive, CreatedAt: clk.Now()}
	if err := r.cs.AddOperator(context.Background(), r.op); err != nil {
		t.Fatal(err)
	}
	return r
}

type call struct {
	method, path string
	cookie       string
	origin       string
	body         any
	header       map[string]string
}

func (r *rig) do(c call) *httptest.ResponseRecorder {
	r.t.Helper()
	var body io.Reader
	if c.body != nil {
		switch b := c.body.(type) {
		case string:
			body = strings.NewReader(b)
		default:
			raw, _ := json.Marshal(b)
			body = bytes.NewReader(raw)
		}
	}
	req := httptest.NewRequest(c.method, c.path, body)
	req.RemoteAddr = "203.0.113.9:4000"
	if c.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cookie != "" {
		req.AddCookie(&nethttp.Cookie{Name: tenancyhttp.ConsoleSessionCookie, Value: c.cookie})
	}
	if c.origin != "" {
		req.Header.Set("Origin", c.origin)
	}
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return w
}

func cookieNamed(w *httptest.ResponseRecorder, name string) *nethttp.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// signIn runs the redirect and the callback and returns the session cookie's value.
func (r *rig) signIn() string {
	r.t.Helper()
	w := r.do(call{method: "GET", path: "/auth/login"})
	state := cookieNamed(w, tenancyhttp.ConsoleStateCookie)
	if w.Code != nethttp.StatusFound || state == nil {
		r.t.Fatalf("login: %d, state cookie %v", w.Code, state)
	}
	r.oidc.Next = domain.Claims{Subject: r.op.Subject, Name: "Dr Operator", AuthTime: r.clock.Now(), MFA: true}
	req := httptest.NewRequest("GET", "/auth/callback?code=c&state="+url.QueryEscape(state.Value), nil)
	req.AddCookie(&nethttp.Cookie{Name: state.Name, Value: state.Value})
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	sess := cookieNamed(rec, tenancyhttp.ConsoleSessionCookie)
	if rec.Code != nethttp.StatusFound || sess == nil || rec.Header().Get("Location") != web+"/" {
		r.t.Fatalf("callback: %d to %q, cookie %v", rec.Code, rec.Header().Get("Location"), sess)
	}
	return sess.Value
}

func (r *rig) json(w *httptest.ResponseRecorder) map[string]any {
	r.t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		r.t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return out
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestTheSignInCookiesAreHostPrefixedSecureHttpOnlyAndLax(t *testing.T) {
	r := newRig(t)
	w := r.do(call{method: "GET", path: "/auth/login"})
	loc, _ := url.Parse(w.Header().Get("Location"))
	st := cookieNamed(w, tenancyhttp.ConsoleStateCookie)
	if loc == nil || !strings.HasPrefix(loc.String(), "https://kc.example/realms/platform/auth") || loc.Query().Get("state") != st.Value {
		t.Fatalf("redirect %q, state cookie %+v", w.Header().Get("Location"), st)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("the redirect may be cached")
	}
	check := func(c *nethttp.Cookie) {
		if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.SameSite != nethttp.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
			t.Errorf("cookie %s: %+v", c.Name, c)
		}
	}
	check(st)
	cookie := r.signIn()
	w = r.do(call{method: "GET", path: "/v1/platform/me", cookie: cookie})
	if w.Code != 200 {
		t.Fatalf("me: %d", w.Code)
	}
	body := r.json(w)
	if body["name"] != "Dr Operator" || body["fresh"] != true {
		t.Errorf("me: %v", body)
	}
}

func TestTheCallbackSendsEveryFailureBackWithOneWord(t *testing.T) {
	r := newRig(t)
	w := r.do(call{method: "GET", path: "/auth/login"})
	st := cookieNamed(w, tenancyhttp.ConsoleStateCookie)
	for name, tc := range map[string]struct {
		query  string
		cookie *nethttp.Cookie
		claims domain.Claims
		err    error
		want   string
	}{
		"the person cancelled":    {query: "error=access_denied&state=" + st.Value, cookie: st, want: "failed"},
		"another browser":         {query: "code=c&state=" + st.Value, cookie: &nethttp.Cookie{Name: st.Name, Value: "other"}, want: "failed"},
		"no cookie at all":        {query: "code=c&state=" + st.Value, want: "failed"},
		"a token that is refused": {query: "code=c&state=" + st.Value, cookie: st, err: errors.New("bad signature"), want: "failed"},
	} {
		r.oidc.Next, r.oidc.Err = tc.claims, tc.err
		req := httptest.NewRequest("GET", "/auth/callback?"+tc.query, nil)
		if tc.cookie != nil {
			req.AddCookie(tc.cookie)
		}
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)
		if rec.Code != nethttp.StatusFound || rec.Header().Get("Location") != web+"/sign-in?problem="+tc.want || cookieNamed(rec, tenancyhttp.ConsoleSessionCookie) != nil {
			t.Errorf("%s: %d to %q", name, rec.Code, rec.Header().Get("Location"))
		}
		if c := cookieNamed(rec, tenancyhttp.ConsoleStateCookie); c == nil || c.MaxAge >= 0 {
			t.Errorf("%s: the state cookie was not cleared", name)
		}
		// Failures are one word; the reason is in the log, not the page.
		if strings.Contains(rec.Header().Get("Location"), "signature") {
			t.Errorf("%s: the page learned why", name)
		}
	}
}

func TestEveryPlatformRouteNeedsASession(t *testing.T) {
	r := newRig(t)
	id := ids.New().String()
	for _, c := range []call{
		{method: "GET", path: "/v1/platform/me"},
		{method: "GET", path: "/v1/platform/clinics"},
		{method: "POST", path: "/v1/platform/clinics", origin: web, body: "{}"},
		{method: "GET", path: "/v1/platform/clinics/" + id},
		{method: "POST", path: "/v1/platform/clinics/" + id + "/setup", origin: web},
		{method: "GET", path: "/v1/platform/clinics/" + id + "/owner"},
		{method: "POST", path: "/v1/platform/clinics/" + id + "/owner-invitation", origin: web},
		{method: "GET", path: "/v1/platform/clinics/" + id + "/checklist"},
		{method: "PUT", path: "/v1/platform/clinics/" + id + "/manual-checks/public_phone", origin: web, body: "{}"},
		{method: "POST", path: "/v1/platform/clinics/" + id + "/go-live", origin: web, body: "{}"},
		{method: "GET", path: "/v1/platform/settings/real_data_allowed"},
		{method: "PUT", path: "/v1/platform/settings/real_data_allowed", origin: web, body: "{}"},
		{method: "GET", path: "/v1/platform/health"},
		{method: "POST", path: "/auth/logout", origin: web},
		{method: "GET", path: "/v1/platform/me", cookie: "not-a-session"},
		{method: "GET", path: "/v1/platform/clinics", cookie: strings.Repeat("x", 500)},
	} {
		w := r.do(c)
		if w.Code != nethttp.StatusUnauthorized || errCode(r.json(w)) != "sign_in" {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
	// A dead cookie is cleared, so the browser stops sending it.
	w := r.do(call{method: "GET", path: "/v1/platform/me", cookie: "dead"})
	if c := cookieNamed(w, tenancyhttp.ConsoleSessionCookie); c == nil || c.MaxAge >= 0 {
		t.Error("a dead cookie was not cleared")
	}
}

func TestAnythingThatChangesSomethingMustComeFromTheConsolesOwnOrigin(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	for name, origin := range map[string]string{"none": "", "another site": "https://evil.example", "http": "http://console.afyapoa.example", "a longer host": web + ".evil.example"} {
		w := r.do(call{method: "POST", path: "/auth/logout", cookie: cookie, origin: origin})
		if w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "bad_origin" {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/me", cookie: cookie}); w.Code != 200 {
		t.Errorf("a read from anywhere: %d", w.Code)
	}
}

func TestCreatingAClinicOverHTTP(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	firstID := ids.New().String()
	form := map[string]any{
		"id": firstID, "slug": "mercy", "kind": "REAL", "legal_name": "Mercy Medical Services Ltd", "display_name": "Mercy Clinic",
		"owner_email": "owner@mercy.example", "public_phone": "0722 000 000",
	}
	w := r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	got := r.json(w)
	if w.Code != nethttp.StatusCreated || got["slug"] != "mercy" || got["done"] != true || got["created"] != true {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	// Pressing the button again finds the clinic and answers 200.
	w = r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	if w.Code != nethttp.StatusOK || r.json(w)["created"] != false {
		t.Errorf("again: %d %s", w.Code, w.Body.String())
	}
	// The same address for another clinic.
	form["id"] = ids.New().String()
	w = r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	if w.Code != nethttp.StatusConflict || errCode(r.json(w)) != "slug_taken" {
		t.Errorf("a taken address: %d %s", w.Code, w.Body.String())
	}
	// The same id with other details.
	form["id"], form["slug"] = firstID, "other"
	w = r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	if w.Code != nethttp.StatusConflict || errCode(r.json(w)) != "id_in_use" {
		t.Errorf("an id in use: %d %s", w.Code, w.Body.String())
	}
}

func TestAFormThatIsWrongSaysEverythingThatIsWrongAndEchoesNothing(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	secret := "owner-at-nowhere"
	w := r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web,
		body: map[string]any{"id": ids.New().String(), "slug": "X", "kind": "MAYBE", "legal_name": "", "display_name": "D", "owner_email": secret}})
	if w.Code != nethttp.StatusUnprocessableEntity || strings.Contains(w.Body.String(), secret) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	body := r.json(w)
	fields, _ := body["error"].(map[string]any)["fields"].([]any)
	seen := map[string]bool{}
	for _, f := range fields {
		seen[f.(map[string]any)["field"].(string)] = true
	}
	for _, want := range []string{"slug", "kind", "legal_name", "owner_email"} {
		if !seen[want] {
			t.Errorf("field %s missing from %v", want, seen)
		}
	}
	for name, c := range map[string]call{
		"not JSON":         {method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: "{"},
		"an unknown field": {method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: map[string]any{"slug": "x", "status": "ACTIVE"}},
		"a bad id":         {method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: map[string]any{"id": "nope"}},
		"a huge body":      {method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: `{"legal_name":"` + strings.Repeat("a", 40_000) + `"}`},
		"no content type":  {method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: "{}", header: map[string]string{"Content-Type": "text/plain"}},
	} {
		if w := r.do(c); w.Code < 400 || w.Code >= 500 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if n := len(r.facts.Recorded()); n != 1 {
		t.Errorf("%d entries, want only the sign-in", n)
	}
}

func TestASensitiveActionAsksForTheSecondFactorAgain(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	form := map[string]any{"id": ids.New().String(), "slug": "late", "kind": "REAL", "legal_name": "L", "display_name": "L", "owner_email": "o@late.example"}
	w := r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	if w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "step_up" {
		t.Errorf("create: %d %s", w.Code, w.Body.String())
	}
	w = r.do(call{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + "/setup", cookie: cookie, origin: web})
	if w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "step_up" {
		t.Errorf("setup: %d %s", w.Code, w.Body.String())
	}
	w = r.do(call{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + "/owner-invitation", cookie: cookie, origin: web})
	if w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "step_up" {
		t.Errorf("a fresh owner link: %d %s", w.Code, w.Body.String())
	}
	w = r.do(call{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + "/go-live", cookie: cookie, origin: web, body: map[string]any{"slug": "x"}})
	if w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "step_up" {
		t.Errorf("go live: %d %s", w.Code, w.Body.String())
	}
	w = r.do(call{method: "PUT", path: "/v1/platform/settings/real_data_allowed", cookie: cookie, origin: web, body: map[string]any{"value": "false"}})
	if w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "step_up" {
		t.Errorf("the real-data gate: %d %s", w.Code, w.Body.String())
	}
	// The page can still tell the operator why: me says the factor is stale.
	w = r.do(call{method: "GET", path: "/v1/platform/me", cookie: cookie, header: map[string]string{"X-Afya-Background": "1"}})
	if w.Code != 200 || r.json(w)["fresh"] != false {
		t.Errorf("me: %d %s", w.Code, w.Body.String())
	}
}

func TestTheClinicListPagesAndFilters(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	base := r.clock.Now()
	for i := 0; i < 3; i++ {
		slug, _ := domain.ParseSlug("clinic-" + string(rune('a'+i)))
		r.reader.Clinics = append(r.reader.Clinics, domain.ClinicSummary{ID: ids.New(), Slug: slug, Kind: domain.Real, Status: domain.Active,
			LegalName: "L", DisplayName: "D", Country: "KE", CreatedAt: base.Add(-time.Duration(i) * time.Hour)})
	}
	w := r.do(call{method: "GET", path: "/v1/platform/clinics?status=ACTIVE&kind=REAL&limit=3", cookie: cookie})
	body := r.json(w)
	list, _ := body["clinics"].([]any)
	if w.Code != 200 || len(list) != 3 || r.reader.Last.Status != domain.Active || r.reader.Last.Kind != domain.Real || r.reader.Last.Limit != 3 {
		t.Fatalf("list: %d %s, filter %+v", w.Code, w.Body.String(), r.reader.Last)
	}
	next, _ := body["next"].(string)
	if next == "" || !strings.HasSuffix(next, "_"+r.reader.Clinics[2].ID.String()) {
		t.Fatalf("next = %q", next)
	}
	if strings.Contains(w.Body.String(), "owner") {
		t.Error("the list shows an owner")
	}
	// The cursor is read back.
	r.do(call{method: "GET", path: "/v1/platform/clinics?after=" + url.QueryEscape(next), cookie: cookie})
	if r.reader.Last.After.ID != r.reader.Clinics[2].ID || !r.reader.Last.After.CreatedAt.Equal(r.reader.Clinics[2].CreatedAt) {
		t.Errorf("cursor: %+v", r.reader.Last.After)
	}
	// A short page has no next.
	w = r.do(call{method: "GET", path: "/v1/platform/clinics?limit=10", cookie: cookie})
	if r.json(w)["next"] != nil {
		t.Errorf("a short page has a next: %s", w.Body.String())
	}
	for _, q := range []string{"status=NOPE", "kind=X", "limit=abc", "limit=-1", "after=garbage", "after=2026-01-01T00:00:00Z_nope"} {
		if w := r.do(call{method: "GET", path: "/v1/platform/clinics?" + q, cookie: cookie}); w.Code != nethttp.StatusUnprocessableEntity {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
}

func TestOneClinicWithItsStepsAndHistory(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := ids.New()
	slug, _ := domain.ParseSlug("mercy")
	r.reader.Details[id] = domain.ClinicDetail{
		ClinicSummary: domain.ClinicSummary{ID: id, Slug: slug, Kind: domain.Real, Status: domain.PendingSetup, LegalName: "L", DisplayName: "D", Country: "KE", CreatedAt: r.clock.Now(), SetupFailed: true},
		Timezone:      "Africa/Nairobi", KeyVersion: 1,
		Steps:   []domain.StepState{{Step: domain.StepIdentity, Status: domain.StepFailed, Attempts: 2, LastError: "keycloak down", UpdatedAt: r.clock.Now()}},
		History: []domain.StatusChange{{To: domain.PendingSetup, Actor: "platform:x", At: r.clock.Now()}},
	}
	w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + id.String(), cookie: cookie})
	body := r.json(w)
	steps, _ := body["steps"].([]any)
	if w.Code != 200 || body["slug"] != "mercy" || len(steps) != 1 || body["setup_failed"] != true || body["key_version"] != float64(1) {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	for _, c := range []string{"/v1/platform/clinics/" + ids.New().String(), "/v1/platform/clinics/not-an-id"} {
		if w := r.do(call{method: "GET", path: c, cookie: cookie}); w.Code != nethttp.StatusNotFound || errCode(r.json(w)) != "not_found" {
			t.Errorf("%s: %d %s", c, w.Code, w.Body.String())
		}
	}
	if w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + "/setup", cookie: cookie, origin: web}); w.Code != nethttp.StatusNotFound {
		t.Errorf("setup for a clinic that is not there: %d", w.Code)
	}
}

func TestHealthIsCountsOnly(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	r.reader.Counts = domain.Health{At: r.clock.Now(), ByStatus: map[domain.Status]int{domain.Active: 4, domain.PendingSetup: 1}, DemoClinics: 2, FailedSteps: 1, Operators: 1, LiveSessions: 1}
	w := r.do(call{method: "GET", path: "/v1/platform/health", cookie: cookie})
	body := r.json(w)
	by, _ := body["clinics_by_status"].(map[string]any)
	if w.Code != 200 || by["ACTIVE"] != float64(4) || by["PENDING_SETUP"] != float64(1) || by["DELETED"] != float64(0) || body["demo_clinics"] != float64(2) || body["failed_steps"] != float64(1) {
		t.Errorf("health: %d %s", w.Code, w.Body.String())
	}
}

func TestAlertsAreAFixedSentenceACountAndIdsAndNeedASession(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	clinic := ids.New()
	r.reader.Sig = domain.Signals{StuckExits: domain.Hits{N: 3, Clinics: []ids.ID{clinic}}, GateChanges: 1}
	w := r.do(call{method: "GET", path: "/v1/platform/alerts", cookie: cookie})
	body := r.json(w)
	list, _ := body["alerts"].([]any)
	if w.Code != 200 || len(list) != 2 || w.Header().Get("Cache-Control") != "no-store" || body["at"] == "" {
		t.Fatalf("alerts: %d %s", w.Code, w.Body.String())
	}
	first, _ := list[0].(map[string]any)
	clinics, _ := first["clinics"].([]any)
	if first["key"] != "exit_saga_stuck" || first["severity"] != "CRITICAL" || first["count"] != float64(3) || len(clinics) != 1 || clinics[0] != clinic.String() ||
		first["runbook"] != "docs/runbooks/stuck-saga.md" || first["summary"] != "A clinic's export or erasure has been running for more than a day." {
		t.Errorf("the first alert: %v", first)
	}
	if second, _ := list[1].(map[string]any); second["key"] != "real_data_gate_changed" || len(second["clinics"].([]any)) != 0 {
		t.Errorf("the second alert: %v", second)
	}
	// No alerts is an empty list, not null.
	r.reader.Sig = domain.Signals{}
	if w := r.do(call{method: "GET", path: "/v1/platform/alerts", cookie: cookie}); !strings.Contains(w.Body.String(), `"alerts":[]`) {
		t.Errorf("nothing firing: %s", w.Body.String())
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/alerts"}); w.Code != nethttp.StatusUnauthorized {
		t.Errorf("with no session: %d", w.Code)
	}
	r.reader.Err = errors.New("pq: password authentication failed for user console")
	if w := r.do(call{method: "GET", path: "/v1/platform/alerts", cookie: cookie}); w.Code != nethttp.StatusInternalServerError || strings.Contains(w.Body.String(), "password") {
		t.Errorf("a failing read: %d %s", w.Code, w.Body.String())
	}
}

func TestSigningOutEndsTheSessionAndClearsTheCookie(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	w := r.do(call{method: "POST", path: "/auth/logout", cookie: cookie, origin: web})
	if c := cookieNamed(w, tenancyhttp.ConsoleSessionCookie); w.Code != 200 || c == nil || c.MaxAge >= 0 || !strings.HasPrefix(r.json(w)["redirect"].(string), "https://kc.example/realms/platform/logout") {
		t.Fatalf("logout: %d %s", w.Code, w.Body.String())
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/me", cookie: cookie}); w.Code != nethttp.StatusUnauthorized {
		t.Errorf("the cookie still works: %d", w.Code)
	}
}

func TestAnInternalFailureSaysNothingAboutItself(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	r.reader.Err = errors.New("pq: password authentication failed for user console")
	w := r.do(call{method: "GET", path: "/v1/platform/health", cookie: cookie})
	if w.Code != nethttp.StatusInternalServerError || errCode(r.json(w)) != "internal" || strings.Contains(w.Body.String(), "password") {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(r.logs.String(), "password authentication") {
		t.Error("the cause is not in the log")
	}
}

func TestTheRoutesRefuseAnAddressThatIsNotHTTPS(t *testing.T) {
	for _, base := range []string{"", "console.example", "http://console.example", "https://console.example/path", "ftp://x"} {
		if _, err := tenancyhttp.ConsoleRoutes(nil, tenancyhttp.ConsoleConfig{WebBase: base}); err == nil {
			t.Errorf("accepted %q", base)
		}
	}
	for _, base := range []string{"https://console.example", "http://localhost:3000"} {
		if _, err := tenancyhttp.ConsoleRoutes(nil, tenancyhttp.ConsoleConfig{WebBase: base}); err != nil {
			t.Errorf("refused %q: %v", base, err)
		}
	}
}

func TestTheOwnersLinkIsShownOnceAndNeverCached(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := ids.New().String()
	form := map[string]any{
		"id": id, "slug": "mercy", "kind": "REAL", "legal_name": "Mercy Medical Services Ltd", "display_name": "Mercy Clinic",
		"owner_email": "owner@mercy.example", "public_phone": "0722 000 000",
	}
	w := r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	inv, _ := r.json(w)["owner_invitation"].(map[string]any)
	link, _ := inv["link"].(string)
	if w.Code != nethttp.StatusCreated || !strings.HasPrefix(link, "https://afya.test/c/mercy/staff/accept?token=") || inv["expires_at"] == "" {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("the answer with the link: Cache-Control %q", w.Header().Get("Cache-Control"))
	}
	// The link is in no log: the process logs request ids and errors, never an answer.
	if strings.Contains(r.logs.String(), "token=") {
		t.Error("the link was logged")
	}
	// Pressing the button again finds the work done: no link in the answer.
	w = r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})
	if _, has := r.json(w)["owner_invitation"]; has || w.Code != nethttp.StatusOK {
		t.Errorf("again: %d %s", w.Code, w.Body.String())
	}
	// Nothing that reads a clinic shows a link.
	for _, path := range []string{"/v1/platform/clinics/" + id, "/v1/platform/clinics", "/v1/platform/clinics/" + id + "/owner"} {
		if g := r.do(call{method: "GET", path: path, cookie: cookie}); strings.Contains(g.Body.String(), "token=") || strings.Contains(g.Body.String(), "owner_invitation") {
			t.Errorf("GET %s shows an owner link: %s", path, g.Body.String())
		}
	}
}

func TestAFreshLinkAndWhereTheOwnerStandsOverHTTP(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := ids.New()
	form := map[string]any{
		"id": id.String(), "slug": "mercy", "kind": "REAL", "legal_name": "Mercy Medical Services Ltd", "display_name": "Mercy Clinic",
		"owner_email": "owner@mercy.example", "public_phone": "0722 000 000",
	}
	r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form})

	w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + id.String() + "/owner", cookie: cookie})
	if got := r.json(w); w.Code != 200 || got["status"] != "waiting" || got["at"] == nil {
		t.Errorf("owner: %d %s", w.Code, w.Body.String())
	}
	w = r.do(call{method: "POST", path: "/v1/platform/clinics/" + id.String() + "/owner-invitation", cookie: cookie, origin: web})
	inv, _ := r.json(w)["owner_invitation"].(map[string]any)
	if w.Code != 200 || r.json(w)["joined"] != false || !strings.Contains(inv["link"].(string), "/c/mercy/staff/accept?token=") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("a fresh link: %d %s (Cache-Control %q)", w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
	}
	// It is a change: it comes from the console's own origin.
	if w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id.String() + "/owner-invitation", cookie: cookie, origin: "https://evil.example"}); w.Code != nethttp.StatusForbidden {
		t.Errorf("another origin: %d", w.Code)
	}

	// An owner who joined: the answer says so and there is no link.
	r.ident.SetOwner(id, ports.OwnerState{Status: ports.OwnerJoined, At: r.clock.Now()})
	w = r.do(call{method: "POST", path: "/v1/platform/clinics/" + id.String() + "/owner-invitation", cookie: cookie, origin: web})
	if got := r.json(w); w.Code != 200 || got["joined"] != true || got["owner_invitation"] != nil {
		t.Errorf("joined: %d %s", w.Code, w.Body.String())
	}
	if got := r.json(r.do(call{method: "GET", path: "/v1/platform/clinics/" + id.String() + "/owner", cookie: cookie})); got["status"] != "joined" {
		t.Errorf("owner state after joining: %v", got)
	}

	// A clinic that is not there, and one whose setup never wrote an invitation.
	for _, c := range []call{
		{method: "GET", path: "/v1/platform/clinics/" + ids.New().String() + "/owner", cookie: cookie},
		{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + "/owner-invitation", cookie: cookie, origin: web},
		{method: "GET", path: "/v1/platform/clinics/not-an-id/owner", cookie: cookie},
	} {
		if w := r.do(c); w.Code != nethttp.StatusNotFound || errCode(r.json(w)) != "not_found" {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
	r2 := newRig(t)
	cookie2 := r2.signIn()
	r2.ident.Fail(errors.New("keycloak is down"))
	id2 := ids.New()
	form["id"], form["slug"] = id2.String(), "never"
	r2.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie2, origin: web, body: form})
	r2.ident.Fail(nil)
	if w := r2.do(call{method: "POST", path: "/v1/platform/clinics/" + id2.String() + "/owner-invitation", cookie: cookie2, origin: web}); w.Code != nethttp.StatusConflict || errCode(r2.json(w)) != "no_invitation" {
		t.Errorf("no invitation yet: %d %s", w.Code, w.Body.String())
	}
}

// --- Going live ---------------------------------------------------------------------------------

// makeClinic creates a clinic over HTTP and returns its id.
func (r *rig) makeClinic(cookie, slug, kind string) string {
	r.t.Helper()
	id := ids.New().String()
	form := map[string]any{"id": id, "slug": slug, "kind": kind, "legal_name": "Mercy Medical Services Ltd", "display_name": "Mercy Clinic", "owner_email": "owner@mercy.example"}
	if w := r.do(call{method: "POST", path: "/v1/platform/clinics", cookie: cookie, origin: web, body: form}); w.Code != nethttp.StatusCreated {
		r.t.Fatalf("create %s: %d %s", slug, w.Code, w.Body.String())
	}
	return id
}

func (r *rig) manual(cookie, id, key string, body map[string]any) *httptest.ResponseRecorder {
	return r.do(call{method: "PUT", path: "/v1/platform/clinics/" + id + "/manual-checks/" + key, cookie: cookie, origin: web, body: body})
}

var signoff = map[string]any{"signer": "Wanjiru Kamau", "role": "Advocate", "reference": "Opinion letter 2026-11-30", "signed_on": "2026-12-01"}

func TestTheChecklistShowsWhatIsMissingAndIsNeverCached(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "mercy", "REAL")

	w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + id + "/checklist", cookie: cookie})
	got := r.json(w)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || got["can_go_live"] != false || got["total"] != float64(9) || got["passed"] != float64(2) {
		t.Fatalf("checklist: %d %s", w.Code, w.Body.String())
	}
	checks, _ := got["checks"].([]any)
	manual, _ := got["manual"].([]any)
	blockers, _ := got["blockers"].([]any)
	gate, _ := got["gate"].(map[string]any)
	if len(checks) != 2 || len(manual) != 7 || len(blockers) != 8 || gate["required"] != true || gate["open"] != false {
		t.Errorf("checks %d, manual %d, blockers %d, gate %v", len(checks), len(manual), len(blockers), gate)
	}
	first, _ := checks[0].(map[string]any)
	if first["module"] != "tenancy" || first["key"] != "setup_complete" || first["status"] != "PASS" || first["required"] != true {
		t.Errorf("the first check: %v", first)
	}
	// Nothing about the owner reaches the checklist.
	if strings.Contains(w.Body.String(), "owner@") {
		t.Error("the owner's address is in the checklist")
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + ids.New().String() + "/checklist", cookie: cookie}); w.Code != 404 || errCode(r.json(w)) != "not_found" {
		t.Errorf("an unknown clinic: %d %s", w.Code, w.Body.String())
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/clinics/not-an-id/checklist", cookie: cookie}); w.Code != 404 {
		t.Errorf("a bad id: %d", w.Code)
	}
}

func TestAManualItemIsRecordedWithItsNoteAndEvidenceAndShownBack(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "mercy", "REAL")

	w := r.manual(cookie, id, "processor_agreement", map[string]any{"done": true, "note": "Signed on 3 December", "evidence": "Agreement PA-004"})
	got := r.json(w)
	if w.Code != 200 || got["key"] != "processor_agreement" || got["done"] != true || got["recorded"] != true || got["note"] != "Signed on 3 December" || got["evidence"] != "Agreement PA-004" {
		t.Fatalf("record: %d %s", w.Code, w.Body.String())
	}
	list := r.json(r.do(call{method: "GET", path: "/v1/platform/clinics/" + id + "/checklist", cookie: cookie}))
	if list["passed"] != float64(3) {
		t.Errorf("passed %v, want 3", list["passed"])
	}

	for name, tc := range map[string]struct {
		key  string
		body any
		code int
		word string
	}{
		"an item nobody defined": {"no_such_item", map[string]any{"done": true, "note": "n", "evidence": "e"}, 404, "not_found"},
		"nothing to show":        {"public_phone", map[string]any{"done": true}, 422, "invalid"},
		"a field nobody knows":   {"public_phone", map[string]any{"done": true, "note": "n", "evidence": "e", "who": "me"}, 400, "invalid"},
		"not json":               {"public_phone", "done=true", 400, "invalid"},
	} {
		w := r.do(call{method: "PUT", path: "/v1/platform/clinics/" + id + "/manual-checks/" + tc.key, cookie: cookie, origin: web, body: tc.body})
		if w.Code != tc.code || errCode(r.json(w)) != tc.word {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// A problem names the field, in the platform's words, and echoes nothing typed.
	w = r.manual(cookie, id, "public_phone", map[string]any{"done": true, "note": "secret-note-text\u0000", "evidence": ""})
	if w.Code != 422 || !strings.Contains(w.Body.String(), `"field":"evidence"`) || strings.Contains(w.Body.String(), "secret-note-text") {
		t.Errorf("a wrong record: %d %s", w.Code, w.Body.String())
	}
	// It is a change: it comes from the console's own origin.
	if w := r.do(call{method: "PUT", path: "/v1/platform/clinics/" + id + "/manual-checks/public_phone", cookie: cookie, origin: "https://evil.example",
		body: map[string]any{"done": true, "note": "n", "evidence": "e"}}); w.Code != nethttp.StatusForbidden {
		t.Errorf("another origin: %d", w.Code)
	}
}

func TestGoLiveSaysEverythingThatBlocksAndThenOpensTheClinic(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "mercy", "REAL")
	goLive := func(slug string) *httptest.ResponseRecorder {
		return r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/go-live", cookie: cookie, origin: web, body: map[string]any{"slug": slug}})
	}

	// The wrong address typed: refused before anything is read.
	if w := goLive("merci"); w.Code != 422 || errCode(r.json(w)) != "confirmation" {
		t.Errorf("a wrong address: %d %s", w.Code, w.Body.String())
	}
	if len(r.ready.Asked()) != 0 {
		t.Error("a module was asked although the confirmation was wrong")
	}
	// Right address, but nothing recorded and the gate closed: every blocker, together.
	w := goLive("mercy")
	e, _ := r.json(w)["error"].(map[string]any)
	blockers, _ := e["blockers"].([]any)
	if w.Code != 409 || errCode(r.json(w)) != "not_ready" || len(blockers) != 8 {
		t.Fatalf("not ready: %d %s", w.Code, w.Body.String())
	}
	b, _ := blockers[len(blockers)-1].(map[string]any)
	if b["source"] != "gate" || b["reason"] == "" || b["title"] == "" {
		t.Errorf("the last blocker: %v", b)
	}

	for _, item := range domain.ManualItems {
		if w := r.manual(cookie, id, item.Key, map[string]any{"done": true, "note": "checked", "evidence": "ref"}); w.Code != 200 {
			t.Fatalf("record %s: %d %s", item.Key, w.Code, w.Body.String())
		}
	}
	// Open the gate: sign-offs and the phrase the page was shown.
	g := r.json(r.do(call{method: "GET", path: "/v1/platform/settings/real_data_allowed", cookie: cookie}))
	phrase, _ := g["confirm_phrase"].(string)
	if phrase != "open real data for 1 clinic" || g["value"] != "false" || len(g["affected_clinics"].([]any)) != 1 {
		t.Fatalf("the gate: %v", g)
	}
	put := func(body map[string]any) *httptest.ResponseRecorder {
		return r.do(call{method: "PUT", path: "/v1/platform/settings/real_data_allowed", cookie: cookie, origin: web, body: body})
	}
	if w := put(map[string]any{"value": "true", "confirm": "yes", "hosting_signoff": signoff, "consent_signoff": signoff}); w.Code != 422 || errCode(r.json(w)) != "confirmation" {
		t.Errorf("a wrong phrase: %d %s", w.Code, w.Body.String())
	}
	if w := put(map[string]any{"value": "true", "confirm": phrase}); w.Code != 422 || !strings.Contains(w.Body.String(), "hosting_signoff.signer") {
		t.Errorf("no sign-offs: %d %s", w.Code, w.Body.String())
	}
	w = put(map[string]any{"value": "true", "confirm": phrase, "hosting_signoff": signoff, "consent_signoff": signoff})
	if got := r.json(w); w.Code != 200 || got["value"] != "true" || got["version"] != float64(1) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("open the gate: %d %s", w.Code, w.Body.String())
	}

	// Typed right, everything passes: the clinic opens, and a second press is a conflict.
	if w := goLive("mercy"); w.Code != 200 || r.json(w)["status"] != "ACTIVE" {
		t.Fatalf("go live: %d %s", w.Code, w.Body.String())
	}
	if w := goLive("mercy"); w.Code != 409 || errCode(r.json(w)) != "wrong_state" {
		t.Errorf("a second press: %d %s", w.Code, w.Body.String())
	}
	// It is a change: it comes from the console's own origin.
	if w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/go-live", cookie: cookie, origin: "https://evil.example", body: map[string]any{"slug": "mercy"}}); w.Code != nethttp.StatusForbidden {
		t.Errorf("another origin: %d", w.Code)
	}
	if w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + "/go-live", cookie: cookie, origin: web, body: map[string]any{"slug": "mercy"}}); w.Code != 404 {
		t.Errorf("an unknown clinic: %d", w.Code)
	}
}

func TestTheRealDataGateRefusesWhatIsNotAYesOrNoAndAnUnknownSetting(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	put := func(key string, body any) *httptest.ResponseRecorder {
		return r.do(call{method: "PUT", path: "/v1/platform/settings/" + key, cookie: cookie, origin: web, body: body})
	}
	for name, tc := range map[string]struct {
		key  string
		body any
		code int
	}{
		"a value that is neither":   {"real_data_allowed", map[string]any{"value": "yes"}, 422},
		"no value":                  {"real_data_allowed", map[string]any{}, 422},
		"a field nobody knows":      {"real_data_allowed", map[string]any{"value": "false", "force": true}, 400},
		"a setting nobody defined":  {"no_such_setting", map[string]any{"value": "false"}, 404},
		"a boolean, not its string": {"real_data_allowed", map[string]any{"value": false}, 400},
	} {
		if w := put(tc.key, tc.body); w.Code != tc.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/settings/no_such_setting", cookie: cookie}); w.Code != 404 {
		t.Errorf("reading an unknown setting: %d", w.Code)
	}
	// Closing a closed gate is fine and writes nothing.
	w := put("real_data_allowed", map[string]any{"value": "false"})
	if got := r.json(w); w.Code != 200 || got["value"] != "false" || got["version"] != float64(0) {
		t.Errorf("close a closed gate: %d %s", w.Code, w.Body.String())
	}
}

func TestAModuleThatBreaksShowsAsUnknownOverHTTPAndHidesWhy(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "mercy", "REAL")
	r.ready.Fail(errors.New("dial tcp 10.0.0.7:5432: connection refused"))
	w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + id + "/checklist", cookie: cookie})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"UNKNOWN"`) || strings.Contains(w.Body.String(), "10.0.0.7") {
		t.Errorf("checklist: %d %s", w.Code, w.Body.String())
	}
}

func TestAGateOpeningThatLostARaceOverTheCountIsAConflict(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	r.makeClinic(cookie, "mercy", "REAL")
	g := r.json(r.do(call{method: "GET", path: "/v1/platform/settings/real_data_allowed", cookie: cookie}))
	phrase, _ := g["confirm_phrase"].(string)
	// The page read the count, the phrase fits, and a clinic appears before the change: the store refuses.
	r.store.Break("SetGate", ports.ErrGateStale)
	w := r.do(call{method: "PUT", path: "/v1/platform/settings/real_data_allowed", cookie: cookie, origin: web,
		body: map[string]any{"value": "true", "confirm": phrase, "hosting_signoff": signoff, "consent_signoff": signoff}})
	if w.Code != 409 || errCode(r.json(w)) != "stale" {
		t.Errorf("a stale count: %d %s", w.Code, w.Body.String())
	}
}
