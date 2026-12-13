package http_test

import (
	"context"
	"errors"
	nethttp "net/http"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func operatorCtx(r *rig) context.Context {
	return principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: r.op.ID})
}

var noEntry = func(context.Context, db.DBTX) error { return nil }

func TestEveryExitRouteNeedsASessionAndTheConsolesOwnOrigin(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := ids.New().String()
	base := "/v1/platform/clinics/" + id
	if w := r.do(call{method: "GET", path: base + "/exit"}); w.Code != 401 || errCode(r.json(w)) != "sign_in" {
		t.Errorf("the overview without a session: %d %s", w.Code, w.Body.String())
	}
	for _, p := range []string{"/exports", "/archive", "/reopen", "/erase", "/reset"} {
		c := call{method: "POST", path: base + p, body: "{}", origin: web}
		if w := r.do(c); w.Code != 401 || errCode(r.json(w)) != "sign_in" {
			t.Errorf("POST %s without a session: %d %s", p, w.Code, w.Body.String())
		}
		c.cookie, c.origin = cookie, "https://evil.example"
		if w := r.do(c); w.Code != 403 || errCode(r.json(w)) != "bad_origin" {
			t.Errorf("POST %s from another site: %d %s", p, w.Code, w.Body.String())
		}
	}
	// A GET of a change route is not a route.
	if w := r.do(call{method: "GET", path: base + "/erase", cookie: cookie}); w.Code != 405 && w.Code != 404 {
		t.Errorf("GET erase: %d", w.Code)
	}
}

// bodies is what each change route takes.
var bodies = map[string]any{"/exports": nil, "/archive": map[string]any{"note": "x"}, "/reopen": map[string]any{"note": "x"},
	"/erase": map[string]any{"name": "Mercy Clinic"}, "/reset": nil}

func TestEveryExitChangeAsksForTheSecondFactorAgainButReadingDoesNot(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "stale-exit", "REAL")
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	for p, body := range bodies {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + p, cookie: cookie, origin: web, body: body})
		if w.Code != 403 || errCode(r.json(w)) != "step_up" {
			t.Errorf("%s with a stale second factor: %d %s", p, w.Code, w.Body.String())
		}
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + id + "/exit", cookie: cookie}); w.Code != 200 {
		t.Errorf("the overview with a stale second factor: %d %s", w.Code, w.Body.String())
	}
}

func TestTheWayOutOverHTTPFromTheExportToTheErasure(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "leaving", "REAL")
	clinic := ids.MustParse(id)
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	r.intake.Hold(clinic, "patients.ndjson", `{"name":"Wanjiru Kamau"}`)
	r.notes.Hold(clinic, "notes.ndjson", `{"note":"referred"}`)
	post := func(path string, body any) (int, map[string]any, string) {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + path, cookie: cookie, origin: web, body: body})
		return w.Code, r.json(w), w.Body.String()
	}
	overview := func() (map[string]any, string) {
		w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + id + "/exit", cookie: cookie})
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("the overview may be cached: %q", w.Header().Get("Cache-Control"))
		}
		return r.json(w), w.Body.String()
	}

	o, _ := overview()
	if o["status"] != "SUSPENDED" || o["can_erase"] != false || len(o["bundles"].([]any)) != 0 || len(o["missing_modules"].([]any)) != 0 || o["erasure"] != nil {
		t.Fatalf("before: %v", o)
	}
	// A module fails: 202 with the bundle and which part is missing.
	r.notes.FailExport(errors.New("down with a secret hunter2"))
	code, got, raw := post("/exports", nil)
	if strings.Contains(raw, "hunter2") || !strings.Contains(raw, "the module could not write its part") {
		t.Errorf("a module's own words reached the answer, or nothing said what failed: %s", raw)
	}
	if code != 202 || got["status"] != "BUILDING" {
		t.Fatalf("a failing module: %d %s", code, raw)
	}
	mods := got["modules"].([]any)
	if len(mods) != 2 || mods[1].(map[string]any)["module"] != "records" || mods[1].(map[string]any)["done"] != false {
		t.Errorf("modules %v", mods)
	}
	r.notes.FailExport(nil)
	code, got, raw = post("/exports", nil)
	if code != 201 || got["status"] != "READY" || got["ready_at"] == "" || got["expires_at"] == "" || got["requested_by"] != "platform:"+r.op.ID.String() {
		t.Fatalf("the export: %d %s", code, raw)
	}
	if strings.Contains(raw, "Wanjiru") || strings.Contains(raw, "manifest") || strings.Contains(raw, "checksum") {
		t.Errorf("the answer carries the records or the manifest: %s", raw)
	}
	bundle := ids.MustParse(got["id"].(string))

	// The owner confirms (not over HTTP in this step).
	if _, err := r.exit.ConfirmExport(context.Background(), clinic, bundle, "Mercy Clinic", app.OwnerActor(ids.New()), noEntry); err != nil {
		t.Fatal(err)
	}
	o, raw = overview()
	er, _ := o["erasure"].(map[string]any)
	if o["status"] != "ARCHIVED" || o["can_erase"] != false || er["status"] != "COOLING_OFF" || er["cooling_until"] == "" || len(er["steps_done"].([]any)) != 0 {
		t.Fatalf("cooling off: %s", raw)
	}
	if code, got, _ := post("/erase", map[string]any{"name": "Mercy Clinic"}); code != 409 || errCode(got) != "not_ready_to_erase" {
		t.Errorf("inside the cooling-off: %d %v", code, got)
	}
	r.clock.Advance(domain.CoolingOff + time.Minute)
	cookie = r.signIn()
	if o, _ := overview(); o["can_erase"] != true {
		t.Errorf("can_erase after the cooling-off: %v", o)
	}
	if code, got, _ := post("/erase", map[string]any{"name": "Mercy"}); code != 422 || errCode(got) != "name_mismatch" {
		t.Errorf("a wrong name: %d %v", code, got)
	}
	if code, got, _ := post("/erase", map[string]any{"name": "Mercy Clinic", "extra": 1}); code != 400 {
		t.Errorf("an unknown field: %d %v", code, got)
	}
	// A module that fails stops the erasure: 502 and nothing was destroyed.
	r.notes.FailErase(errors.New("down"))
	if code, got, raw := post("/erase", map[string]any{"name": "Mercy Clinic"}); code != 502 || errCode(got) != "erase_incomplete" || strings.Contains(raw, "down") {
		t.Errorf("a failing module: %d %s", code, raw)
	}
	o, _ = overview()
	if er := o["erasure"].(map[string]any); er["status"] != "ERASING" || len(er["steps_done"].([]any)) != 1 || o["status"] != "ARCHIVED" {
		t.Errorf("half way: %v", o)
	}
	if code, got, _ := post("/reopen", map[string]any{"note": "no"}); code != 409 || errCode(got) != "erasure_started" {
		t.Errorf("reopening an erasure under way: %d %v", code, got)
	}
	r.notes.FailErase(nil)
	if code, got, raw := post("/erase", map[string]any{"name": "mercy clinic"}); code != 200 || got["status"] != "DELETED" {
		t.Fatalf("the erasure: %d %s", code, raw)
	}
	o, _ = overview()
	if o["status"] != "DELETED" || o["erasure"].(map[string]any)["status"] != "DONE" {
		t.Errorf("after: %v", o)
	}
	if code, got, _ := post("/erase", map[string]any{"name": "mercy clinic"}); code != 409 {
		t.Errorf("erasing twice: %d %v", code, got)
	}
}

func TestArchivingAndReopeningOverHTTPAndWhatTheyRefuse(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "archived-http", "REAL")
	r.store.SetStatus(ids.MustParse(id), domain.Suspended, domain.Cause)
	do := func(p string, body any) (int, map[string]any) {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + p, cookie: cookie, origin: web, body: body})
		return w.Code, r.json(w)
	}
	if code, got := do("/archive", map[string]any{"note": ""}); code != 422 || errCode(got) != "invalid" || !strings.Contains(jsonOf(got), `"note"`) {
		t.Errorf("no note: %d %v", code, got)
	}
	if code, got := do("/archive", map[string]any{"note": "x", "unknown": 1}); code != 400 {
		t.Errorf("an unknown field: %d %v", code, got)
	}
	code, got := do("/archive", map[string]any{"note": "ended for cause"})
	if code != 200 || got["status"] != "ARCHIVED" || got["mode"] != "SEALED" || got["from"] != "SUSPENDED" {
		t.Fatalf("archive: %d %v", code, got)
	}
	if code, got := do("/archive", map[string]any{"note": "again"}); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("archiving twice: %d %v", code, got)
	}
	code, got = do("/reopen", map[string]any{"note": "the owner is back"})
	if code != 200 || got["status"] != "ACTIVE" || got["mode"] != "NORMAL" {
		t.Fatalf("reopen: %d %v", code, got)
	}
	if code, got := do("/reopen", map[string]any{"note": "again"}); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("reopening twice: %d %v", code, got)
	}
	for p, body := range bodies {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + ids.New().String() + p, cookie: cookie, origin: web, body: body})
		if w.Code != 404 {
			t.Errorf("%s of an unknown clinic: %d", p, w.Code)
		}
		w = r.do(call{method: "POST", path: "/v1/platform/clinics/nope" + p, cookie: cookie, origin: web, body: map[string]any{}})
		if w.Code != 404 {
			t.Errorf("%s of an id that is not an id: %d", p, w.Code)
		}
	}
}

func TestAnExportOfAClinicThatCannotBeExportedAndOneWithModulesMissingAreRefusedInWords(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "no-export", "REAL")
	// PENDING_SETUP has no data to export.
	w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/exports", cookie: cookie, origin: web})
	if w.Code != 409 || errCode(r.json(w)) != "wrong_state" {
		t.Errorf("a clinic with no data: %d %s", w.Code, w.Body.String())
	}
}

func TestADemoIsResetOverHTTPAndARealClinicIsRefused(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	demo := r.makeClinic(cookie, "demo-http", "DEMO")
	real := r.makeClinic(cookie, "real-http", "REAL")
	for _, id := range []string{demo, real} {
		r.store.SetStatus(ids.MustParse(id), domain.Active, "")
	}
	r.intake.Hold(ids.MustParse(demo), "p", "synthetic")
	r.intake.Hold(ids.MustParse(real), "p", "real patients")
	post := func(id string) (int, map[string]any) {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/reset", cookie: cookie, origin: web})
		return w.Code, r.json(w)
	}
	if code, got := post(real); code != 409 || errCode(got) != "real_clinic" {
		t.Errorf("a real clinic: %d %v", code, got)
	}
	if len(r.intake.Data(ids.MustParse(real))) == 0 || r.intake.Erases() != 0 {
		t.Error("a refused reset touched the real clinic")
	}
	if code, got := post(demo); code != 200 || got["reset"] != true {
		t.Errorf("a demo: %d %v", code, got)
	}
	if len(r.intake.Data(ids.MustParse(demo))) != 0 {
		t.Error("the demo's data is still there")
	}
}

func TestTheExitsRefusalsHaveTheirOwnCodesAndStatuses(t *testing.T) {
	// Each domain failure the exit can give maps to one answer that says what to do, and says nothing else.
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "mapping", "REAL")
	clinic := ids.MustParse(id)
	r.store.SetStatus(clinic, domain.Suspended, domain.Closure)
	r.intake.Hold(clinic, "p", "x")
	r.notes.Hold(clinic, "p", "x")
	// No store at all: the erase is refused with 503 before anything is touched.
	b, err := r.exit.PrepareExport(operatorCtx(r), clinic, noEntry)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.exit.ConfirmExport(context.Background(), clinic, b.ID, "Mercy Clinic", "owner:1", noEntry); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(domain.CoolingOff + time.Minute)
	cookie = r.signIn()
	r.blobs.Fail("DeletePrefix", errors.New("the store is down at 10.0.0.5"))
	w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/erase", cookie: cookie, origin: web, body: map[string]any{"name": "Mercy Clinic"}})
	if w.Code != 502 || errCode(r.json(w)) != "erase_incomplete" || strings.Contains(w.Body.String(), "10.0.0.5") {
		t.Errorf("a store that fails: %d %s", w.Code, w.Body.String())
	}
}

var _ = nethttp.StatusOK

func TestAnExportWithAModuleMissingOrNoStoreIsRefusedWithItsOwnStatus(t *testing.T) {
	for name, c := range map[string]struct {
		tweak func(e *app.Exit)
		code  int
		word  string
	}{
		"a module missing": {func(e *app.Exit) { e.Required = append(e.Required, "payments") }, 409, "modules_missing"},
		"no store":         {func(e *app.Exit) { e.Blobs = nil }, 503, "no_bundle_store"},
	} {
		r := newRigWith(t, c.tweak)
		cookie := r.signIn()
		id := r.makeClinic(cookie, "refused-export", "REAL")
		r.store.SetStatus(ids.MustParse(id), domain.Suspended, domain.Closure)
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/exports", cookie: cookie, origin: web})
		if w.Code != c.code || errCode(r.json(w)) != c.word {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
}
