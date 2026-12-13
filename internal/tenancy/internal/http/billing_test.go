package http_test

import (
	"encoding/json"
	"errors"
	nethttp "net/http"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func TestEveryBillingRouteNeedsASessionAndEveryChangeTheConsolesOrigin(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := ids.New().String()
	reads := []string{
		"/v1/platform/plans", "/v1/platform/clinics/" + id + "/billing", "/v1/platform/invoices", "/v1/platform/invoices/next-number", "/v1/platform/invoices/" + id,
	}
	changes := []call{
		{method: "PUT", path: "/v1/platform/plans/" + id, body: "{}"},
		{method: "PUT", path: "/v1/platform/clinics/" + id + "/billing-day", body: "{}"},
		{method: "PUT", path: "/v1/platform/clinics/" + id + "/subscription/" + id, body: "{}"},
		{method: "POST", path: "/v1/platform/invoices/generate", body: "{}"},
		{method: "POST", path: "/v1/platform/invoices/issue", body: "{}"},
		{method: "PUT", path: "/v1/platform/invoices/" + id + "/lines", body: "{}"},
		{method: "POST", path: "/v1/platform/invoices/" + id + "/void"},
		{method: "POST", path: "/v1/platform/invoices/" + id + "/payments", body: "{}"},
		{method: "POST", path: "/v1/platform/invoices/" + id + "/credit-note", body: "{}"},
	}
	for _, path := range reads {
		if w := r.do(call{method: "GET", path: path}); w.Code != nethttp.StatusUnauthorized || errCode(r.json(w)) != "sign_in" {
			t.Errorf("GET %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, c := range changes {
		c.origin = web
		if w := r.do(c); w.Code != nethttp.StatusUnauthorized || errCode(r.json(w)) != "sign_in" {
			t.Errorf("%s %s without a session: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
		c.cookie, c.origin = cookie, "https://evil.example"
		if w := r.do(c); w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "bad_origin" {
			t.Errorf("%s %s from another site: %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}
}

func TestAPlanIsMadeChangedAndListedAndTheFormSaysWhatIsWrong(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	put := func(id string, body map[string]any) (int, map[string]any) {
		w := r.do(call{method: "PUT", path: "/v1/platform/plans/" + id, cookie: cookie, origin: web, body: body})
		return w.Code, r.json(w)
	}
	id := ids.New().String()
	code, got := put(id, map[string]any{"name": "Platform fee", "kind": "PLATFORM", "period": "MONTHLY", "price_minor": 5_000_00, "active": true})
	if code != 200 || got["id"] != id || got["price_minor"] != float64(5_000_00) || got["active"] != true {
		t.Fatalf("make: %d %v", code, got)
	}
	if code, got = put(id, map[string]any{"name": "Platform fee", "kind": "PLATFORM", "period": "MONTHLY", "price_minor": 6_000_00, "active": false}); code != 200 || got["price_minor"] != float64(6_000_00) {
		t.Fatalf("change: %d %v", code, got)
	}
	w := r.do(call{method: "GET", path: "/v1/platform/plans", cookie: cookie})
	list := r.json(w)["plans"].([]any)
	if w.Code != 200 || len(list) != 1 || list[0].(map[string]any)["active"] != false || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}

	// A wrong form names its fields and nothing it was given.
	code, got = put(id, map[string]any{"name": "Platform fee", "kind": "SETUP", "period": "ONCE"})
	if code != 422 || errCode(got) != "invalid" || !strings.Contains(jsonOf(got), `"kind"`) {
		t.Errorf("changing the kind: %d %v", code, got)
	}
	code, got = put(ids.New().String(), map[string]any{"name": "", "kind": "SECRET-TOKEN-XYZ", "period": "", "price_minor": -1})
	if code != 422 || errCode(got) != "invalid" || strings.Contains(jsonOf(got), "SECRET-TOKEN-XYZ") {
		t.Errorf("a bad plan: %d %v", code, got)
	}
	for _, f := range []string{"name", "kind", "price_minor"} {
		if !strings.Contains(jsonOf(got), `"`+f+`"`) {
			t.Errorf("the field %s is not named: %v", f, got)
		}
	}
	// A field it does not know is an error, not silence; a path that is not an id is not found.
	if w := r.do(call{method: "PUT", path: "/v1/platform/plans/" + id, cookie: cookie, origin: web, body: `{"name":"x","price":1}`}); w.Code != 400 {
		t.Errorf("an unknown field: %d", w.Code)
	}
	if w := r.do(call{method: "PUT", path: "/v1/platform/plans/not-an-id", cookie: cookie, origin: web, body: map[string]any{}}); w.Code != 404 {
		t.Errorf("a path that is not an id: %d", w.Code)
	}
}

func jsonOf(m map[string]any) string {
	raw, _ := json.Marshal(m)
	return string(raw)
}

func TestFromAPlanToAPaidInvoiceOverHTTP(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	do := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		w := r.do(call{method: method, path: path, cookie: cookie, origin: web, body: body})
		var m map[string]any
		if w.Body.Len() > 0 {
			m = r.json(w)
		}
		return w.Code, m
	}
	clinic := r.makeClinic(cookie, "mercy", "REAL")
	fee, sms := ids.New().String(), ids.New().String()
	do("PUT", "/v1/platform/plans/"+fee, map[string]any{"name": "Platform fee", "kind": "PLATFORM", "period": "MONTHLY", "price_minor": 5_000_00, "active": true})
	do("PUT", "/v1/platform/plans/"+sms, map[string]any{"name": "SMS 1000", "kind": "SMS", "period": "MONTHLY", "price_minor": 1_500_00, "sms_credits": 1000, "active": true})

	// A day that is not a billing day, and an item with a bad date, are told apart.
	if code, got := do("PUT", "/v1/platform/clinics/"+clinic+"/billing-day", map[string]any{"billing_day": 31}); code != 422 || !strings.Contains(jsonOf(got), "billing_day") {
		t.Errorf("billing day 31: %d %v", code, got)
	}
	if code, got := do("PUT", "/v1/platform/clinics/"+clinic+"/subscription/"+ids.New().String(), map[string]any{"plan_id": fee, "starts_on": "soon"}); code != 422 || !strings.Contains(jsonOf(got), "starts_on") {
		t.Errorf("a bad date: %d %v", code, got)
	}
	if code, _ := do("PUT", "/v1/platform/clinics/"+clinic+"/subscription/"+ids.New().String(), map[string]any{"plan_id": "garbage", "starts_on": "2026-12-01"}); code != 422 {
		t.Errorf("a plan id that is not an id: %d", code)
	}
	if code, _ := do("PUT", "/v1/platform/clinics/"+ids.New().String()+"/billing-day", map[string]any{"billing_day": 5}); code != 404 {
		t.Errorf("an unknown clinic: %d", code)
	}
	if code, _ := do("PUT", "/v1/platform/clinics/"+clinic+"/billing-day", map[string]any{"billing_day": 11}); code != 200 {
		t.Fatalf("billing day: %d", code)
	}
	for _, p := range []string{fee, sms} {
		if code, got := do("PUT", "/v1/platform/clinics/"+clinic+"/subscription/"+ids.New().String(), map[string]any{"plan_id": p, "starts_on": "2026-11-01"}); code != 200 || got["plan_id"] != p {
			t.Fatalf("subscribe: %d %v", code, got)
		}
	}
	w := r.do(call{method: "GET", path: "/v1/platform/clinics/" + clinic + "/billing", cookie: cookie})
	cb := r.json(w)
	if w.Code != 200 || cb["billing_day"] != float64(11) || len(cb["items"].([]any)) != 2 || cb["owing_minor"] != float64(0) || cb["slug"] != "mercy" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("billing: %d %v", w.Code, cb)
	}

	// The batch drafts the invoice, once.
	if code, got := do("POST", "/v1/platform/invoices/generate", map[string]any{"on": "not a date"}); code != 422 {
		t.Errorf("a bad day: %d %v", code, got)
	}
	code, got := do("POST", "/v1/platform/invoices/generate", map[string]any{})
	drafted := got["drafted"].([]any)
	if code != 200 || len(drafted) != 1 || got["on"] != "2026-12-11" {
		t.Fatalf("generate: %d %v", code, got)
	}
	if code, got := do("POST", "/v1/platform/invoices/generate", map[string]any{}); code != 200 || len(got["drafted"].([]any)) != 0 {
		t.Errorf("generate again: %d %v", code, got)
	}
	inv := drafted[0].(string)
	w = r.do(call{method: "GET", path: "/v1/platform/invoices/" + inv, cookie: cookie})
	d := r.json(w)
	if w.Code != 200 || d["status"] != "DRAFT" || d["number"] != "" || d["total_minor"] != float64(6_500_00) || len(d["lines"].([]any)) != 2 || d["slug"] != "mercy" ||
		d["period_start"] != "2026-12-11" || d["period_end"] != "2027-01-11" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the draft: %d %v", w.Code, d)
	}

	// Edit it: the SMS plan is waived and a goodwill line is added.
	badLines := map[string]any{"lines": []map[string]any{{"kind": "FREE", "description": "", "quantity": 0, "unit_minor": -1}}}
	if code, got := do("PUT", "/v1/platform/invoices/"+inv+"/lines", badLines); code != 422 || !strings.Contains(jsonOf(got), "lines.0.kind") {
		t.Errorf("bad lines: %d %v", code, got)
	}
	lines := map[string]any{"lines": []map[string]any{
		{"kind": "PLATFORM", "description": "Platform fee", "quantity": 1, "unit_minor": 5_000_00},
		{"kind": "ADJUSTMENT", "description": "Goodwill", "quantity": 1, "unit_minor": 0},
	}}
	if code, got := do("PUT", "/v1/platform/invoices/"+inv+"/lines", lines); code != 200 || got["total_minor"] != float64(5_000_00) {
		t.Fatalf("edit: %d %v", code, got)
	}

	// Issue: the number the page showed, or nothing.
	w = r.do(call{method: "GET", path: "/v1/platform/invoices/next-number", cookie: cookie})
	next := r.json(w)["next_number"].(string)
	if w.Code != 200 || next != "AP-INV-2026-000001" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("next number: %d %s", w.Code, w.Body.String())
	}
	if code, got := do("POST", "/v1/platform/invoices/issue", map[string]any{"ids": []string{inv}, "expected_first": "AP-INV-2026-000009"}); code != 409 || errCode(got) != "stale" {
		t.Errorf("a stale number: %d %v", code, got)
	}
	if code, got := do("POST", "/v1/platform/invoices/issue", map[string]any{"ids": []string{}, "expected_first": next}); code != 422 || errCode(got) != "invalid" {
		t.Errorf("an empty batch: %d %v", code, got)
	}
	if code, _ := do("POST", "/v1/platform/invoices/issue", map[string]any{"ids": []string{"garbage"}, "expected_first": next}); code != 422 {
		t.Errorf("an id that is not an id: %d", code)
	}
	code, got = do("POST", "/v1/platform/invoices/issue", map[string]any{"ids": []string{inv}, "expected_first": next})
	issued := got["issued"].([]any)
	if code != 200 || len(issued) != 1 || issued[0].(map[string]any)["number"] != next || issued[0].(map[string]any)["id"] != inv {
		t.Fatalf("issue: %d %v", code, got)
	}
	if code, got := do("POST", "/v1/platform/invoices/issue", map[string]any{"ids": []string{inv}}); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("issuing twice: %d %v", code, got)
	}
	if code, got := do("PUT", "/v1/platform/invoices/"+inv+"/lines", lines); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("editing an issued invoice: %d %v", code, got)
	}
	if code, _ := do("POST", "/v1/platform/invoices/"+inv+"/void", nil); code != 409 {
		t.Errorf("voiding an issued invoice: %d", code)
	}

	// Payments: a part, a repeat, too much, and the rest.
	pay := func(amount int, method, ref string) (int, map[string]any) {
		return do("POST", "/v1/platform/invoices/"+inv+"/payments", map[string]any{"amount_minor": amount, "method": method, "reference": ref, "received_on": "2026-12-11"})
	}
	if code, got := pay(2_000_00, "MPESA", "SLK3J7H2QX"); code != 201 || got["invoice"].(map[string]any)["balance_minor"] != float64(3_000_00) || got["clinic_status_changed"] != false {
		t.Fatalf("a part payment: %d %v", code, got)
	}
	if code, got := pay(100, "MPESA", "SLK3J7H2QX"); code != 409 || errCode(got) != "duplicate_reference" {
		t.Errorf("the same reference: %d %v", code, got)
	}
	if code, got := pay(3_000_01, "BANK", "RTGS-001"); code != 422 || errCode(got) != "over_balance" {
		t.Errorf("too much: %d %v", code, got)
	}
	if code, got := pay(100, "CASH", "x"); code != 422 || errCode(got) != "invalid" || strings.Contains(jsonOf(got), "CASH") {
		t.Errorf("a bad payment: %d %v", code, got)
	}
	if code, got := pay(3_000_00, "BANK", "RTGS-001"); code != 201 || got["invoice"].(map[string]any)["status"] != "PAID" {
		t.Fatalf("the rest: %d %v", code, got)
	}
	if code, got := pay(1, "BANK", "RTGS-002"); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("paying a paid invoice: %d %v", code, got)
	}
	w = r.do(call{method: "GET", path: "/v1/platform/invoices/" + inv, cookie: cookie})
	d = r.json(w)
	if len(d["payments"].([]any)) != 2 || d["paid_minor"] != float64(5_000_00) || d["balance_minor"] != float64(0) || d["status"] != "PAID" {
		t.Errorf("after paying: %v", d)
	}

	// A credit note for a payment made by mistake: the invoice stays paid, and the note has a number.
	if code, got := do("POST", "/v1/platform/invoices/"+inv+"/credit-note", map[string]any{"amount_minor": 5_000_01, "reason": "x"}); code != 422 || errCode(got) != "credit_too_large" {
		t.Errorf("too large: %d %v", code, got)
	}
	if code, got := do("POST", "/v1/platform/invoices/"+inv+"/credit-note", map[string]any{"amount_minor": 100, "reason": ""}); code != 422 || errCode(got) != "invalid" {
		t.Errorf("no reason: %d %v", code, got)
	}
	if code, got := do("POST", "/v1/platform/invoices/"+inv+"/credit-note", map[string]any{"amount_minor": 1_000_00, "reason": "paid twice by mistake"}); code != 201 || got["credit_number"] != "AP-CN-2026-000001" {
		t.Errorf("credit note: %d %v", code, got)
	}

	// The list and its filters.
	w = r.do(call{method: "GET", path: "/v1/platform/invoices?status=PAID&clinic=" + clinic, cookie: cookie})
	list := r.json(w)["invoices"].([]any)
	if w.Code != 200 || len(list) != 1 || list[0].(map[string]any)["number"] != next || list[0].(map[string]any)["slug"] != "mercy" {
		t.Errorf("list: %d %s", w.Code, w.Body.String())
	}
	for _, q := range []string{"status=OPEN", "clinic=garbage", "limit=abc", "limit=0"} {
		if w := r.do(call{method: "GET", path: "/v1/platform/invoices?" + q, cookie: cookie}); w.Code != 422 {
			t.Errorf("?%s: %d", q, w.Code)
		}
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/invoices?overdue=1&limit=5", cookie: cookie}); w.Code != 200 || len(r.json(w)["invoices"].([]any)) != 0 {
		t.Errorf("overdue: %d %s", w.Code, w.Body.String())
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/invoices/" + ids.New().String(), cookie: cookie}); w.Code != 404 {
		t.Errorf("an unknown invoice: %d", w.Code)
	}
	if w := r.do(call{method: "GET", path: "/v1/platform/invoices/nope", cookie: cookie}); w.Code != 404 {
		t.Errorf("an id that is not an id: %d", w.Code)
	}
}

func TestADraftThatIsThrownAwayIsGoneFromTheBatchUntilTheNextRun(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	clinic := r.makeClinic(cookie, "voiding", "REAL")
	plan := ids.New().String()
	r.do(call{method: "PUT", path: "/v1/platform/plans/" + plan, cookie: cookie, origin: web, body: map[string]any{"name": "Fee", "kind": "PLATFORM", "period": "MONTHLY", "price_minor": 100, "active": true}})
	r.do(call{method: "PUT", path: "/v1/platform/clinics/" + clinic + "/subscription/" + ids.New().String(), cookie: cookie, origin: web, body: map[string]any{"plan_id": plan, "starts_on": "2026-11-01"}})
	gen := func() []any {
		return r.json(r.do(call{method: "POST", path: "/v1/platform/invoices/generate", cookie: cookie, origin: web, body: map[string]any{}}))["drafted"].([]any)
	}
	first := gen()
	if len(first) != 1 || len(gen()) != 0 {
		t.Fatalf("the batch: %v", first)
	}
	if w := r.do(call{method: "POST", path: "/v1/platform/invoices/" + first[0].(string) + "/void", cookie: cookie, origin: web}); w.Code != 200 || r.json(w)["status"] != "VOID" {
		t.Fatalf("void: %d %s", w.Code, w.Body.String())
	}
	if w := r.do(call{method: "POST", path: "/v1/platform/invoices/" + first[0].(string) + "/void", cookie: cookie, origin: web}); w.Code != 409 {
		t.Errorf("voiding twice: %d", w.Code)
	}
	if again := gen(); len(again) != 1 || again[0] == first[0] {
		t.Errorf("after the void: %v", again)
	}
	if w := r.do(call{method: "POST", path: "/v1/platform/invoices/" + ids.New().String() + "/void", cookie: cookie, origin: web}); w.Code != 404 {
		t.Errorf("voiding nothing: %d", w.Code)
	}
}

func TestIssuingPayingAndCreditingNeedTheSecondFactorAgainAndPlansDoNot(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	id := ids.New().String()
	for name, c := range map[string]call{
		"issue":       {method: "POST", path: "/v1/platform/invoices/issue", body: map[string]any{"ids": []string{id}}},
		"payment":     {method: "POST", path: "/v1/platform/invoices/" + id + "/payments", body: map[string]any{"amount_minor": 1, "method": "BANK", "reference": "ABC123", "received_on": "2026-12-11"}},
		"credit note": {method: "POST", path: "/v1/platform/invoices/" + id + "/credit-note", body: map[string]any{"amount_minor": 1, "reason": "x"}},
	} {
		c.cookie, c.origin = cookie, web
		if w := r.do(c); w.Code != nethttp.StatusForbidden || errCode(r.json(w)) != "step_up" {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// The rest are the operator's everyday work and do not ask again.
	if w := r.do(call{method: "PUT", path: "/v1/platform/plans/" + id, cookie: cookie, origin: web, body: map[string]any{"name": "Setup", "kind": "SETUP", "period": "ONCE", "price_minor": 100, "active": true}}); w.Code != 200 {
		t.Errorf("a plan: %d %s", w.Code, w.Body.String())
	}
}

func TestABillingFailureSaysNothingAboutItself(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	r.store.Break("Plans", errors.New("connection to 10.0.0.5 refused: password=hunter2"))
	w := r.do(call{method: "GET", path: "/v1/platform/plans", cookie: cookie})
	if w.Code != 500 || errCode(r.json(w)) != "internal" || strings.Contains(w.Body.String(), "hunter2") || strings.Contains(w.Body.String(), "10.0.0.5") {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(r.logs.String(), "internal") && !strings.Contains(r.logs.String(), "console request failed") {
		t.Error("the failure was not logged")
	}
}

func TestSuspendingAndReinstatingOverHTTP(t *testing.T) {
	r := newRig(t)
	cookie := r.signIn()
	id := r.makeClinic(cookie, "paused", "REAL")
	r.store.SetStatus(ids.MustParse(id), domain.Active, "")
	do := func(path string, body any) (int, map[string]any) {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + path, cookie: cookie, origin: web, body: body})
		return w.Code, r.json(w)
	}

	if code, got := do("/suspend", map[string]any{"reason": "NONPAYMENT", "note": ""}); code != 422 || errCode(got) != "invalid" || !strings.Contains(jsonOf(got), `"reason"`) || !strings.Contains(jsonOf(got), `"note"`) {
		t.Errorf("a wrong form: %d %v", code, got)
	}
	if code, got := do("/suspend", map[string]any{"reason": "CAUSE", "note": "a patient complained", "unknown": 1}); code != 400 {
		t.Errorf("an unknown field: %d %v", code, got)
	}
	code, got := do("/suspend", map[string]any{"reason": "CAUSE", "note": "a patient complained"})
	if code != 200 || got["status"] != "SUSPENDED" || got["mode"] != "READ_ONLY" || got["reason"] != "CAUSE" || got["from"] != "ACTIVE" {
		t.Fatalf("suspend: %d %v", code, got)
	}
	if code, got := do("/suspend", map[string]any{"reason": "CAUSE", "note": "again"}); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("suspending twice: %d %v", code, got)
	}
	code, got = do("/reinstate", map[string]any{"note": "cleared by review"})
	if code != 200 || got["status"] != "ACTIVE" || got["mode"] != "NORMAL" {
		t.Fatalf("reinstate: %d %v", code, got)
	}
	if code, got := do("/reinstate", map[string]any{"note": "again"}); code != 409 || errCode(got) != "wrong_state" {
		t.Errorf("reinstating twice: %d %v", code, got)
	}
	other := ids.New().String()
	for _, p := range []string{"suspend", "reinstate"} {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + other + "/" + p, cookie: cookie, origin: web, body: map[string]any{"reason": "CAUSE", "note": "x"}})
		if w.Code != 404 {
			t.Errorf("%s of an unknown clinic: %d", p, w.Code)
		}
		w = r.do(call{method: "POST", path: "/v1/platform/clinics/nope/" + p, cookie: cookie, origin: web, body: map[string]any{}})
		if w.Code != 404 {
			t.Errorf("%s of an id that is not an id: %d", p, w.Code)
		}
		// Anyone without a session, a page from another site, and a stale second factor.
		path := "/v1/platform/clinics/" + id + "/" + p
		if w := r.do(call{method: "POST", path: path, origin: web, body: "{}"}); w.Code != 401 {
			t.Errorf("%s without a session: %d", p, w.Code)
		}
		if w := r.do(call{method: "POST", path: path, cookie: cookie, origin: "https://evil.example", body: "{}"}); w.Code != 403 || errCode(r.json(w)) != "bad_origin" {
			t.Errorf("%s from another site: %d", p, w.Code)
		}
	}
	r.clock.Advance(domain.StepUpWindow + time.Minute)
	for _, p := range []string{"suspend", "reinstate"} {
		w := r.do(call{method: "POST", path: "/v1/platform/clinics/" + id + "/" + p, cookie: cookie, origin: web, body: map[string]any{"reason": "CAUSE", "note": "x"}})
		if w.Code != 403 || errCode(r.json(w)) != "step_up" {
			t.Errorf("%s with a stale second factor: %d %s", p, w.Code, w.Body.String())
		}
	}
}
