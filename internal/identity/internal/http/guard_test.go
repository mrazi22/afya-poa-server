package http_test

import (
	"encoding/json"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	identityhttp "github.com/mrazi22/afya-poa-server/internal/identity/internal/http"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// guarded is another module's two routes behind the guard: they answer with who the guard says is asking.
func (r *rig) guarded() nethttp.Handler {
	r.t.Helper()
	guard, err := identityhttp.Guard(r.svc, identityhttp.Config{WebBase: web, Log: slog.New(slog.NewJSONHandler(r.logs, nil)), Clock: r.clock})
	if err != nil {
		r.t.Fatal(err)
	}
	who := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
		a, ok := authz.From(req.Context())
		clinic, _ := tenant.From(req.Context())
		httpx.JSON(w, 200, map[string]any{"actor": ok, "clinic": clinic.String(), "actor_clinic": a.Clinic.String(), "owner": len(a.Roles) == 1 && a.Roles[0] == "owner"})
	})
	return httpx.Handler(nil, nil,
		httpx.Route{Pattern: "GET /v1/other/who", Handler: guard(who)},
		httpx.Route{Pattern: "POST /v1/other/who", Handler: guard(who)})
}

func (r *rig) callGuarded(h nethttp.Handler, method string, cookie *nethttp.Cookie, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://api.afyapoa.example/v1/other/who", nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func codeOf(rec *httptest.ResponseRecorder) string {
	var m struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return m.Error.Code
}

func TestTheGuardLetsAnotherModulesRouteThroughOnlyForASignedInPersonWorkingInAClinic(t *testing.T) {
	r := newRig(t)
	h := r.guarded()
	c := r.ownerCookie()

	if got := r.callGuarded(h, "GET", nil, ""); got.Code != 401 || codeOf(got) != "sign_in" {
		t.Errorf("no cookie: %d %s", got.Code, got.Body)
	}
	if got := r.callGuarded(h, "GET", &nethttp.Cookie{Name: identityhttp.SessionCookie, Value: "not-a-session"}, ""); got.Code != 401 || codeOf(got) != "sign_in" {
		t.Errorf("an unknown cookie: %d %s", got.Code, got.Body)
	}
	got := r.callGuarded(h, "GET", c, "")
	var j map[string]any
	_ = json.Unmarshal(got.Body.Bytes(), &j)
	if got.Code != 200 || j["actor"] != true || j["clinic"] != r.clinic.String() || j["actor_clinic"] != r.clinic.String() || j["owner"] != true {
		t.Errorf("the owner: %d %s", got.Code, got.Body)
	}
	// What changes something needs the web app's Origin, with a good cookie too.
	for name, origin := range map[string]string{"no origin": "", "another site": "https://evil.example"} {
		if got := r.callGuarded(h, "POST", c, origin); got.Code != 403 || codeOf(got) != "bad_origin" {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
	if got := r.callGuarded(h, "POST", c, web); got.Code != 200 {
		t.Errorf("a change from the web app: %d %s", got.Code, got.Body)
	}
	// A clinic that cannot be worked in leaves the person with none to work in: the route is not reached.
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: false})
	if got := r.callGuarded(h, "GET", c, ""); got.Code != 409 || codeOf(got) != "choose_clinic" {
		t.Errorf("a clinic that is closed: %d %s", got.Code, got.Body)
	}
}

func TestTheGuardRefusesAWebAddressThatIsNotAnOrigin(t *testing.T) {
	r := newRig(t)
	if _, err := identityhttp.Guard(r.svc, identityhttp.Config{WebBase: "https://afyapoa.example/app"}); err == nil {
		t.Error("a web address with a path")
	}
}
