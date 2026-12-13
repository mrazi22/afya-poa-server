package wiring_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests are the clinic owner's way out over HTTP on the real database: the real sign-in, the real
// permission catalogue, the API's own database role, the real audit trail. Only Keycloak, the object store (a
// directory) and the modules that hold a clinic's records (two stand-ins) are not the real ones.

type ownerWorld struct {
	*staffEnv
	intake, notes *holder
	clinic        ids.ID
	slug          string
	owner, admin  *browser
	blobDir       string
}

func newOwnerWorld(t *testing.T) *ownerWorld {
	t.Helper()
	w := &ownerWorld{intake: &holder{name: "intake"}, notes: &holder{name: "records"}}
	w.blobDir = filepath.Join(t.TempDir(), "bundles")
	store, err := tenancy.NewDirBundleStore(w.blobDir)
	if err != nil {
		t.Fatal(err)
	}
	w.staffEnv = newStaffEnvWith(t, tenancy.ExitDeps{Blobs: store, Participants: []tenancy.Participant{w.intake.participant(), w.notes.participant()}, Required: []string{"intake", "records"}})
	w.clinic, w.slug = w.newClinic("owner@mercy.example")
	w.owner, w.admin = w.browser(), w.browser()
	w.owner.signIn(w.slug, tokenOf(w.mail.last()), "e2e-owner", "owner@mercy.example")
	if got := w.owner.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": "admin@mercy.example", "role": "admin"}); got.Code != 201 {
		t.Fatalf("invite an admin: %d %s", got.Code, got.Body)
	}
	w.admin.signIn(w.slug, tokenOf(w.mail.last()), "e2e-admin", "admin@mercy.example")
	w.setStatus(w.clinic, "ACTIVE")
	w.intake.put(w.clinic, `{"patient":"Wanjiru Kamau","phone":"+254700111222"}`)
	w.notes.put(w.clinic, `{"note":"chest pain, referred"}`)
	return w
}

func (w *ownerWorld) status() string {
	var s string
	if err := w.staffEnv.owner.QueryRow(context.Background(), `SELECT status::text FROM tenancy.clinic WHERE clinic_id = $1`, w.clinic).Scan(&s); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *ownerWorld) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.staffEnv.owner.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func TestTheOwnerLeavesOverHTTPOnTheRealDatabaseAndNobodyElseCanStartIt(t *testing.T) {
	w := newOwnerWorld(t)
	routes := []struct{ method, path string }{
		{"GET", "/v1/admin/clinic/exit"}, {"POST", "/v1/admin/clinic/closure-request"}, {"POST", "/v1/admin/clinic/exports"},
		{"GET", "/v1/admin/clinic/exports/" + ids.New().String()}, {"GET", "/v1/admin/clinic/exports/" + ids.New().String() + "/download"},
	}
	// Nobody signed in, and an admin (who runs the clinic but is not its owner): the routes are the owner's alone.
	for _, r := range routes {
		if got := w.browser().send(r.method, r.path, nil); got.Code != 401 || got.code() != "sign_in" {
			t.Errorf("%s %s with no session: %d %s", r.method, r.path, got.Code, got.Body)
		}
		if got := w.admin.send(r.method, r.path, nil); got.Code != 403 || got.code() != "forbidden" {
			t.Errorf("%s %s as an admin: %d %s", r.method, r.path, got.Code, got.Body)
		}
	}
	if w.status() != "ACTIVE" {
		t.Fatalf("a refused request changed the clinic: %s", w.status())
	}
	if n := len(w.trail(w.clinic)); n == 0 {
		t.Error("the admin's refusals were not recorded")
	}

	// Looking.
	v := w.owner.send("GET", "/v1/admin/clinic/exit", nil)
	if v.Code != 200 || v.json()["status"] != "ACTIVE" || v.json()["can_close"] != true || v.json()["export_available"] != true || len(v.json()["bundles"].([]any)) != 0 {
		t.Fatalf("view: %d %s", v.Code, v.Body)
	}

	// Closing.
	c := w.owner.send("POST", "/v1/admin/clinic/closure-request", nil)
	if c.Code != 200 || c.json()["status"] != "SUSPENDED" || c.json()["mode"] != "WIND_DOWN" || w.status() != "SUSPENDED" {
		t.Fatalf("close: %d %s", c.Code, c.Body)
	}
	if again := w.owner.send("POST", "/v1/admin/clinic/closure-request", nil); again.Code != 409 || again.code() != "wrong_state" {
		t.Errorf("closing twice: %d %s", again.Code, again.Body)
	}
	if n := w.count(`SELECT count(*) FROM tenancy.status_history WHERE clinic_id = $1 AND to_status = 'SUSPENDED' AND reason = 'CLOSURE' AND actor LIKE 'owner:%'`, w.clinic); n != 1 {
		t.Errorf("%d history rows for the closure", n)
	}
	if n := w.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.suspended'`, w.clinic); n != 1 {
		t.Errorf("%d clinic.suspended events", n)
	}

	// The export: a module fails, then it does not.
	w.notes.mu.Lock()
	w.notes.failExport = errors.New("10.0.0.5: password=hunter2")
	w.notes.mu.Unlock()
	b := w.owner.send("POST", "/v1/admin/clinic/exports", nil)
	if b.Code != 202 || b.json()["status"] != "BUILDING" || strings.Contains(b.Body.String(), "hunter2") {
		t.Fatalf("a failing module: %d %s", b.Code, b.Body)
	}
	w.notes.mu.Lock()
	w.notes.failExport = nil
	w.notes.mu.Unlock()
	b = w.owner.send("POST", "/v1/admin/clinic/exports", nil)
	if b.Code != 201 || b.json()["status"] != "READY" {
		t.Fatalf("the export: %d %s", b.Code, b.Body)
	}
	bundle := b.json()["id"].(string)
	if g := w.owner.send("GET", "/v1/admin/clinic/exports/"+bundle, nil); g.Code != 200 || g.json()["status"] != "READY" {
		t.Errorf("get the bundle: %d %s", g.Code, g.Body)
	}

	// The download opens every part with the clinic's key; nothing in the store is readable by itself.
	z := w.owner.send("GET", "/v1/admin/clinic/exports/"+bundle+"/download", nil)
	if z.Code != 200 || z.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("download: %d %v %s", z.Code, z.Header(), z.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(z.Body.Bytes()), int64(z.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	var names []string
	for _, f := range zr.File {
		rc, _ := f.Open()
		raw, _ := io.ReadAll(rc)
		rc.Close()
		all.Write(raw)
		names = append(names, f.Name)
	}
	if len(names) != 3 || !strings.Contains(all.String(), "Wanjiru Kamau") || !strings.Contains(all.String(), "chest pain") {
		t.Errorf("the zip holds %v", names)
	}

	// What changes something needs a second factor no older than fifteen minutes; looking does not.
	w.clock.Advance(16 * time.Minute)
	name := map[string]string{"name": "Mercy Clinic"}
	if got := w.owner.send("POST", "/v1/admin/clinic/exports/"+bundle+"/confirm", name); got.Code != 403 || got.code() != "step_up" {
		t.Errorf("confirming with an old second factor: %d %s", got.Code, got.Body)
	}
	if got := w.owner.send("GET", "/v1/admin/clinic/exports/"+bundle+"/download", nil); got.Code != 403 || got.code() != "step_up" {
		t.Errorf("downloading with an old second factor: %d %s", got.Code, got.Body)
	}
	if got := w.owner.send("GET", "/v1/admin/clinic/exit", nil); got.Code != 200 {
		t.Errorf("looking with an old second factor: %d %s", got.Code, got.Body)
	}
	if w.status() != "SUSPENDED" {
		t.Fatalf("a refused confirmation changed the clinic: %s", w.status())
	}
	w.owner.signIn("", "", "e2e-owner", "owner@mercy.example")

	// Confirming: the clinic's name, typed; then it is sealed and the 14 days begin.
	if got := w.owner.send("POST", "/v1/admin/clinic/exports/"+bundle+"/confirm", map[string]string{"name": "Mercy"}); got.Code != 422 || got.code() != "name_mismatch" {
		t.Errorf("a wrong name: %d %s", got.Code, got.Body)
	}
	if w.status() != "SUSPENDED" {
		t.Fatal("a wrong name archived the clinic")
	}
	cf := w.owner.send("POST", "/v1/admin/clinic/exports/"+bundle+"/confirm", name)
	if cf.Code != 200 || cf.json()["status"] != "COOLING_OFF" || w.status() != "ARCHIVED" {
		t.Fatalf("confirm: %d %s (clinic %s)", cf.Code, cf.Body, w.status())
	}
	until, err := time.Parse(time.RFC3339, cf.json()["cooling_until"].(string))
	// Tenancy keeps its own clock here (the fake one is Identity's): the 14 days are counted from now.
	if d := time.Until(until); err != nil || d < 14*24*time.Hour-time.Minute || d > 14*24*time.Hour+time.Minute {
		t.Errorf("the cooling-off ends %v, in %v", until, d)
	}

	// Sealed: the owner alone is let in, and still sees the way out and downloads again.
	if v := w.owner.send("GET", "/v1/admin/clinic/exit", nil); v.Code != 200 || v.json()["status"] != "ARCHIVED" || v.json()["mode"] != "SEALED" || v.json()["erasure"].(map[string]any)["status"] != "COOLING_OFF" {
		t.Errorf("the sealed view: %d %s", v.Code, v.Body)
	}
	if again := w.owner.send("GET", "/v1/admin/clinic/exports/"+bundle+"/download", nil); again.Code != 200 {
		t.Errorf("downloading again once sealed: %d %s", again.Code, again.Body)
	}
	if got := w.admin.send("GET", "/v1/admin/clinic/exit", nil); got.Code != 409 || got.code() != "choose_clinic" {
		t.Errorf("an admin at a sealed clinic: %d %s", got.Code, got.Body)
	}

	// The clinic's own chain of the audit trail holds the owner's three actions, as the owner, in order.
	var actions []string
	for _, r := range w.trail(w.clinic) {
		if strings.HasPrefix(r.Action, "tenancy.") {
			if r.Category != "ADMIN" || r.ActorKind != "STAFF" || r.SubjectKind == nil || *r.SubjectKind != "clinic" {
				t.Errorf("entry %+v", r)
			}
			actions = append(actions, r.Action)
		}
	}
	want := "tenancy.closure.requested,tenancy.export.created,tenancy.export.confirmed"
	if strings.Join(actions, ",") != want {
		t.Errorf("the owner's entries are %v, want %s", actions, want)
	}
	if n := w.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.archived'`, w.clinic); n != 1 {
		t.Errorf("%d clinic.archived events", n)
	}

	// Nothing in the sealed store is readable without the clinic's key.
	var onDisk strings.Builder
	_ = filepath.WalkDir(w.blobDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, _ := os.ReadFile(p)
			onDisk.Write(raw)
			onDisk.WriteString(p)
		}
		return nil
	})
	if onDisk.Len() == 0 {
		t.Error("the object store is empty")
	}
	for _, s := range []string{"Wanjiru", "chest pain", "+254700111222"} {
		if strings.Contains(onDisk.String(), s) {
			t.Errorf("the object store holds %q in the clear", s)
		}
	}
}

func TestAnotherClinicsOwnerNeverSeesOrTouchesThisClinicsExit(t *testing.T) {
	w := newOwnerWorld(t)
	w.owner.send("POST", "/v1/admin/clinic/closure-request", nil)
	b := w.owner.send("POST", "/v1/admin/clinic/exports", nil)
	if b.Code != 201 {
		t.Fatalf("export: %d %s", b.Code, b.Body)
	}
	bundle := b.json()["id"].(string)

	other, slug := w.newClinic("owner@other.example")
	w.setStatus(other, "ACTIVE")
	theirs := w.browser()
	theirs.signIn(slug, tokenOf(w.mail.last()), "e2e-other-owner", "owner@other.example")

	v := theirs.send("GET", "/v1/admin/clinic/exit", nil)
	if v.Code != 200 || v.json()["status"] != "ACTIVE" || len(v.json()["bundles"].([]any)) != 0 {
		t.Fatalf("their view: %d %s", v.Code, v.Body)
	}
	for _, r := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/v1/admin/clinic/exports/" + bundle, nil},
		{"GET", "/v1/admin/clinic/exports/" + bundle + "/download", nil},
		{"POST", "/v1/admin/clinic/exports/" + bundle + "/confirm", map[string]string{"name": "Mercy Clinic"}},
	} {
		if got := theirs.send(r.method, r.path, r.body); got.Code != 404 || got.code() != "not_found" {
			t.Errorf("%s %s: %d %s", r.method, r.path, got.Code, got.Body)
		}
	}
	if w.status() != "SUSPENDED" {
		t.Errorf("the first clinic is %s", w.status())
	}
	// Closing is their own clinic's, whoever asks: the other clinic goes, this one is unchanged.
	if got := theirs.send("POST", "/v1/admin/clinic/closure-request", nil); got.Code != 200 {
		t.Fatalf("their closure: %d %s", got.Code, got.Body)
	}
	var s string
	_ = w.staffEnv.owner.QueryRow(context.Background(), `SELECT status::text FROM tenancy.clinic WHERE clinic_id = $1`, other).Scan(&s)
	if s != "SUSPENDED" || w.status() != "SUSPENDED" || w.count(`SELECT count(*) FROM tenancy.status_history WHERE clinic_id = $1 AND actor LIKE 'owner:%'`, w.clinic) != 1 {
		t.Errorf("their clinic %s, this clinic %s", s, w.status())
	}
}

func TestOwnerRoutesWithNoIdentityBoundRefuseEverything(t *testing.T) {
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{5}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	trail, err := wiring.Audit(audit.Deps{Pool: asRole(t, "app_role"), Hasher: hasher})
	if err != nil {
		t.Fatal(err)
	}
	link := wiring.NewOwnerLink(trail.Audit()) // never bound
	m, err := wiring.Tenancy(wiring.TenancyDeps{Vault: &memVault{}, API: &tenancy.APIDeps{Pool: asRole(t, "app_role"), BaseURL: staffWeb, Owner: link.Deps(tenancy.ExitDeps{})}})
	if err != nil {
		t.Fatal(err)
	}
	h := wiring.APIHandler(nil, m)
	for _, r := range []struct{ method, path string }{{"GET", "/v1/admin/clinic/exit"}, {"POST", "/v1/admin/clinic/closure-request"}, {"POST", "/v1/admin/clinic/exports"}} {
		req := httptest.NewRequest(r.method, "https://api.afyapoa.example"+r.path, nil)
		req.Header.Set("Origin", staffWeb)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 503 {
			t.Errorf("%s %s: %d %s", r.method, r.path, rec.Code, rec.Body)
		}
	}
}

func TestTheOwnersRoutesNeedTheirGuardTheirAuthzAndTheirFacts(t *testing.T) {
	for name, o := range map[string]*tenancy.OwnerDeps{
		"no guard": {Authz: ownerAuthzStub{}, Facts: ownerFactsStub{}},
		"no authz": {Guard: func(h http.Handler) http.Handler { return h }, Facts: ownerFactsStub{}},
		"no facts": {Guard: func(h http.Handler) http.Handler { return h }, Authz: ownerAuthzStub{}},
	} {
		if _, err := wiring.Tenancy(wiring.TenancyDeps{Vault: &memVault{}, API: &tenancy.APIDeps{Pool: asRole(t, "app_role"), BaseURL: staffWeb, Owner: o}}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

type ownerAuthzStub struct{}

func (ownerAuthzStub) Authorize(context.Context, tenancy.OwnerAction) (tenancy.OwnerCaller, error) {
	return tenancy.OwnerCaller{}, tenancy.ErrNotOwner
}

type ownerFactsStub struct{}

func (ownerFactsStub) Record(context.Context, db.DBTX, tenancy.OwnerFact, ids.ID) error { return nil }
