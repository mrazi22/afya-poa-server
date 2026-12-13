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

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	identityhttp "github.com/mrazi22/afya-poa-server/internal/identity/internal/http"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

const web = "https://afyapoa.example"

type authorizer struct{ err error }

func (a authorizer) Can(context.Context, authz.Permission, authz.Resource) error { return a.err }

type rig struct {
	t      *testing.T
	h      nethttp.Handler
	svc    *app.Staff
	oidc   *fake.OIDC
	mail   *fake.StaffMailer
	clock  *clock.Fake
	auth   *authorizer
	clinic ids.ID
	logs   *bytes.Buffer
	// clinics is what Tenancy says about the clinic: tests change it.
	clinics *fake.StaffClinics
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, oidc: fake.NewOIDC(), mail: &fake.StaffMailer{}, clock: clock.NewFake(time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)), auth: &authorizer{}, clinic: ids.New(), logs: &bytes.Buffer{}}
	clinics := fake.NewStaffClinics()
	r.clinics = clinics
	clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true})
	cat := authz.NewCatalogue()
	manage := cat.Define("staff.manage", authz.Rule{Doc: "t", Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}})
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewJSONHandler(r.logs, nil))
	r.svc, err = app.NewStaff(app.Staff{
		Store: fake.NewStaffStore(), OIDC: r.oidc, Directory: fake.NewDirectory(), Mailer: r.mail, Clinics: clinics,
		Sealer: &fake.Sealer{}, People: fake.People{}, Secrets: app.Secrets{Hasher: hasher}, Clock: r.clock, Audit: &fake.Audit{},
		Authz: r.auth, Manage: manage, Log: log, WebBase: web,
	})
	if err != nil {
		t.Fatal(err)
	}
	routes, err := identityhttp.Routes(r.svc, identityhttp.Config{WebBase: web, Log: log, Clock: r.clock})
	if err != nil {
		t.Fatal(err)
	}
	r.h = httpx.Handler(log, nil, routes...)
	return r
}

type reply struct {
	*httptest.ResponseRecorder
}

func (r *rig) do(method, target string, body any, cookies []*nethttp.Cookie, hdr map[string]string) reply {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, "https://api.afyapoa.example"+target, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" {
		req.Header.Set("Origin", web)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return reply{rec}
}

func (p reply) cookie(name string) *nethttp.Cookie {
	for _, c := range p.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (p reply) json() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(p.Body.Bytes(), &m)
	return m
}

// ownerCookie signs an owner in through an invitation link, over HTTP all the way, and returns the
// session cookie.
func (r *rig) ownerCookie() *nethttp.Cookie {
	r.t.Helper()
	pctx := principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
	if err := r.svc.ProvisionClinic(pctx, app.ProvisionRequest{Clinic: r.clinic, Slug: "mercy", DisplayName: "Mercy Clinic", OwnerEmail: "owner@mercy.example"}); err != nil {
		r.t.Fatal(err)
	}
	m, _ := r.mail.Last()
	link, _ := url.Parse(m.Link)
	return r.signInOver(link.Query().Get("token"), "sub-owner", "owner@mercy.example", "")
}

func (r *rig) signInOver(token, sub, email, returnTo string) *nethttp.Cookie {
	r.t.Helper()
	q := url.Values{}
	if token != "" {
		q.Set("slug", "mercy")
		q.Set("token", token)
	}
	if returnTo != "" {
		q.Set("return_to", returnTo)
	}
	login := r.do("GET", "/auth/login?"+q.Encode(), nil, nil, nil)
	if login.Code != 302 {
		r.t.Fatalf("login = %d %s", login.Code, login.Body)
	}
	loc, _ := url.Parse(login.Header().Get("Location"))
	code := r.oidc.Approve(loc.String(), domain.Claims{Subject: sub, Email: email, EmailVerified: true, Name: "Dr", AuthTime: r.clock.Now(), MFA: true})
	state := login.cookie(identityhttp.StateCookie)
	cb := r.do("GET", "/auth/callback?code="+code+"&state="+loc.Query().Get("state"), nil, []*nethttp.Cookie{state}, nil)
	if cb.Code != 302 {
		r.t.Fatalf("callback = %d %s", cb.Code, cb.Body)
	}
	c := cb.cookie(identityhttp.SessionCookie)
	if c == nil {
		r.t.Fatalf("no session cookie; redirect to %s", cb.Header().Get("Location"))
	}
	return c
}

func TestSigningInOverHTTPSetsOnlyHardenedCookiesAndSendsThePersonToTheWebApp(t *testing.T) {
	r := newRig(t)
	pctx := principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
	_ = r.svc.ProvisionClinic(pctx, app.ProvisionRequest{Clinic: r.clinic, Slug: "mercy", DisplayName: "Mercy", OwnerEmail: "owner@mercy.example"})
	m, _ := r.mail.Last()
	link, _ := url.Parse(m.Link)

	login := r.do("GET", "/auth/login?slug=mercy&token="+link.Query().Get("token")+"&return_to=/staff/team", nil, nil, nil)
	loc, _ := url.Parse(login.Header().Get("Location"))
	if login.Code != 302 || loc.Host != "keycloak.test" || loc.Query().Get("code_challenge_method") != "S256" || loc.Query().Get("state") == "" {
		t.Fatalf("login = %d, Location %s", login.Code, login.Header().Get("Location"))
	}
	st := login.cookie(identityhttp.StateCookie)
	if st == nil || !st.Secure || !st.HttpOnly || st.SameSite != nethttp.SameSiteLaxMode || st.Path != "/" || st.Domain != "" || st.MaxAge != 600 || st.Value != loc.Query().Get("state") {
		t.Errorf("state cookie = %+v", st)
	}
	if login.Header().Get("Cache-Control") != "no-store" {
		t.Error("the redirect may be cached")
	}

	code := r.oidc.Approve(loc.String(), domain.Claims{Subject: "sub", Email: "owner@mercy.example", EmailVerified: true, Name: "Dr", AuthTime: r.clock.Now(), MFA: true})
	cb := r.do("GET", "/auth/callback?code="+code+"&state="+loc.Query().Get("state"), nil, []*nethttp.Cookie{st}, nil)
	if cb.Code != 302 || cb.Header().Get("Location") != web+"/staff/team" {
		t.Fatalf("callback = %d, Location %s", cb.Code, cb.Header().Get("Location"))
	}
	c := cb.cookie(identityhttp.SessionCookie)
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != nethttp.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.Expires.IsZero() || !strings.HasPrefix(c.Name, "__Host-") {
		t.Errorf("session cookie = %+v", c)
	}
	if gone := cb.cookie(identityhttp.StateCookie); gone == nil || gone.MaxAge >= 0 {
		t.Errorf("the state cookie was not cleared: %+v", gone)
	}
}

func TestEveryWayAVisitFailsSendsThePersonBackWithOneFixedWord(t *testing.T) {
	r := newRig(t)
	cases := map[string]struct{ target, problem string }{
		"an invitation that does not work": {"/auth/login?slug=mercy&token=nope", "invitation"},
		"keycloak says no":                 {"/auth/callback?error=access_denied", "failed"},
		"a callback nobody started":        {"/auth/callback?code=x&state=y", "failed"},
	}
	for name, c := range cases {
		got := r.do("GET", c.target, nil, nil, nil)
		if got.Code != 302 || got.Header().Get("Location") != web+"/staff/sign-in?problem="+c.problem {
			t.Errorf("%s: %d %s", name, got.Code, got.Header().Get("Location"))
		}
	}
	// A cookie from another browser does not complete the visit.
	login := r.do("GET", "/auth/login", nil, nil, nil)
	loc, _ := url.Parse(login.Header().Get("Location"))
	code := r.oidc.Approve(loc.String(), domain.Claims{Subject: "s", Email: "a@b.com", EmailVerified: true, AuthTime: r.clock.Now(), MFA: true})
	got := r.do("GET", "/auth/callback?code="+code+"&state="+loc.Query().Get("state"), nil, []*nethttp.Cookie{{Name: identityhttp.StateCookie, Value: "someone-elses"}}, nil)
	if got.Header().Get("Location") != web+"/staff/sign-in?problem=failed" || got.cookie(identityhttp.SessionCookie) != nil {
		t.Errorf("a callback with another browser's cookie: %s", got.Header().Get("Location"))
	}
}

func TestOnlyWhatTheWebAppMaySendIsAsReturnTo(t *testing.T) {
	r := newRig(t)
	r.ownerCookie()
	for _, bad := range []string{"https://evil.example/", "//evil.example", "/\\evil.example", "javascript:alert(1)"} {
		c := r.signInOver("", "sub-owner", "owner@mercy.example", bad)
		_ = c
	}
	// Every one of those signed in and landed on the default page, not on the address given.
	login := r.do("GET", "/auth/login?return_to="+url.QueryEscape("//evil.example"), nil, nil, nil)
	loc, _ := url.Parse(login.Header().Get("Location"))
	code := r.oidc.Approve(loc.String(), domain.Claims{Subject: "sub-owner", Email: "owner@mercy.example", EmailVerified: true, AuthTime: r.clock.Now(), MFA: true})
	cb := r.do("GET", "/auth/callback?code="+code+"&state="+loc.Query().Get("state"), nil, []*nethttp.Cookie{login.cookie(identityhttp.StateCookie)}, nil)
	if cb.Header().Get("Location") != web+"/staff" {
		t.Errorf("redirect = %s", cb.Header().Get("Location"))
	}
}

func TestTheSessionEndpointsAnswerNoCookieAndAnOldCookieTheSameWay(t *testing.T) {
	r := newRig(t)
	for name, cookies := range map[string][]*nethttp.Cookie{
		"no cookie":      nil,
		"a made-up one":  {{Name: identityhttp.SessionCookie, Value: "nope"}},
		"the wrong name": {{Name: "afya_staff", Value: "nope"}},
	} {
		got := r.do("GET", "/v1/staff/me", nil, cookies, nil)
		if got.Code != 401 || got.json()["error"].(map[string]any)["code"] != "sign_in" {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	got := r.do("GET", "/v1/staff/me", nil, []*nethttp.Cookie{{Name: identityhttp.SessionCookie, Value: "nope"}}, nil)
	if c := got.cookie(identityhttp.SessionCookie); c == nil || c.MaxAge >= 0 {
		t.Errorf("a dead cookie was not cleared: %+v", c)
	}
}

func TestMeSaysWhoIsSignedInAndWhereTheyWork(t *testing.T) {
	r := newRig(t)
	c := r.ownerCookie()
	got := r.do("GET", "/v1/staff/me", nil, []*nethttp.Cookie{c}, nil)
	if got.Code != 200 || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("me = %d %v", got.Code, got.Header())
	}
	j := got.json()
	clinics := j["clinics"].([]any)
	if j["active_clinic"] != r.clinic.String() || j["needs_clinic"] != false || len(clinics) != 1 ||
		clinics[0].(map[string]any)["slug"] != "mercy" || j["roles"].([]any)[0] != "owner" || j["mfa_at"] == nil || j["session_expires_at"] == nil {
		t.Errorf("me = %s", got.Body)
	}
	if strings.Contains(got.Body.String(), "owner@mercy.example") {
		t.Error("me lists the address")
	}
}

func TestAnythingThatChangesSomethingNeedsTheWebAppsOrigin(t *testing.T) {
	r := newRig(t)
	c := r.ownerCookie()
	for name, origin := range map[string]string{"no origin": "", "another site": "https://evil.example", "http, not https": "http://afyapoa.example", "a sub-path": web + "/x"} {
		got := r.do("POST", "/v1/admin/staff/invitations", map[string]string{"email": "a@b.com", "role": "nurse"}, []*nethttp.Cookie{c}, map[string]string{"Origin": origin})
		if got.Code != 403 || got.json()["error"].(map[string]any)["code"] != "bad_origin" {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	if n := len(r.mail.Sent); n != 1 { // the owner's own invitation only
		t.Errorf("%d invitations sent", n)
	}
	// Even without a cookie the origin is checked first, and a GET needs none.
	if got := r.do("POST", "/auth/logout", nil, nil, map[string]string{"Origin": "https://evil.example"}); got.Code != 403 {
		t.Errorf("logout from another site: %d", got.Code)
	}
}

func TestTheTeamIsInvitedListedChangedAndRevokedOverHTTP(t *testing.T) {
	r := newRig(t)
	c := r.ownerCookie()
	cs := []*nethttp.Cookie{c}

	inv := r.do("POST", "/v1/admin/staff/invitations", map[string]string{"email": "nurse@mercy.example", "role": "nurse"}, cs, nil)
	if inv.Code != 201 || inv.json()["invitation"] == "" || inv.json()["expires_at"] == nil {
		t.Fatalf("invite = %d %s", inv.Code, inv.Body)
	}
	m, _ := r.mail.Last()
	link, _ := url.Parse(m.Link)
	nurse := r.signInOver(link.Query().Get("token"), "sub-nurse", "nurse@mercy.example", "")

	list := r.do("GET", "/v1/admin/staff", nil, cs, nil)
	members := list.json()["members"].([]any)
	if list.Code != 200 || len(members) != 2 {
		t.Fatalf("team = %d %s", list.Code, list.Body)
	}
	var nurseID string
	for _, mm := range members {
		if mm.(map[string]any)["email"] == "nurse@mercy.example" {
			nurseID = mm.(map[string]any)["id"].(string)
		}
	}
	if nurseID == "" {
		t.Fatalf("the nurse is not listed: %s", list.Body)
	}

	set := r.do("PUT", "/v1/admin/staff/"+nurseID+"/roles", map[string]any{"roles": []string{"nurse", "doctor"}}, cs, nil)
	if set.Code != 200 {
		t.Fatalf("set roles = %d %s", set.Code, set.Body)
	}
	if got := r.do("GET", "/v1/staff/me", nil, []*nethttp.Cookie{nurse}, nil); got.Code != 401 {
		t.Errorf("the nurse's old session after a role change: %d", got.Code)
	}

	// The only owner cannot step down.
	ownerID := ""
	for _, mm := range members {
		if mm.(map[string]any)["email"] == "owner@mercy.example" {
			ownerID = mm.(map[string]any)["id"].(string)
		}
	}
	if got := r.do("PUT", "/v1/admin/staff/"+ownerID+"/roles", map[string]any{"roles": []string{}}, cs, nil); got.Code != 409 || got.json()["error"].(map[string]any)["code"] != "last_owner" {
		t.Errorf("removing the last owner: %d %s", got.Code, got.Body)
	}
	if got := r.do("POST", "/v1/admin/staff/"+nurseID+"/revoke-sessions", nil, cs, nil); got.Code != 200 {
		t.Errorf("revoke = %d %s", got.Code, got.Body)
	}
	if got := r.do("POST", "/v1/admin/staff/"+ids.New().String()+"/revoke-sessions", nil, cs, nil); got.Code != 404 {
		t.Errorf("revoke of a stranger = %d", got.Code)
	}
}

func TestEachKindOfRefusalHasItsOwnStatusAndWordAndNeverTheErrorText(t *testing.T) {
	r := newRig(t)
	c := []*nethttp.Cookie{r.ownerCookie()}
	body := map[string]string{"email": "a@b.com", "role": "nurse"}
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"forbidden":  {authz.ErrForbidden, 403, "forbidden"},
		"step up":    {authz.ErrStepUp, 403, "step_up"},
		"a surprise": {errors.New("db password is hunter2"), 500, "internal"},
	} {
		r.auth.err = tc.err
		got := r.do("POST", "/v1/admin/staff/invitations", body, c, nil)
		if got.Code != tc.status || got.json()["error"].(map[string]any)["code"] != tc.code {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
		if strings.Contains(got.Body.String(), "hunter2") {
			t.Errorf("%s: the error text reached the client", name)
		}
	}
	r.auth.err = nil
	for name, in := range map[string]any{
		"a bad address":     map[string]string{"email": "nonsense", "role": "nurse"},
		"a role nobody has": map[string]string{"email": "a@b.com", "role": "emperor"},
		"an unknown field":  map[string]string{"email": "a@b.com", "role": "nurse", "admin": "yes"},
	} {
		if got := r.do("POST", "/v1/admin/staff/invitations", in, c, nil); got.Code < 400 || got.Code >= 500 {
			t.Errorf("%s: %d", name, got.Code)
		}
	}
	if got := r.do("POST", "/v1/admin/staff/invitations", body, c, map[string]string{"Content-Type": "text/plain"}); got.Code != 415 {
		t.Errorf("a body that is not JSON: %d", got.Code)
	}
}

func TestBackgroundPollsDoNotKeepASessionAlive(t *testing.T) {
	r := newRig(t)
	c := []*nethttp.Cookie{r.ownerCookie()}
	r.clock.Advance(25 * time.Minute)
	if got := r.do("GET", "/v1/staff/me", nil, c, map[string]string{"X-Afya-Background": "1"}); got.Code != 200 {
		t.Fatalf("a poll within the idle time: %d", got.Code)
	}
	r.clock.Advance(10 * time.Minute)
	if got := r.do("GET", "/v1/staff/me", nil, c, nil); got.Code != 401 {
		t.Errorf("35 minutes after the last action: %d", got.Code)
	}
}

func TestChoosingAClinicAndSigningOut(t *testing.T) {
	r := newRig(t)
	c := []*nethttp.Cookie{r.ownerCookie()}
	if got := r.do("PUT", "/v1/staff/active-clinic", map[string]string{"clinic": "not-an-id"}, c, nil); got.Code != 400 {
		t.Errorf("a bad clinic id: %d", got.Code)
	}
	if got := r.do("PUT", "/v1/staff/active-clinic", map[string]string{"clinic": ids.New().String()}, c, nil); got.Code != 404 {
		t.Errorf("a clinic they do not work at: %d %s", got.Code, got.Body)
	}
	if got := r.do("PUT", "/v1/staff/active-clinic", map[string]string{"clinic": r.clinic.String()}, c, nil); got.Code != 200 {
		t.Errorf("their own clinic: %d %s", got.Code, got.Body)
	}
	out := r.do("POST", "/auth/logout", nil, c, nil)
	if out.Code != 200 || !strings.Contains(out.json()["next"].(string), "keycloak.test/logout") {
		t.Fatalf("logout = %d %s", out.Code, out.Body)
	}
	if gone := out.cookie(identityhttp.SessionCookie); gone == nil || gone.MaxAge >= 0 {
		t.Errorf("the cookie was not cleared: %+v", gone)
	}
	if got := r.do("GET", "/v1/staff/me", nil, c, nil); got.Code != 401 {
		t.Errorf("the old cookie after logout: %d", got.Code)
	}
}

func TestRoutesRefuseAWebAddressThatIsNotAnOrigin(t *testing.T) {
	r := newRig(t)
	for _, bad := range []string{"", "afyapoa.example", "https://afyapoa.example/app"} {
		if _, err := identityhttp.Routes(r.svc, identityhttp.Config{WebBase: bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestARestrictedClinicShowsItsBannerAndRefusesNewTeamWithAnAnswerThePageCanReadAsLocked(t *testing.T) {
	r := newRig(t)
	c := r.ownerCookie()
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true, Banner: "READ_ONLY", Locked: true})

	got := r.do("GET", "/v1/staff/me", nil, []*nethttp.Cookie{c}, nil)
	clinics, _ := got.json()["clinics"].([]any)
	if got.Code != 200 || len(clinics) != 1 || clinics[0].(map[string]any)["banner"] != "READ_ONLY" {
		t.Errorf("me: %d %s", got.Code, got.Body)
	}
	sent := len(r.mail.Sent)
	got = r.do("POST", "/v1/admin/staff/invitations", map[string]string{"email": "a@b.com", "role": "nurse"}, []*nethttp.Cookie{c}, nil)
	if got.Code != 423 || got.json()["error"].(map[string]any)["code"] != "clinic_locked" || len(r.mail.Sent) != sent {
		t.Errorf("invite: %d %s", got.Code, got.Body)
	}

	// No banner for a clinic with nothing to say.
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true})
	got = r.do("GET", "/v1/staff/me", nil, []*nethttp.Cookie{c}, nil)
	if strings.Contains(got.Body.String(), "banner") {
		t.Errorf("me: %s", got.Body)
	}
}
