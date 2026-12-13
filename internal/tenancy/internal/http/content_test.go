package http_test

import (
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func (r *rig) post(cookie, path string, body any) (int, map[string]any) {
	w := r.do(call{method: "POST", path: path, cookie: cookie, origin: web, body: body})
	return w.Code, r.json(w)
}

func (r *rig) put(cookie, path string, body any) (int, map[string]any) {
	w := r.do(call{method: "PUT", path: path, cookie: cookie, origin: web, body: body})
	return w.Code, r.json(w)
}

func (r *rig) get(cookie, path string) (int, map[string]any) {
	w := r.do(call{method: "GET", path: path, cookie: cookie})
	return w.Code, r.json(w)
}

func signoffBody(kind, ref, content, role string) map[string]any {
	return map[string]any{
		"kind": kind, "content_ref": ref, "content_hash": domain.HashOf([]byte(content)).String(),
		"signer": "Dr Wanjiru", "role": role, "signed_on": "2026-12-08", "evidence": "signed email",
	}
}

func TestContentIsSignedThenReleasedOverHTTP(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	hash := domain.HashOf([]byte("form v8")).String()

	// Nothing is signed, so the release stops.
	code, got := r.post(cookie, "/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "base_form v8", "content_hash": hash})
	if code != 422 || errCode(got) != "not_signed_off" {
		t.Fatalf("an unsigned release: %d %v", code, got)
	}
	// A wrong form says what is wrong; an unknown field is refused.
	bad := signoffBody("BASE_FORM", "", "form v8", "LAWYER")
	bad["content_hash"] = "abc"
	if code, got := r.post(cookie, "/v1/platform/signoffs", bad); code != 422 || errCode(got) != "invalid" ||
		!strings.Contains(jsonOf(got), "content_ref") || !strings.Contains(jsonOf(got), "content_hash") || !strings.Contains(jsonOf(got), `"role"`) {
		t.Errorf("a wrong sign-off: %d %v", code, got)
	}
	extra := signoffBody("BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")
	extra["force"] = true
	if code, _ := r.post(cookie, "/v1/platform/signoffs", extra); code != 400 {
		t.Errorf("an unknown field: %d", code)
	}

	code, got = r.post(cookie, "/v1/platform/signoffs", signoffBody("BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER"))
	if code != 201 || got["kind"] != "BASE_FORM" || got["content_hash"] != hash || got["role"] != "PHYSICIAN_ADVISER" || got["id"] == "" {
		t.Fatalf("a sign-off: %d %v", code, got)
	}
	signoffID := got["id"]
	if code, got := r.post(cookie, "/v1/platform/signoffs", signoffBody("BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")); code != 409 || errCode(got) != "already_recorded" {
		t.Errorf("the same approval twice: %d %v", code, got)
	}
	if code, got := r.get(cookie, "/v1/platform/signoffs?kind=BASE_FORM"); code != 200 || len(got["signoffs"].([]any)) != 1 {
		t.Errorf("the list: %d %v", code, got)
	}
	if code, _ := r.get(cookie, "/v1/platform/signoffs?kind=MENU"); code != 422 {
		t.Errorf("an unknown kind: %d", code)
	}

	// Changed content stays stopped; the signed version goes, once.
	changed := domain.HashOf([]byte("form v8 changed")).String()
	if code, got := r.post(cookie, "/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "base_form v8", "content_hash": changed}); code != 422 || errCode(got) != "not_signed_off" {
		t.Errorf("changed content: %d %v", code, got)
	}
	code, got = r.post(cookie, "/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "base_form v8", "content_hash": hash})
	if code != 201 || got["signoff_id"] != signoffID || got["content_hash"] != hash {
		t.Fatalf("release: %d %v", code, got)
	}
	if code, got := r.post(cookie, "/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "base_form v8", "content_hash": hash}); code != 409 || errCode(got) != "already_released" {
		t.Errorf("twice: %d %v", code, got)
	}
	for _, kind := range []string{"COUNTRY", "MENU"} {
		if code, got := r.post(cookie, "/v1/platform/releases/"+kind, map[string]any{"content_ref": "x", "content_hash": hash}); code != 422 || errCode(got) != "invalid" {
			t.Errorf("releasing %s: %d %v", kind, code, got)
		}
	}
	// The events and the trail.
	if ev := r.content.Events(); len(ev) != 2 || ev[0].Type != "signoff.recorded" || ev[1].Type != "content.released" {
		t.Errorf("events %+v", ev)
	}
}

func TestCountriesAndSettingsOverHTTP(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()

	// A country opens only on the lawyer's sign-off for that country.
	if code, got := r.put(cookie, "/v1/platform/countries/KE", map[string]any{"allowed": true}); code != 422 || errCode(got) != "invalid" || !strings.Contains(jsonOf(got), "signoff_id") {
		t.Errorf("no sign-off: %d %v", code, got)
	}
	if code, _ := r.put(cookie, "/v1/platform/countries/KE", map[string]any{}); code != 422 {
		t.Errorf("no allowed: %d", code)
	}
	if code, _ := r.put(cookie, "/v1/platform/countries/KE", map[string]any{"allowed": true, "signoff_id": "not-an-id"}); code != 422 {
		t.Errorf("a bad id: %d", code)
	}
	if code, _ := r.put(cookie, "/v1/platform/countries/KENYA", map[string]any{"allowed": false}); code != 422 {
		t.Errorf("a long code: %d", code)
	}
	_, ke := r.post(cookie, "/v1/platform/signoffs", signoffBody("COUNTRY", "country:KE", "KE", "LAWYER"))
	if code, got := r.put(cookie, "/v1/platform/countries/UG", map[string]any{"allowed": true, "signoff_id": ke["id"]}); code != 422 || errCode(got) != "not_signed_off" {
		t.Errorf("Kenya's sign-off for Uganda: %d %v", code, got)
	}
	code, got := r.put(cookie, "/v1/platform/countries/ke", map[string]any{"allowed": true, "signoff_id": ke["id"]})
	if code != 200 || got["country"] != "KE" || got["allowed"] != true || got["changed"] != true || got["version"] != float64(1) {
		t.Fatalf("open: %d %v", code, got)
	}
	if code, got := r.put(cookie, "/v1/platform/countries/KE", map[string]any{"allowed": true, "signoff_id": ke["id"]}); code != 200 || got["changed"] != false {
		t.Errorf("again: %d %v", code, got)
	}

	// Settings: the gate keeps its route; the others take their own values.
	if code, got := r.get(cookie, "/v1/platform/settings/invoice_due_days"); code != 200 || got["value"] != "7" || got["is_default"] != true {
		t.Errorf("the default: %d %v", code, got)
	}
	if code, got := r.put(cookie, "/v1/platform/settings/invoice_due_days", map[string]any{"value": "14"}); code != 200 || got["value"] != "14" || got["changed"] != true || got["is_default"] != false {
		t.Errorf("set: %d %v", code, got)
	}
	for name, body := range map[string]map[string]any{
		"too many days":    {"value": "90"},
		"words":            {"value": "a week"},
		"an unknown field": {"value": "9", "force": true},
	} {
		if code, _ := r.put(cookie, "/v1/platform/settings/invoice_due_days", body); code != 422 && code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, got := r.put(cookie, "/v1/platform/settings/reviews_allowed", map[string]any{"value": "true"}); code != 422 || !strings.Contains(jsonOf(got), "signoff_id") {
		t.Errorf("reviews with no sign-off: %d %v", code, got)
	}
	if code, _ := r.put(cookie, "/v1/platform/settings/reviews_allowed", map[string]any{"value": "true", "signoff_id": ke["id"]}); code != 422 {
		t.Errorf("reviews on a country's sign-off: %d", code)
	}
	_, clearance := r.post(cookie, "/v1/platform/signoffs", signoffBody("REVIEWS_CLEARANCE", "reviews_allowed", "reviews", "LAWYER"))
	if code, got := r.put(cookie, "/v1/platform/settings/reviews_allowed", map[string]any{"value": "true", "signoff_id": clearance["id"]}); code != 200 || got["value"] != "true" {
		t.Errorf("reviews on the clearance: %d %v", code, got)
	}

	// The gates page shows it all together.
	code, page := r.get(cookie, "/v1/platform/gates")
	if code != 200 {
		t.Fatalf("gates: %d %v", code, page)
	}
	if rd := page["real_data"].(map[string]any); rd["value"] != "false" {
		t.Errorf("real data: %v", rd)
	}
	if len(page["settings"].([]any)) != 3 || len(page["countries"].([]any)) != 1 || len(page["content"].([]any)) != 10 {
		t.Errorf("the page: %d settings, %d countries, %d kinds", len(page["settings"].([]any)), len(page["countries"].([]any)), len(page["content"].([]any)))
	}
	first := page["content"].([]any)[0].(map[string]any)
	if first["kind"] != "BASE_FORM" || first["releasable"] != true {
		t.Errorf("the first kind: %v", first)
	}
}

func TestEveryGovernanceRouteNeedsASessionAndTheWebAppsOriginAndAFreshFactorToChange(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	hash := domain.HashOf([]byte("x")).String()
	changes := []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", "/v1/platform/signoffs", signoffBody("BASE_FORM", "v", "x", "PHYSICIAN_ADVISER")},
		{"POST", "/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "v", "content_hash": hash}},
		{"PUT", "/v1/platform/countries/KE", map[string]any{"allowed": false}},
		{"PUT", "/v1/platform/settings/maintenance_banner", map[string]any{"value": "x"}},
	}
	reads := []string{"/v1/platform/gates", "/v1/platform/signoffs?kind=BASE_FORM", "/v1/platform/settings/invoice_due_days"}
	for _, p := range reads {
		if w := r.do(call{method: "GET", path: p}); w.Code != 401 {
			t.Errorf("GET %s without a session: %d", p, w.Code)
		}
	}
	for _, c := range changes {
		if w := r.do(call{method: c.method, path: c.path, origin: web, body: c.body}); w.Code != 401 {
			t.Errorf("%s %s without a session: %d", c.method, c.path, w.Code)
		}
		if w := r.do(call{method: c.method, path: c.path, cookie: cookie, origin: "https://evil.example", body: c.body}); w.Code != 403 || errCode(r.json(w)) != "bad_origin" {
			t.Errorf("%s %s from another site: %d", c.method, c.path, w.Code)
		}
	}
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	for _, c := range changes {
		if w := r.do(call{method: c.method, path: c.path, cookie: cookie, origin: web, body: c.body}); w.Code != 403 || errCode(r.json(w)) != "step_up" {
			t.Errorf("%s %s with a stale second factor: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
	// Reading never needs the second factor.
	for _, p := range reads {
		if w := r.do(call{method: "GET", path: p, cookie: cookie}); w.Code != 200 {
			t.Errorf("GET %s with a stale second factor: %d", p, w.Code)
		}
	}
	if len(r.content.Events()) != 0 {
		t.Errorf("%d events from refused calls", len(r.content.Events()))
	}
}
