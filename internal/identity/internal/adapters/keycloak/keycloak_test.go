package keycloak_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/keycloak"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

var now = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

// idp is an identity provider that follows the standards closely enough to test against: it issues
// ID tokens signed with a generated key and serves the key set. It keeps what it was sent.
type idp struct {
	t         *testing.T
	srv       *httptest.Server
	key       *rsa.PrivateKey
	kid       string
	claims    map[string]any
	alg       string
	lastForm  url.Values
	certHits  atomic.Int32
	status    int // the token endpoint's answer when not 200
	mu        sync.Mutex
	published bool
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{t: t, key: k, kid: "key-1", alg: "RS256", published: true}
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/afya/protocol/openid-connect/certs", func(w http.ResponseWriter, _ *http.Request) {
		p.certHits.Add(1)
		p.mu.Lock()
		defer p.mu.Unlock()
		keys := []map[string]string{}
		if p.published {
			keys = append(keys, map[string]string{
				"kty": "RSA", "kid": p.kid, "use": "sig", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString([]byte{1, 0, 1}),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	})
	mux.HandleFunc("/realms/afya/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		p.lastForm = r.PostForm
		status := p.status
		p.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if r.PostForm.Get("grant_type") == "client_credentials" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "service-token", "expires_in": 300})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": p.token(), "access_token": "x"})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	p.reset()
	return p
}

func (p *idp) issuer() string { return p.srv.URL + "/realms/afya" }

// reset makes the claims of a good second-factor sign-in.
func (p *idp) reset() {
	p.claims = map[string]any{
		"iss": p.issuer(), "sub": "kc-user-1", "aud": "afya-api", "azp": "afya-api",
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "auth_time": now.Add(-time.Minute).Unix(),
		"nonce": "n-1", "email": "Dr@Mercy.example", "email_verified": true, "name": "Dr Wanjiru",
		"amr": []string{"pwd", "otp"},
	}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// token signs the current claims.
func (p *idp) token() string {
	hdr, _ := json.Marshal(map[string]string{"alg": p.alg, "kid": p.kid, "typ": "JWT"})
	pl, _ := json.Marshal(p.claims)
	signed := b64(hdr) + "." + b64(pl)
	if p.alg != "RS256" {
		return signed + "." + b64([]byte("sig"))
	}
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, sum[:])
	if err != nil {
		p.t.Fatal(err)
	}
	return signed + "." + b64(sig)
}

func (p *idp) client(t *testing.T, mod func(*keycloak.Config)) *keycloak.OIDC {
	t.Helper()
	cfg := keycloak.Config{
		Issuer: p.issuer(), ClientID: "afya-api", ClientSecret: "s3cret", RedirectURI: "https://api.afyapoa.example/auth/callback",
		Now: func() time.Time { return now },
	}
	if mod != nil {
		mod(&cfg)
	}
	o, err := keycloak.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestAGoodTokenGivesTheClaimsAndTheRequestCarriesPKCEAndTheSecret(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	got, err := o.Exchange(context.Background(), "code-1", "verifier-1", "n-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "kc-user-1" || got.Email != "Dr@Mercy.example" || !got.EmailVerified || got.Name != "Dr Wanjiru" || !got.MFA || !got.AuthTime.Equal(now.Add(-time.Minute)) {
		t.Errorf("claims = %+v", got)
	}
	f := p.lastForm
	if f.Get("grant_type") != "authorization_code" || f.Get("code") != "code-1" || f.Get("code_verifier") != "verifier-1" ||
		f.Get("client_id") != "afya-api" || f.Get("client_secret") != "s3cret" || f.Get("redirect_uri") != "https://api.afyapoa.example/auth/callback" {
		t.Errorf("token request = %v", f)
	}
}

func TestTheSecondFactorIsReadFromAmrOrAcrAndNothingElse(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	for name, tc := range map[string]struct {
		mod  func(map[string]any)
		want bool
	}{
		"otp in amr":               {func(c map[string]any) { c["amr"] = []string{"pwd", "otp"} }, true},
		"hardware key in amr":      {func(c map[string]any) { c["amr"] = []string{"hwk"} }, true},
		"a single amr string":      {func(c map[string]any) { c["amr"] = "mfa" }, true},
		"acr 2":                    {func(c map[string]any) { delete(c, "amr"); c["acr"] = "2" }, true},
		"password only":            {func(c map[string]any) { c["amr"] = []string{"pwd"} }, false},
		"acr 1 (password)":         {func(c map[string]any) { delete(c, "amr"); c["acr"] = "1" }, false},
		"no claims at all":         {func(c map[string]any) { delete(c, "amr") }, false},
		"a made-up method":         {func(c map[string]any) { c["amr"] = []string{"vibes"} }, false},
		"an amr of the wrong type": {func(c map[string]any) { c["amr"] = 7 }, false},
	} {
		p.reset()
		tc.mod(p.claims)
		got, err := o.Exchange(context.Background(), "c", "v", "n-1")
		if err != nil || got.MFA != tc.want {
			t.Errorf("%s: MFA = %v, %v; want %v", name, got.MFA, err, tc.want)
		}
	}
}

func TestATokenThatDoesNotCheckIsRefused(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	// The realm publishes key-1. A token naming another key is refused only once the client holds the
	// published set, so the set is fetched with a good token first, whatever order the cases run in.
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(){
		"another issuer":                         func() { p.claims["iss"] = "https://evil.example/realms/afya" },
		"another client":                         func() { p.claims["aud"] = "someone-else" },
		"a list of audiences with the wrong azp": func() { p.claims["aud"] = []string{"afya-api", "other"}; p.claims["azp"] = "other" },
		"expired":                                func() { p.claims["exp"] = now.Add(-time.Minute).Unix() },
		"no expiry":                              func() { delete(p.claims, "exp") },
		"issued in the future":                   func() { p.claims["iat"] = now.Add(time.Hour).Unix() },
		"another nonce":                          func() { p.claims["nonce"] = "n-2" },
		"no nonce":                               func() { delete(p.claims, "nonce") },
		"no subject":                             func() { p.claims["sub"] = "" },
		"signed with a key the realm does not publish": func() { p.kid = "key-9" },
		"alg none":  func() { p.alg = "none" },
		"alg HS256": func() { p.alg = "HS256" },
	} {
		p.reset()
		p.kid, p.alg = "key-1", "RS256"
		mod()
		if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p.reset()
	p.kid, p.alg = "key-1", "RS256"
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err != nil {
		t.Errorf("a good token after the bad ones: %v", err)
	}
	if _, err := o.Exchange(context.Background(), "c", "v", ""); err == nil {
		t.Error("an empty nonce matched")
	}
	// A list of audiences naming this client with the right azp is fine.
	p.claims["aud"] = []string{"afya-api", "account"}
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err != nil {
		t.Errorf("two audiences, right azp: %v", err)
	}
}

func TestATamperedOrWronglySignedTokenIsRefused(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	good := p.token()
	parts := strings.Split(good, ".")

	forged := map[string]any{}
	for k, v := range p.claims {
		forged[k] = v
	}
	forged["email"] = "attacker@evil.example"
	pl, _ := json.Marshal(forged)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	signed := parts[0] + "." + b64(pl)
	sum := sha256.Sum256([]byte(signed))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, other, crypto.SHA256, sum[:])

	for name, tok := range map[string]string{
		"claims changed, signature kept": parts[0] + "." + b64(pl) + "." + parts[2],
		"signed by another key":          signed + "." + b64(sig),
		"no signature":                   parts[0] + "." + parts[1] + ".",
		"two parts":                      parts[0] + "." + parts[1],
		"garbage":                        "not a token",
	} {
		p.srv.Config.Handler = tokenHandler(p, tok)
		if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// tokenHandler answers every request with a token response carrying tok, and the real key set.
func tokenHandler(p *idp, tok string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/certs") {
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
				"kty": "RSA", "kid": p.kid, "use": "sig", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(p.key.N.Bytes()), "e": "AQAB",
			}}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": tok})
	})
}

func TestTheKeySetIsFetchedOnceAndRefetchedRarelyForUnknownKeys(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	for range 3 {
		if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := p.certHits.Load(); n != 1 {
		t.Errorf("key set fetched %d times for three good tokens", n)
	}
	p.kid = "rotated"
	for range 5 {
		_, _ = o.Exchange(context.Background(), "c", "v", "n-1")
	}
	if n := p.certHits.Load(); n != 1 {
		t.Errorf("forged key ids caused %d fetches; one per 30 seconds is the limit", n)
	}
}

func TestARotatedKeyIsPickedUpAfterTheMinimumWait(t *testing.T) {
	p := newIDP(t)
	clock := now
	o := p.client(t, func(c *keycloak.Config) { c.Now = func() time.Time { return clock } })
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err != nil {
		t.Fatal(err)
	}
	p.kid = "rotated"
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err == nil {
		t.Fatal("the rotated key was accepted at once")
	}
	clock = clock.Add(31 * time.Second)
	p.claims["exp"] = clock.Add(5 * time.Minute).Unix()
	p.claims["iat"] = clock.Unix()
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err != nil {
		t.Errorf("after the wait: %v", err)
	}
}

func TestKeycloakBeingWrongOrDownIsAnErrorNotAGuess(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	p.status = http.StatusBadRequest
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err == nil {
		t.Error("a 400 from the token endpoint was accepted")
	}
	p.status = 0
	p.published = false
	if _, err := o.Exchange(context.Background(), "c", "v", "n-1"); err == nil {
		t.Error("a realm with no signing key was accepted")
	}
	p.srv.Close()
	if _, err := p.client(t, nil).Exchange(context.Background(), "c", "v", "n-1"); err == nil {
		t.Error("a Keycloak that is down was accepted")
	}
}

func TestTheAuthorizationURLCarriesEverythingTheFlowNeeds(t *testing.T) {
	p := newIDP(t)
	o := p.client(t, nil)
	u, err := url.Parse(o.AuthURL(ports.AuthRequest{State: "st", Nonce: "no", Challenge: "ch", LoginHint: "a@b.com"}))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/realms/afya/protocol/openid-connect/auth" || q.Get("response_type") != "code" || q.Get("client_id") != "afya-api" ||
		q.Get("state") != "st" || q.Get("nonce") != "no" || q.Get("code_challenge") != "ch" || q.Get("code_challenge_method") != "S256" ||
		q.Get("login_hint") != "a@b.com" || !strings.Contains(q.Get("scope"), "openid") || q.Get("redirect_uri") == "" {
		t.Errorf("auth URL = %s", u)
	}
	out, _ := url.Parse(o.EndSessionURL("https://afyapoa.example/"))
	if out.Path != "/realms/afya/protocol/openid-connect/logout" || out.Query().Get("post_logout_redirect_uri") != "https://afyapoa.example/" {
		t.Errorf("logout URL = %s", out)
	}
}

func TestTheConfigurationIsCheckedBeforeAnythingIsSent(t *testing.T) {
	good := keycloak.Config{Issuer: "https://kc.example/realms/afya", ClientID: "c", RedirectURI: "https://api.example/auth/callback"}
	if _, err := keycloak.New(good); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*keycloak.Config){
		"plain http issuer":   func(c *keycloak.Config) { c.Issuer = "http://kc.example/realms/afya" },
		"no realm":            func(c *keycloak.Config) { c.Issuer = "https://kc.example" },
		"no client":           func(c *keycloak.Config) { c.ClientID = "" },
		"plain http callback": func(c *keycloak.Config) { c.RedirectURI = "http://api.example/auth/callback" },
		"relative callback":   func(c *keycloak.Config) { c.RedirectURI = "/auth/callback" },
	} {
		c := good
		mod(&c)
		if _, err := keycloak.New(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	local := good
	local.Issuer, local.RedirectURI = "http://localhost:8080/realms/afya", "http://localhost:8081/auth/callback"
	if _, err := keycloak.New(local); err != nil {
		t.Errorf("localhost over http: %v", err)
	}
}

// admin ---------------------------------------------------------------------------------------

type adminCall struct {
	method, path, auth string
	body               map[string]any
}

func newAdminServer(t *testing.T, answer func(adminCall) int) (*keycloak.Admin, *[]adminCall, *atomic.Int32) {
	t.Helper()
	var calls []adminCall
	var mu sync.Mutex
	var tokens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token") {
			tokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "service-token", "expires_in": 300})
			return
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		c := adminCall{method: r.Method, path: r.URL.EscapedPath(), auth: r.Header.Get("Authorization"), body: body}
		mu.Lock()
		calls = append(calls, c)
		mu.Unlock()
		w.WriteHeader(answer(c))
	}))
	t.Cleanup(srv.Close)
	a, err := keycloak.NewAdmin(keycloak.AdminConfig{Issuer: srv.URL + "/realms/afya", ClientID: "afya-admin", ClientSecret: "x", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	return a, &calls, &tokens
}

func TestOrganisationsAreMadeOnceAndAnExistingOneIsFineOnlyWhenItIsThisClinics(t *testing.T) {
	clinic := ids.New()
	status := http.StatusCreated
	a, calls, tokens := newAdminServer(t, func(adminCall) int { return status })
	if err := a.EnsureOrganisation(context.Background(), clinic, "mercy", "Mercy Clinic"); err != nil {
		t.Fatal(err)
	}
	c := (*calls)[0]
	if c.method != "POST" || c.path != "/admin/realms/afya/organizations" || c.auth != "Bearer service-token" ||
		c.body["alias"] != "mercy" || c.body["name"] != "mercy" || c.body["description"] != "Mercy Clinic" {
		t.Errorf("call = %+v (the name must be the slug: Keycloak wants names unique and display names repeat)", c)
	}
	status = http.StatusForbidden
	if err := a.EnsureOrganisation(context.Background(), clinic, "mercy", "Mercy Clinic"); err == nil {
		t.Error("a refusal was taken as success")
	}
	if n := tokens.Load(); n != 1 {
		t.Errorf("%d service tokens for the calls", n)
	}
}

// A 409 is a quiet success only when the organisation that exists was made for this clinic.
func TestAnOrganisationThatAlreadyExistsMustBeThisClinicsOwn(t *testing.T) {
	mine, theirs := ids.New(), ids.New()
	for name, tc := range map[string]struct {
		listed    string // the organisations Keycloak lists for the alias
		attribute string // the clinic id the one organisation carries
		want      bool
	}{
		"this clinic's own":       {`[{"id":"org-1","alias":"mercy"}]`, mine.String(), true},
		"another clinic's":        {`[{"id":"org-1","alias":"mercy"}]`, theirs.String(), false},
		"none carrying the alias": {`[{"id":"org-2","alias":"mercy-two"}]`, mine.String(), false},
		"nothing listed":          {`[]`, mine.String(), false},
		"no clinic id on the org": {`[{"id":"org-1","alias":"mercy"}]`, "", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token"):
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "expires_in": 300})
			case r.Method == "POST":
				w.WriteHeader(http.StatusConflict)
			case r.URL.Path == "/admin/realms/afya/organizations" && r.URL.Query().Get("exact") == "true" && r.URL.Query().Get("search") == "mercy":
				_, _ = io.WriteString(w, tc.listed)
			case r.URL.Path == "/admin/realms/afya/organizations/org-1":
				attrs := map[string][]string{}
				if tc.attribute != "" {
					attrs["clinic_id"] = []string{tc.attribute}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "org-1", "alias": "mercy", "attributes": attrs})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		a, err := keycloak.NewAdmin(keycloak.AdminConfig{Issuer: srv.URL + "/realms/afya", ClientID: "afya-admin", ClientSecret: "x", Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		err = a.EnsureOrganisation(context.Background(), mine, "mercy", "Mercy Clinic")
		if (err == nil) != tc.want {
			t.Errorf("%s: err = %v, want success=%v", name, err, tc.want)
		}
		srv.Close()
	}
}

func TestAnAccountIsSwitchedOffByItsKeycloakIdAndNothingElse(t *testing.T) {
	a, calls, _ := newAdminServer(t, func(adminCall) int { return http.StatusNoContent })
	if err := a.SetEnabled(context.Background(), "kc-user-1", false); err != nil {
		t.Fatal(err)
	}
	c := (*calls)[0]
	if c.method != "PUT" || c.path != "/admin/realms/afya/users/kc-user-1" || c.body["enabled"] != false || len(c.body) != 1 {
		t.Errorf("call = %+v", c)
	}
	for _, bad := range []string{"", "a/b", "x?y", "../admin"} {
		if err := a.SetEnabled(context.Background(), bad, false); err == nil {
			t.Errorf("subject %q was sent", bad)
		}
	}
	if len(*calls) != 1 {
		t.Errorf("%d calls, want 1", len(*calls))
	}
	failing, _, _ := newAdminServer(t, func(adminCall) int { return http.StatusNotFound })
	if err := failing.SetEnabled(context.Background(), "kc-user-2", false); err == nil {
		t.Error("a 404 was taken as success")
	}
}

func TestTheAdminClientIsCheckedBeforeAnythingIsSent(t *testing.T) {
	for name, cfg := range map[string]keycloak.AdminConfig{
		"no secret":   {Issuer: "https://kc.example/realms/afya", ClientID: "a"},
		"no realm":    {Issuer: "https://kc.example", ClientID: "a", ClientSecret: "s"},
		"plain http":  {Issuer: "http://kc.example/realms/afya", ClientID: "a", ClientSecret: "s"},
		"a deep path": {Issuer: "https://kc.example/realms/afya/x", ClientID: "a", ClientSecret: "s"},
	} {
		if _, err := keycloak.NewAdmin(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
