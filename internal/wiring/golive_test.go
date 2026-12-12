package wiring_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// newGoLiveEnv builds the console process as cmd/console builds it: the real saga, the real audit chain,
// the real door into Identity for the owner's state, and the sign-in with a stand-in Keycloak. The API
// process (api) shares the database, the secrets store and the hasher key.
func newGoLiveEnv(t *testing.T, api *staffEnv) *consoleEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	pool := asRole(t, "console_role")
	trail, err := audit.New(audit.Deps{Pool: pool, Hasher: mustHasher(t, api.hasherKey)})
	if err != nil {
		t.Fatal(err)
	}
	e := &consoleEnv{t: t, owner: owner, kc: &stubKeycloak{}, now: time.Now}
	late := &wiring.LateProvisioner{}
	e.mod, err = wiring.Tenancy(wiring.TenancyDeps{
		Vault: api.vault,
		API:   &tenancy.APIDeps{Pool: pool, BaseURL: staffWeb},
		Console: &tenancy.ConsoleDeps{
			Pool: pool, Identity: wiring.IdentityProvisioner(late),
			SignIn:    &tenancy.SignInDeps{OIDC: wiring.ConsoleOIDC(consoleOIDCAdapter{e.kc}), Facts: wiring.ConsoleFacts(trail.Audit()), Hasher: mustHasher(t, api.hasherKey), WebBase: consoleWeb},
			Readiness: []tenancy.ReadinessSource{wiring.IdentityReadiness(late)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	prov, err := wiring.ConsoleProvisioner(wiring.ConsoleProvisionerDeps{
		Pool: pool, Hasher: mustHasher(t, api.hasherKey), Directory: &recordedDirectory{}, Mailer: nil, Tenancy: e.mod.Tenancy(), WebBase: staffWeb,
	})
	if err != nil {
		t.Fatal(err)
	}
	late.Set(prov)
	e.h = wiring.ConsoleHandler(nil, e.mod)
	return e
}

func mustHasher(t *testing.T, key []byte) *crypto.KeyedHasher {
	t.Helper()
	h, err := crypto.NewKeyedHasher(key)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// takeTheGate makes this test the only one that touches the platform's one real-data gate, and leaves
// the gate as nobody had touched it. Call it after the operator is added: the gate's history refers to
// the operator, and cleanups run last to first.
func takeTheGate(t *testing.T, e *consoleEnv) {
	t.Helper()
	testkit.Exclusive(t, e.owner, "tenancy.real_data_allowed")
	reset := func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			t.Errorf("reset the gate: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, q := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM tenancy.platform_setting_history WHERE key = 'real_data_allowed'`,
			`DELETE FROM tenancy.platform_setting WHERE key = 'real_data_allowed'`,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Errorf("reset the gate: %v", err)
				return
			}
		}
		_ = tx.Commit(ctx)
	}
	reset()
	t.Cleanup(reset)
}

func TestARealClinicGoesLiveThroughBothProcessesAndEveryStepIsOnThePlatformChain(t *testing.T) {
	api := newStaffEnv(t)
	e := newGoLiveEnv(t, api)
	subject := newSubject()
	op := e.addOperator(subject)
	takeTheGate(t, e)
	cookie, problem := e.signIn(subject, time.Now(), true)
	if cookie == "" {
		t.Fatalf("sign-in refused: %q", problem)
	}

	id := ids.New()
	slug := "golive-" + id.String()[24:]
	api.clinics = append(api.clinics, id)
	created := e.do("POST", "/v1/platform/clinics", cookie, map[string]any{
		"id": id.String(), "slug": slug, "kind": "REAL", "legal_name": "Mercy Medical Services Ltd",
		"display_name": "Mercy Clinic", "owner_email": "owner@mercy.example", "public_phone": "0722 000 000",
	})
	inv, _ := created.json(t)["owner_invitation"].(map[string]any)
	link, _ := inv["link"].(string)
	if created.Code != http.StatusCreated || link == "" {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	base := "/v1/platform/clinics/" + id.String()

	// Before the owner joins: the clinic cannot open, and the checklist says why, in Identity's words.
	list := e.do("GET", base+"/checklist", cookie, nil).json(t)
	if !strings.Contains(findCheck(t, list, "identity", "owner_joined"), `"status":"FAIL"`) || list["can_go_live"] != false {
		t.Fatalf("checklist before the owner joined: %v", list)
	}
	if w := e.do("POST", base+"/go-live", cookie, map[string]any{"slug": "not-the-slug"}); w.Code != 422 {
		t.Errorf("a wrong address: %d %s", w.Code, w.Body.String())
	}
	w := e.do("POST", base+"/go-live", cookie, map[string]any{"slug": slug})
	if w.Code != 409 || !strings.Contains(w.Body.String(), `"not_ready"`) || !strings.Contains(w.Body.String(), "owner_joined") || !strings.Contains(w.Body.String(), "processor_agreement") || !strings.Contains(w.Body.String(), `"gate"`) {
		t.Fatalf("go live too early: %d %s", w.Code, w.Body.String())
	}

	// The owner opens the link in the API process and signs in; the console then sees it.
	u, _ := url.Parse(link)
	api.clock.Set(time.Now().UTC().Add(time.Minute))
	if cb := api.browser().signIn(slug, u.Query().Get("token"), "e2e-golive-owner", "owner@mercy.example"); cb.Code != http.StatusFound {
		t.Fatalf("the owner signs in: %d", cb.Code)
	}
	list = e.do("GET", base+"/checklist", cookie, nil).json(t)
	if !strings.Contains(findCheck(t, list, "identity", "owner_joined"), `"status":"PASS"`) {
		t.Fatalf("the owner joined and the checklist does not say so: %v", list)
	}

	// The seven manual items and the gate.
	for _, key := range []string{"processor_agreement", "consent_text", "facility_registration", "controller_registration", "setup_invoice", "first_real_payment", "public_phone"} {
		if w := e.do("PUT", base+"/manual-checks/"+key, cookie, map[string]any{"done": true, "note": "checked by the operator", "evidence": "ref " + key}); w.Code != 200 {
			t.Fatalf("record %s: %d %s", key, w.Code, w.Body.String())
		}
	}
	// Other tests' real clinics still in setup are counted too, and they come and go while this runs, so
	// the phrase the page gave may be stale by the time it is typed: the operator reads the page again.
	so := map[string]any{"signer": "Wanjiru Kamau", "role": "Advocate", "reference": "Opinion letter", "signed_on": time.Now().UTC().Format("2006-01-02")}
	opened := false
	for try := 0; try < 30 && !opened; try++ {
		gate := e.do("GET", "/v1/platform/settings/real_data_allowed", cookie, nil).json(t)
		phrase, _ := gate["confirm_phrase"].(string)
		if !strings.HasPrefix(phrase, "open real data for ") {
			t.Fatalf("the gate: %v", gate)
		}
		w := e.do("PUT", "/v1/platform/settings/real_data_allowed", cookie, map[string]any{"value": "true", "confirm": phrase, "hosting_signoff": so, "consent_signoff": so})
		switch {
		case w.Code == 200:
			opened = true
		case w.Code == 422 && strings.Contains(w.Body.String(), `"confirmation"`), w.Code == 409:
			// the number changed: read the page again
		default:
			t.Fatalf("open the gate: %d %s", w.Code, w.Body.String())
		}
	}
	if !opened {
		t.Fatal("the gate would not open: the number of clinics waiting kept changing")
	}

	pre := httptest.NewRecorder()
	api.web.ServeHTTP(pre, httptest.NewRequest("GET", "/v1/public/clinics/"+slug+"/entry", nil))
	if !strings.Contains(pre.Body.String(), `"NOT_OPEN_YET"`) {
		t.Fatalf("before go-live the entry page says %s", pre.Body.String())
	}
	w = e.do("POST", base+"/go-live", cookie, map[string]any{"slug": slug})
	if w.Code != 200 || w.json(t)["status"] != "ACTIVE" {
		t.Fatalf("go live: %d %s", w.Code, w.Body.String())
	}
	if w := e.do("POST", base+"/go-live", cookie, map[string]any{"slug": slug}); w.Code != 409 {
		t.Errorf("a second press: %d %s", w.Code, w.Body.String())
	}

	// The public entry page now says the clinic is open, and the database says why and by whom.
	rec := httptest.NewRecorder()
	api.web.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/public/clinics/"+slug+"/entry", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"OPEN"`) {
		t.Errorf("entry page: %d %s", rec.Code, rec.Body.String())
	}
	var status, actor string
	var events int
	ctx := context.Background()
	if err := e.owner.QueryRow(ctx, `SELECT status::text FROM tenancy.clinic WHERE clinic_id = $1`, id).Scan(&status); err != nil || status != "ACTIVE" {
		t.Errorf("status %q, %v", status, err)
	}
	if err := e.owner.QueryRow(ctx, `SELECT actor FROM tenancy.status_history WHERE clinic_id = $1 AND to_status = 'ACTIVE'`, id).Scan(&actor); err != nil || actor != "platform:"+op.String() {
		t.Errorf("history actor %q, %v", actor, err)
	}
	if err := e.owner.QueryRow(ctx, `SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.activated'`, id).Scan(&events); err != nil || events != 1 {
		t.Errorf("%d clinic.activated events, %v", events, err)
	}

	// Every step is on the platform's own chain, in order, with the clinic as subject where there is one.
	var actions []string
	for _, r := range e.platformTrail(op) {
		if strings.HasPrefix(r.Action, "tenancy.clinic.manual_check") || strings.Contains(r.Action, "went_live") || strings.Contains(r.Action, "real_data") {
			actions = append(actions, r.Action)
			if r.Category != "PLATFORM" || r.ActorKind != "PLATFORM" && r.ActorKind != "platform" || !r.Hash {
				t.Errorf("%s: category %s, actor %s, hash %v", r.Action, r.Category, r.ActorKind, r.Hash)
			}
			if strings.Contains(r.Action, "real_data") && r.Subject != nil {
				t.Errorf("%s has a subject", r.Action)
			}
			if !strings.Contains(r.Action, "real_data") && (r.Subject == nil || *r.Subject != id) {
				t.Errorf("%s: subject %v, want the clinic", r.Action, r.Subject)
			}
		}
	}
	want := strings.Repeat("tenancy.clinic.manual_check_recorded,", 7) + "tenancy.platform.real_data_opened,tenancy.clinic.went_live"
	if got := strings.Join(actions, ","); got != want {
		t.Errorf("the platform chain:\n got %s\nwant %s", got, want)
	}
	// None of what the operator typed is in the entry.
	var leaked int
	_ = e.owner.QueryRow(ctx, `SELECT count(*) FROM audit.entry e WHERE actor_id = $1 AND (e::text LIKE '%checked by the operator%' OR e::text LIKE '%Opinion letter%')`, op).Scan(&leaked)
	if leaked != 0 {
		t.Errorf("%d entries carry what the operator typed", leaked)
	}
}

// findCheck returns the JSON of the check with this module and key, as a string, or fails.
func findCheck(t *testing.T, list map[string]any, module, key string) string {
	t.Helper()
	checks, _ := list["checks"].([]any)
	for _, c := range checks {
		m, _ := c.(map[string]any)
		if m["module"] == module && m["key"] == key {
			return `"status":"` + m["status"].(string) + `"`
		}
	}
	t.Fatalf("no check %s.%s in %v", module, key, list)
	return ""
}
