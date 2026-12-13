package wiring_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

// resetContent empties the platform's own governance tables and the platform events: the register, the
// releases, the test countries and the settings other than the real-data gate. The sign-offs and the
// histories are append-only and refuse a delete, so the owner turns triggers off for one transaction.
func (e *consoleEnv) resetContent() {
	e.t.Helper()
	reset := func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			e.t.Errorf("reset: %v", err)
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, sql := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM tenancy.content_release`,
			`DELETE FROM tenancy.country_policy_history WHERE country LIKE 'X%'`,
			`DELETE FROM tenancy.country_policy WHERE country LIKE 'X%'`,
			`DELETE FROM tenancy.signoff`,
			`DELETE FROM tenancy.platform_setting_history WHERE key <> 'real_data_allowed'`,
			`DELETE FROM tenancy.platform_setting WHERE key <> 'real_data_allowed'`,
			`DELETE FROM tenancy.outbox WHERE clinic_id = '00000000-0000-0000-0000-000000000000'`,
		} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				e.t.Errorf("reset: %s: %v", sql, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			e.t.Errorf("reset: %v", err)
		}
	}
	reset()
	e.t.Cleanup(reset)
}

func TestContentIsSignedReleasedAndOpenedThroughTheConsoleAndModulesAskTenancy(t *testing.T) {
	clk := clock.NewFake(time.Date(2160, 5, 10, 9, 0, 0, 0, time.UTC))
	e := newBillingEnv(t, clk)
	testkit.Exclusive(t, e.owner, "tenancy.content")
	e.resetContent()
	subject := newSubject()
	op := e.addOperator(subject)
	cookie, problem := e.signIn(subject, clk.Now(), true)
	if cookie == "" {
		t.Fatalf("sign-in refused: %q", problem)
	}
	ctx := context.Background()
	asked := e.mod.Tenancy()
	form := []byte("base form v8: the questions, the red flags")
	hash := tenancy.HashOf(form)
	body := func(kind, ref, content, role string) map[string]any {
		return map[string]any{"kind": kind, "content_ref": ref, "content_hash": tenancy.HashOf([]byte(content)).String(),
			"signer": "Dr Wanjiru", "role": role, "signed_on": "2160-05-08", "evidence": "signed email of 8 May"}
	}

	// Before any sign-off every module is told no, and nothing is open.
	if err := asked.RequireSignoff(ctx, tenancy.SignoffBaseForm, hash[:]); err != tenancy.ErrNotSignedOff {
		t.Fatalf("before the sign-off: %v", err)
	}
	if got, err := asked.OpenCountries(ctx); err != nil || slices.Contains(got, "XA") {
		t.Fatalf("open countries before: %v %v", got, err)
	}
	if v, err := asked.Setting(ctx, "reviews_allowed"); err != nil || v != "false" {
		t.Fatalf("reviews before: %q %v", v, err)
	}
	if v, _ := asked.Setting(ctx, "invoice_due_days"); v != "7" {
		t.Fatalf("due days before: %q", v)
	}

	// Sign off the form, the country and the reviews clearance; release the form.
	post := func(path string, b map[string]any) (int, map[string]any) {
		w := e.do("POST", path, cookie, b)
		return w.Code, w.json(t)
	}
	put := func(path string, b map[string]any) (int, map[string]any) {
		w := e.do("PUT", path, cookie, b)
		return w.Code, w.json(t)
	}
	if w := e.do("POST", "/v1/platform/releases/BASE_FORM", cookie, map[string]any{"content_ref": "base_form v8", "content_hash": hash.String()}); w.Code != 422 {
		t.Fatalf("an unsigned release: %d %s", w.Code, w.Body.String())
	}
	code, signed := post("/v1/platform/signoffs", body("BASE_FORM", "base_form v8", string(form), "PHYSICIAN_ADVISER"))
	if code != 201 {
		t.Fatalf("sign-off: %d %v", code, signed)
	}
	if err := asked.RequireSignoff(ctx, tenancy.SignoffBaseForm, hash[:]); err != nil {
		t.Errorf("after the sign-off: %v", err)
	}
	changed := tenancy.HashOf(append(form, '!'))
	if err := asked.RequireSignoff(ctx, tenancy.SignoffBaseForm, changed[:]); err != tenancy.ErrNotSignedOff {
		t.Errorf("content changed after signing: %v", err)
	}
	if code, got := post("/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "base_form v8", "content_hash": changed.String()}); code != 422 {
		t.Errorf("a release of changed content: %d %v", code, got)
	}
	if code, got := post("/v1/platform/releases/BASE_FORM", map[string]any{"content_ref": "base_form v8", "content_hash": hash.String()}); code != 201 || got["signoff_id"] != signed["id"] {
		t.Fatalf("release: %d %v", code, got)
	}
	_, country := post("/v1/platform/signoffs", body("COUNTRY", "country:XA", "XA", "LAWYER"))
	if code, got := put("/v1/platform/countries/XA", map[string]any{"allowed": true, "signoff_id": country["id"]}); code != 200 || got["changed"] != true {
		t.Fatalf("country: %d %v", code, got)
	}
	_, clearance := post("/v1/platform/signoffs", body("REVIEWS_CLEARANCE", "reviews_allowed", "reviews", "LAWYER"))
	if code, got := put("/v1/platform/settings/reviews_allowed", map[string]any{"value": "true", "signoff_id": clearance["id"]}); code != 200 {
		t.Fatalf("reviews: %d %v", code, got)
	}
	if code, got := put("/v1/platform/settings/invoice_due_days", map[string]any{"value": "14"}); code != 200 {
		t.Fatalf("due days: %d %v", code, got)
	}

	// What the modules are told now.
	if got, _ := asked.OpenCountries(ctx); !slices.Contains(got, "XA") {
		t.Errorf("open countries: %v", got)
	}
	if v, _ := asked.Setting(ctx, "reviews_allowed"); v != "true" {
		t.Errorf("reviews: %q", v)
	}
	if v, _ := asked.Setting(ctx, "invoice_due_days"); v != "14" {
		t.Errorf("due days: %q", v)
	}
	if v, err := asked.Setting(ctx, "real_data_allowed"); err != nil || v != "false" {
		t.Errorf("the gate: %q %v", v, err)
	}
	if _, err := asked.Setting(ctx, "nothing"); err != tenancy.ErrUnknownSetting {
		t.Errorf("an unknown setting: %v", err)
	}
	// Closing a country and the reviews switch takes them back at once.
	if code, _ := put("/v1/platform/countries/XA", map[string]any{"allowed": false}); code != 200 {
		t.Errorf("closing: %d", code)
	}
	if got, _ := asked.OpenCountries(ctx); slices.Contains(got, "XA") {
		t.Errorf("a closed country is still open: %v", got)
	}

	// The platform events: no clinic, one of each kind per change.
	events := map[string]int{}
	rows, err := e.owner.Query(ctx, `SELECT type, count(*) FROM tenancy.outbox WHERE clinic_id = '00000000-0000-0000-0000-000000000000' GROUP BY type`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var typ string
		var n int
		if err := rows.Scan(&typ, &n); err != nil {
			t.Fatal(err)
		}
		events[typ] = n
	}
	rows.Close()
	if events["signoff.recorded"] != 3 || events["content.released"] != 1 || events["country.enabled"] != 1 || events["country.disabled"] != 1 || events["platform.setting_changed"] != 2 {
		t.Errorf("platform events: %v", events)
	}
	var payload string
	if err := e.owner.QueryRow(ctx, `SELECT payload::text FROM tenancy.outbox WHERE type = 'content.released' AND clinic_id = '00000000-0000-0000-0000-000000000000'`).Scan(&payload); err != nil ||
		!strings.Contains(payload, hash.String()) || !strings.Contains(payload, "BASE_FORM") {
		t.Errorf("the release event: %s %v", payload, err)
	}

	// The platform's own chain has every change, once, in order.
	var actions []string
	for _, r := range e.platformTrail(op) {
		actions = append(actions, r.Action)
	}
	want := "tenancy.console.login.succeeded,tenancy.signoff.recorded,tenancy.content.released,tenancy.signoff.recorded,tenancy.country.enabled," +
		"tenancy.signoff.recorded,tenancy.setting.changed,tenancy.setting.changed,tenancy.country.disabled"
	if strings.Join(actions, ",") != want {
		t.Errorf("the platform's trail:\n got %v\nwant %s", actions, want)
	}
	for _, r := range e.platformTrail(op) {
		if strings.HasPrefix(r.Action, "tenancy.signoff") && r.SubjectKind != "signoff" || r.Action == "tenancy.content.released" && r.SubjectKind != "release" {
			t.Errorf("%s has the subject %q", r.Action, r.SubjectKind)
		}
	}

	// The gates page.
	w := e.do("GET", "/v1/platform/gates", cookie, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"signed_not_released"`) {
		t.Errorf("gates: %d %s", w.Code, w.Body.String())
	}
}
