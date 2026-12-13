package http_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	tenancyhttp "github.com/mrazi22/afya-poa-server/internal/tenancy/internal/http"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// A fake of what Identity gives the owner's routes: the guard needs an X-Session header (else 401 sign_in), and the
// authz answers by X-Who: "owner" (the default), "admin" (not the owner), "stale" (the second factor is old for what
// changes something) or "nobody".
type fakeOwnerAuthz struct{ clinic, user ids.ID }

func (a fakeOwnerAuthz) Authorize(ctx context.Context, act ports.OwnerAction) (ports.OwnerCaller, error) {
	who, _ := ctx.Value(whoKey{}).(string)
	switch {
	case who == "nobody":
		return ports.OwnerCaller{}, ports.ErrUnauthenticated
	case who == "admin":
		return ports.OwnerCaller{}, ports.ErrForbidden
	case who == "stale" && act == ports.OwnerManage:
		return ports.OwnerCaller{}, ports.ErrStepUp
	}
	return ports.OwnerCaller{Clinic: a.clinic, User: a.user}, nil
}

type whoKey struct{}

type recordedFacts struct {
	got  []ports.OwnerFact
	fail error
}

func (f *recordedFacts) Record(_ context.Context, _ db.DBTX, fact ports.OwnerFact, _ ids.ID) error {
	if f.fail != nil {
		return f.fail
	}
	f.got = append(f.got, fact)
	return nil
}

func guard(next nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Header.Get("X-Session") == "" {
			nethttp.Error(w, `{"error":{"code":"sign_in"}}`, nethttp.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), whoKey{}, r.Header.Get("X-Who"))))
	})
}

type ownerRig struct {
	*rig
	h      nethttp.Handler
	clinic ids.ID
	facts  *recordedFacts
}

func newOwnerRig(t *testing.T, tweak func(e *app.Exit)) *ownerRig {
	t.Helper()
	r := newRigWith(t, tweak)
	cookie := r.signIn()
	clinic := ids.MustParse(r.makeClinic(cookie, "mercy-owner", "REAL"))
	r.store.SetStatus(clinic, domain.Active, "")
	r.intake.Hold(clinic, "patients.ndjson", `{"name":"Wanjiru Kamau"}`)
	r.notes.Hold(clinic, "notes.ndjson", `{"note":"chest pain"}`)
	o := &ownerRig{rig: r, clinic: clinic, facts: &recordedFacts{}}
	owner, err := app.NewOwner(&app.Owner{Exit: r.exit, Authz: fakeOwnerAuthz{clinic: clinic, user: ids.New()}, Facts: o.facts})
	if err != nil {
		t.Fatal(err)
	}
	o.h = httpx.Handler(nil, nil, tenancyhttp.OwnerRoutes(owner, guard, nil)...)
	return o
}

func (o *ownerRig) call(method, path string, body any, who string) *httptest.ResponseRecorder {
	o.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if who != "none" {
		req.Header.Set("X-Session", "yes")
	}
	req.Header.Set("X-Who", who)
	rec := httptest.NewRecorder()
	o.h.ServeHTTP(rec, req)
	return rec
}

func objOf(rec *httptest.ResponseRecorder) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	return m
}

func TestTheOwnersRoutesAreBehindTheGuardAndAskWhoIsAsking(t *testing.T) {
	o := newOwnerRig(t, nil)
	id := ids.New().String()
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/admin/clinic/exit"}, {"POST", "/v1/admin/clinic/closure-request"}, {"POST", "/v1/admin/clinic/exports"},
		{"GET", "/v1/admin/clinic/exports/" + id}, {"POST", "/v1/admin/clinic/exports/" + id + "/confirm"}, {"GET", "/v1/admin/clinic/exports/" + id + "/download"},
	} {
		var body any
		if strings.HasSuffix(c.path, "/confirm") {
			body = map[string]string{"name": "Mercy Clinic"}
		}
		if w := o.call(c.method, c.path, body, "none"); w.Code != 401 {
			t.Errorf("%s %s without a session: %d", c.method, c.path, w.Code)
		}
		for who, want := range map[string]struct {
			code int
			word string
		}{"nobody": {401, "sign_in"}, "admin": {403, "forbidden"}} {
			w := o.call(c.method, c.path, body, who)
			if w.Code != want.code || errCode(objOf(w)) != want.word {
				t.Errorf("%s %s as %s: %d %s", c.method, c.path, who, w.Code, w.Body)
			}
		}
	}
	// What changes something, and the download, need a fresh second factor; looking does not.
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/admin/clinic/closure-request"}, {"POST", "/v1/admin/clinic/exports"}, {"GET", "/v1/admin/clinic/exports/" + id + "/download"},
	} {
		if w := o.call(c.method, c.path, nil, "stale"); w.Code != 403 || errCode(objOf(w)) != "step_up" {
			t.Errorf("%s %s with an old second factor: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	if w := o.call("GET", "/v1/admin/clinic/exit", nil, "stale"); w.Code != 200 {
		t.Errorf("looking with an old second factor: %d", w.Code)
	}
	if c, _, _ := o.store.Find(context.Background(), o.clinic); c.Status != domain.Active || len(o.facts.got) != 0 {
		t.Errorf("a refused request changed something: %s, %v", c.Status, o.facts.got)
	}
}

func TestTheOwnerClosesBuildsConfirmsAndDownloadsOverHTTP(t *testing.T) {
	o := newOwnerRig(t, nil)
	v := o.call("GET", "/v1/admin/clinic/exit", nil, "owner")
	j := objOf(v)
	if v.Code != 200 || j["status"] != "ACTIVE" || j["can_close"] != true || j["export_available"] != true || v.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("before: %d %s", v.Code, v.Body)
	}

	c := o.call("POST", "/v1/admin/clinic/closure-request", nil, "owner")
	if c.Code != 200 || objOf(c)["status"] != "SUSPENDED" || objOf(c)["mode"] != "WIND_DOWN" || c.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("closing: %d %s", c.Code, c.Body)
	}
	if w := o.call("POST", "/v1/admin/clinic/closure-request", nil, "owner"); w.Code != 409 || errCode(objOf(w)) != "wrong_state" {
		t.Errorf("closing twice: %d %s", w.Code, w.Body)
	}

	// One module fails: 202 with the bundle, and nothing of the failure's text.
	o.notes.FailExport(errors.New("10.0.0.5: password=hunter2"))
	b := o.call("POST", "/v1/admin/clinic/exports", nil, "owner")
	if b.Code != 202 || objOf(b)["status"] != "BUILDING" || strings.Contains(b.Body.String(), "hunter2") || strings.Contains(b.Body.String(), "last_error") {
		t.Fatalf("first press: %d %s", b.Code, b.Body)
	}
	// A bundle still being built cannot be downloaded, or confirmed.
	building := objOf(b)["id"].(string)
	if w := o.call("GET", "/v1/admin/clinic/exports/"+building+"/download", nil, "owner"); w.Code != 409 || errCode(objOf(w)) != "bundle_not_ready" {
		t.Errorf("downloading a bundle that is not ready: %d %s", w.Code, w.Body)
	}
	if w := o.call("POST", "/v1/admin/clinic/exports/"+building+"/confirm", map[string]string{"name": "Mercy Clinic"}, "owner"); w.Code != 409 {
		t.Errorf("confirming a bundle that is not ready: %d %s", w.Code, w.Body)
	}
	o.notes.FailExport(nil)
	b = o.call("POST", "/v1/admin/clinic/exports", nil, "owner")
	bj := objOf(b)
	if b.Code != 201 || bj["status"] != "READY" || len(bj["modules"].([]any)) != 2 {
		t.Fatalf("second press: %d %s", b.Code, b.Body)
	}
	if regexp.MustCompile(`[0-9a-f]{64}`).MatchString(b.Body.String()) {
		t.Errorf("the bundle shows a file's hash: %s", b.Body)
	}
	for _, leak := range []string{"requested_by", "object", "sha256", "prefix", "owner:"} {
		if strings.Contains(b.Body.String(), leak) {
			t.Errorf("the bundle shows %q: %s", leak, b.Body)
		}
	}
	id := bj["id"].(string)
	if g := o.call("GET", "/v1/admin/clinic/exports/"+id, nil, "owner"); g.Code != 200 || objOf(g)["id"] != id || g.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("get: %d %s", g.Code, g.Body)
	}
	if g := o.call("GET", "/v1/admin/clinic/exports/"+ids.New().String(), nil, "owner"); g.Code != 404 || errCode(objOf(g)) != "not_found" {
		t.Errorf("an unknown bundle: %d %s", g.Code, g.Body)
	}
	if g := o.call("GET", "/v1/admin/clinic/exports/not-an-id", nil, "owner"); g.Code != 404 {
		t.Errorf("a bad id: %d", g.Code)
	}

	z := o.call("GET", "/v1/admin/clinic/exports/"+id+"/download", nil, "owner")
	if z.Code != 200 || z.Header().Get("Content-Type") != "application/zip" || !strings.HasPrefix(z.Header().Get("Content-Disposition"), "attachment;") ||
		z.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("download: %d %v", z.Code, z.Header())
	}
	zr, err := zip.NewReader(bytes.NewReader(z.Body.Bytes()), int64(z.Body.Len()))
	if err != nil || len(zr.File) < 3 {
		t.Fatalf("zip: %v, %d files", err, len(zr.File))
	}

	for name, body := range map[string]any{"a wrong name": map[string]string{"name": "Another Clinic"}, "no name": map[string]string{"name": ""}} {
		if w := o.call("POST", "/v1/admin/clinic/exports/"+id+"/confirm", body, "owner"); w.Code != 422 || errCode(objOf(w)) != "name_mismatch" {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := o.call("POST", "/v1/admin/clinic/exports/"+id+"/confirm", map[string]any{"name": "Mercy Clinic", "x": 1}, "owner"); w.Code != 400 {
		t.Errorf("an unknown field: %d", w.Code)
	}
	cf := o.call("POST", "/v1/admin/clinic/exports/"+id+"/confirm", map[string]string{"name": "Mercy Clinic"}, "owner")
	cj := objOf(cf)
	if cf.Code != 200 || cj["status"] != "COOLING_OFF" || cj["cooling_until"] == "" || cf.Header().Get("Cache-Control") != "no-store" || strings.Contains(cf.Body.String(), "owner:") {
		t.Fatalf("confirm: %d %s", cf.Code, cf.Body)
	}
	after := objOf(o.call("GET", "/v1/admin/clinic/exit", nil, "owner"))
	if after["status"] != "ARCHIVED" || after["mode"] != "SEALED" || after["can_close"] != false || after["erasure"].(map[string]any)["status"] != "COOLING_OFF" {
		t.Errorf("after: %v", after)
	}
	want := []ports.OwnerFact{ports.OwnerClosureRequested, ports.OwnerExportCreated, ports.OwnerExportConfirmed}
	if len(o.facts.got) < 3 || o.facts.got[0] != want[0] || o.facts.got[1] != want[1] || o.facts.got[len(o.facts.got)-1] != want[2] {
		t.Errorf("entries %v", o.facts.got)
	}
}

func TestADamagedBundleSendsNothingAndIsNotDescribed(t *testing.T) {
	o := newOwnerRig(t, nil)
	o.call("POST", "/v1/admin/clinic/closure-request", nil, "owner")
	b := objOf(o.call("POST", "/v1/admin/clinic/exports", nil, "owner"))
	id := b["id"].(string)
	for _, k := range o.blobs.Keys() {
		o.blobs.Corrupt(k)
	}
	z := o.call("GET", "/v1/admin/clinic/exports/"+id+"/download", nil, "owner")
	if z.Code != 502 || errCode(objOf(z)) != "bundle_damaged" || z.Header().Get("Content-Type") == "application/zip" || strings.Contains(z.Body.String(), o.clinic.String()) {
		t.Errorf("a damaged bundle: %d %v %s", z.Code, z.Header(), z.Body)
	}
}

func TestTheOwnersExportRefusalsHaveTheirOwnStatus(t *testing.T) {
	for name, c := range map[string]struct {
		tweak func(e *app.Exit)
		code  int
		word  string
	}{
		"a module missing": {func(e *app.Exit) { e.Required = append(e.Required, "payments") }, 409, "modules_missing"},
		"no store":         {func(e *app.Exit) { e.Blobs = nil }, 503, "no_bundle_store"},
	} {
		o := newOwnerRig(t, c.tweak)
		o.call("POST", "/v1/admin/clinic/closure-request", nil, "owner")
		w := o.call("POST", "/v1/admin/clinic/exports", nil, "owner")
		if w.Code != c.code || errCode(objOf(w)) != c.word {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		if v := objOf(o.call("GET", "/v1/admin/clinic/exit", nil, "owner")); v["export_available"] != false {
			t.Errorf("%s: the view says an export is available", name)
		}
	}
}

func TestAnEntryThatCannotBeWrittenStopsTheOwnersChangeWithAnInternalError(t *testing.T) {
	o := newOwnerRig(t, nil)
	o.facts.fail = errors.New("the trail is down")
	w := o.call("POST", "/v1/admin/clinic/closure-request", nil, "owner")
	if w.Code != 500 || errCode(objOf(w)) != "internal" || strings.Contains(w.Body.String(), "trail") {
		t.Errorf("closing with no entry: %d %s", w.Code, w.Body)
	}
	if c, _, _ := o.store.Find(context.Background(), o.clinic); c.Status != domain.Active {
		t.Errorf("the clinic is %s", c.Status)
	}
}
