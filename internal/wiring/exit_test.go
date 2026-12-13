package wiring_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

// holder is a module that keeps a clinic's records and takes part in the way out, as the real modules will.
type holder struct {
	name       string
	mu         sync.Mutex
	data       map[ids.ID]string
	fail       error
	failExport error
	got        []tenancy.ErasureProof
}

func (h *holder) put(c ids.ID, v string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.data == nil {
		h.data = map[ids.ID]string{}
	}
	h.data[c] = v
}

func (h *holder) has(c ids.ID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.data[c] != ""
}

func (h *holder) ExportClinic(ctx context.Context, c ids.ID, w tenancy.BundleWriter) error {
	h.mu.Lock()
	v, fail := h.data[c], h.failExport
	h.mu.Unlock()
	if fail != nil {
		return fail
	}
	return w.WritePart(ctx, h.name+".ndjson", strings.NewReader(v))
}

func (h *holder) EraseClinic(_ context.Context, c ids.ID, p tenancy.ErasureProof) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fail != nil {
		return h.fail
	}
	h.got = append(h.got, p)
	delete(h.data, c)
	return nil
}

func (h *holder) participant() tenancy.Participant {
	return tenancy.Participant{Name: h.name, Exporter: h, Eraser: h}
}

type exitEnv struct {
	*consoleEnv
	clk     *clock.Fake
	vault   *memVault
	blobDir string
	intake  *holder
	notes   *holder
	cookie  string
	subject string
	op      ids.ID
}

func newExitEnv(t *testing.T, required ...string) *exitEnv {
	t.Helper()
	x := &exitEnv{clk: clock.NewFake(time.Date(2160, 5, 10, 9, 0, 0, 0, time.UTC)), vault: &memVault{},
		intake: &holder{name: "intake"}, notes: &holder{name: "records"}, blobDir: filepath.Join(t.TempDir(), "bundles")}
	store, err := tenancy.NewDirBundleStore(x.blobDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(required) == 0 {
		required = []string{"intake", "records"}
	}
	x.consoleEnv = newBillingEnvWith(t, x.clk, &tenancy.ExitDeps{Blobs: store, Participants: []tenancy.Participant{x.intake.participant(), x.notes.participant()}, Required: required}, x.vault)
	x.subject = newSubject()
	x.op = x.addOperator(x.subject)
	x.signInAgain()
	return x
}

func (x *exitEnv) signInAgain() {
	x.t.Helper()
	cookie, problem := x.signIn(x.subject, x.clk.Now(), true)
	if cookie == "" {
		x.t.Fatalf("sign-in refused: %q", problem)
	}
	x.cookie = cookie
}

// clinic creates a clinic over the console, makes it work, and gives both modules something of its.
func (x *exitEnv) clinic(kind string) ids.ID {
	x.t.Helper()
	id := ids.New()
	x.t.Cleanup(func() { (&tenancyEnv{t: x.t, owner: x.owner}).remove(id) })
	if w := x.do("POST", "/v1/platform/clinics", x.cookie, map[string]any{
		"id": id.String(), "slug": "exit-" + id.String()[24:], "kind": kind, "legal_name": "Mercy Medical Ltd", "display_name": "Mercy Clinic", "owner_email": "owner@exit.example",
	}); w.Code != http.StatusCreated {
		x.t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	(&tenancyEnv{t: x.t, owner: x.owner}).setStatus(id, "ACTIVE")
	x.intake.put(id, `{"patient":"Wanjiru Kamau"}`)
	x.notes.put(id, `{"note":"referred"}`)
	return id
}

func (x *exitEnv) post(id ids.ID, path string, body any) resp {
	x.t.Helper()
	return x.do("POST", "/v1/platform/clinics/"+id.String()+path, x.cookie, body)
}

func (x *exitEnv) actions() []string {
	var out []string
	for _, r := range x.platformTrail(x.op) {
		out = append(out, r.Action)
	}
	return out
}

func TestTheWholeWayOutOnTheRealDatabaseFromClosureToATombstone(t *testing.T) {
	x := newExitEnv(t)
	id := x.clinic("REAL")
	if !x.vault.has(id, 1) {
		t.Fatal("setup made no key")
	}
	owner := ids.New()
	record := func(context.Context, db.DBTX) error { return nil }

	// 1 The owner closes the clinic: it winds down and nothing is lost.
	if err := x.mod.Exit().RequestClosure(context.Background(), id, owner, record); err != nil {
		t.Fatal(err)
	}
	if st, why := x.status(id); st != "SUSPENDED" || why != "CLOSURE" {
		t.Fatalf("after closing: %s for %s", st, why)
	}

	// 2 The operator builds the export (a module fails first, and then it works).
	x.notes.failExport = errors.New("the records module is down")
	if w := x.post(id, "/exports", nil); w.Code != http.StatusAccepted || w.json(t)["status"] != "BUILDING" {
		t.Fatalf("export with a module down: %d %s", w.Code, w.Body.String())
	}
	x.notes.failExport = nil
	w := x.post(id, "/exports", nil)
	if w.Code != http.StatusCreated || w.json(t)["status"] != "READY" {
		t.Fatalf("export: %d %s", w.Code, w.Body.String())
	}
	bundle := ids.MustParse(w.json(t)["id"].(string))
	if n := x.count(`SELECT count(*) FROM tenancy.export_bundle WHERE clinic_id = $1`, id); n != 1 {
		t.Errorf("%d bundles", n)
	}
	// Nothing readable is on disk.
	files := 0
	_ = filepath.WalkDir(x.blobDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files++
			raw, _ := os.ReadFile(p)
			if bytes.Contains(raw, []byte("Wanjiru")) || bytes.Contains(raw, []byte("referred")) {
				t.Errorf("%s is not sealed", p)
			}
		}
		return nil
	})
	if files != 2 {
		t.Errorf("%d objects on disk", files)
	}

	// 3 The owner downloads it and confirms: the clinic is archived and the cooling-off begins.
	var zipped bytes.Buffer
	if err := x.mod.Exit().WriteBundle(context.Background(), id, bundle, &zipped); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipped.Bytes()), int64(zipped.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
		if f.Name == "intake/intake.ndjson" {
			rc, _ := f.Open()
			raw, _ := io.ReadAll(rc)
			rc.Close()
			if string(raw) != `{"patient":"Wanjiru Kamau"}` {
				t.Errorf("the download holds %q", raw)
			}
		}
	}
	if !slices.Equal(names, []string{"manifest.json", "intake/intake.ndjson", "records/records.ndjson"}) {
		t.Errorf("the download holds %v", names)
	}
	if _, err := x.mod.Exit().ConfirmExport(context.Background(), id, bundle, "Mercy", owner, record); !errors.Is(err, tenancy.ErrNameMismatch) {
		t.Errorf("a wrong name: %v", err)
	}
	er, err := x.mod.Exit().ConfirmExport(context.Background(), id, bundle, "mercy clinic", owner, record)
	if err != nil || er.Status != "COOLING_OFF" {
		t.Fatalf("confirm: %+v, %v", er, err)
	}
	if st, _ := x.status(id); st != "ARCHIVED" {
		t.Fatalf("after confirming: %s", st)
	}

	// 4 Inside the cooling-off nothing can be erased.
	if w := x.post(id, "/erase", map[string]any{"name": "Mercy Clinic"}); w.Code != http.StatusConflict || w.json(t)["error"].(map[string]any)["code"] != "not_ready_to_erase" {
		t.Errorf("inside the cooling-off: %d %s", w.Code, w.Body.String())
	}
	if !x.intake.has(id) || !x.vault.has(id, 1) {
		t.Fatal("a refused erasure touched the clinic")
	}

	// 5 After it, the operator types the name and the clinic is erased: key last, tombstone left.
	x.clk.Advance(14*24*time.Hour + time.Hour)
	x.signInAgain()
	x.notes.fail = errors.New("down")
	if w := x.post(id, "/erase", map[string]any{"name": "Mercy Clinic"}); w.Code != http.StatusBadGateway {
		t.Fatalf("a module down: %d %s", w.Code, w.Body.String())
	}
	if !x.vault.has(id, 1) || x.intake.has(id) {
		t.Errorf("half way: key %v, intake still holds %v", x.vault.has(id, 1), x.intake.has(id))
	}
	if st, _ := x.status(id); st != "ARCHIVED" {
		t.Errorf("half way the clinic is %s", st)
	}
	x.notes.fail = nil
	if w := x.post(id, "/erase", map[string]any{"name": "Mercy Clinic"}); w.Code != http.StatusOK || w.json(t)["status"] != "DELETED" {
		t.Fatalf("erase: %d %s", w.Code, w.Body.String())
	}
	if x.vault.has(id, 1) || x.intake.has(id) || x.notes.has(id) {
		t.Error("the key or a module's data survived")
	}
	left := 0
	_ = filepath.WalkDir(x.blobDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left++
		}
		return nil
	})
	if left != 0 {
		t.Errorf("%d objects survived", left)
	}
	var slug, legal, display, keys string
	var owner2, phone *string
	if err := x.owner.QueryRow(context.Background(), `
		SELECT slug, legal_name, display_name, owner_email, public_phone,
		       (SELECT string_agg(status, ',') FROM tenancy.clinic_key k WHERE k.clinic_id = c.clinic_id)
		  FROM tenancy.clinic c WHERE clinic_id = $1`, id).Scan(&slug, &legal, &display, &owner2, &phone, &keys); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(slug, "exit-") || legal != "" || display != "" || owner2 != nil || phone != nil || keys != "DESTROYED" {
		t.Errorf("tombstone: %q %q %q %v %v keys %q", slug, legal, display, owner2, phone, keys)
	}
	if n := x.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.erased' AND payload->>'slug' = $2`, id, slug); n != 1 {
		t.Errorf("%d clinic.erased events", n)
	}
	if n := x.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.archived'`, id); n != 1 {
		t.Errorf("%d clinic.archived events", n)
	}
	if n := x.count(`SELECT count(*) FROM tenancy.status_history WHERE clinic_id = $1 AND to_status = 'DELETED' AND reason = 'ERASED' AND actor = $2`, id, "platform:"+x.op.String()); n != 1 {
		t.Errorf("%d erased history rows", n)
	}
	for _, p := range append(slices.Clone(x.intake.got), x.notes.got...) {
		if p.Clinic != id || p.Bundle != bundle || p.By != "platform:"+x.op.String() || p.Kind != tenancy.EraseClinic {
			t.Errorf("proof %+v", p)
		}
	}

	// 6 Every operator step is on the platform trail with the clinic as its subject, in order.
	var got []string
	for _, a := range x.actions() {
		if strings.HasPrefix(a, "tenancy.clinic.export_prepared") || strings.HasPrefix(a, "tenancy.clinic.erasure") || a == "tenancy.clinic.erased" || a == "tenancy.key.destroyed" {
			got = append(got, a)
		}
	}
	// One entry for the export although it was pressed twice: the second press carried on the first bundle.
	want := []string{"tenancy.clinic.export_prepared", "tenancy.clinic.erasure_started", "tenancy.clinic.erased", "tenancy.key.destroyed"}
	if !slices.Equal(got, want) {
		t.Errorf("the trail %v, want %v", got, want)
	}
	for _, r := range x.platformTrail(x.op) {
		if strings.HasPrefix(r.Action, "tenancy.clinic.era") || r.Action == "tenancy.key.destroyed" || r.Action == "tenancy.clinic.export_prepared" {
			if r.SubjectKind != "clinic" || r.Subject == nil || *r.Subject != id || r.Category != "PLATFORM" && r.Category != "platform" || !r.Hash {
				t.Errorf("entry %+v", r)
			}
		}
	}
	// The status history, the audit and the tombstone remain: erasing twice is refused and nothing else moves.
	if w := x.post(id, "/erase", map[string]any{"name": "Mercy Clinic"}); w.Code != http.StatusConflict {
		t.Errorf("erasing a deleted clinic: %d %s", w.Code, w.Body.String())
	}
}

func TestAnEraseWithAModuleMissingIsRefusedBeforeAnythingIsTouched(t *testing.T) {
	// The server was started with a module the exit requires that has not registered (as production is today).
	x := newExitEnv(t, "intake", "records", "payments")
	id := x.clinic("REAL")
	(&tenancyEnv{t: t, owner: x.owner}).setStatus(id, "SUSPENDED")
	if w := x.post(id, "/exports", nil); w.Code != http.StatusConflict || w.json(t)["error"].(map[string]any)["code"] != "modules_missing" {
		t.Errorf("export with a module missing: %d %s", w.Code, w.Body.String())
	}
	if x.count(`SELECT count(*) FROM tenancy.export_bundle WHERE clinic_id = $1`, id) != 0 {
		t.Error("a refused export left a bundle")
	}
	w := x.do("GET", "/v1/platform/clinics/"+id.String()+"/exit", x.cookie, nil)
	if w.Code != http.StatusOK || w.json(t)["can_erase"] != false || !slices.Equal(toStrings(w.json(t)["missing_modules"]), []string{"payments"}) {
		t.Errorf("the overview: %d %s", w.Code, w.Body.String())
	}
	if !x.intake.has(id) || !x.vault.has(id, 1) {
		t.Error("something was touched")
	}
}

func toStrings(v any) []string {
	var out []string
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

func TestADemoIsResetOnTheRealDatabaseAndARealClinicIsNever(t *testing.T) {
	x := newExitEnv(t)
	demo, real := x.clinic("DEMO"), x.clinic("REAL")
	if w := x.post(real, "/reset", nil); w.Code != http.StatusConflict || w.json(t)["error"].(map[string]any)["code"] != "real_clinic" {
		t.Errorf("a real clinic: %d %s", w.Code, w.Body.String())
	}
	if !x.intake.has(real) || !x.notes.has(real) || len(x.intake.got) != 0 {
		t.Error("a refused reset touched the real clinic")
	}
	if w := x.post(demo, "/reset", nil); w.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", w.Code, w.Body.String())
	}
	if x.intake.has(demo) || x.notes.has(demo) || !x.vault.has(demo, 1) {
		t.Error("the demo was not emptied, or lost its key")
	}
	if st, _ := x.status(demo); st != "ACTIVE" {
		t.Errorf("the demo is %s", st)
	}
	if n := x.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.demo_reset'`, demo); n != 1 {
		t.Errorf("%d demo_reset events", n)
	}
	if n := x.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.demo_reset'`, real); n != 0 {
		t.Errorf("%d demo_reset events for the real clinic", n)
	}
	reset := 0
	for _, a := range x.actions() {
		if a == "tenancy.clinic.demo_reset" {
			reset++
		}
	}
	if reset != 1 {
		t.Errorf("%d demo_reset entries on the trail (the refused one must leave none)", reset)
	}
}

func TestTheClockArchivesAClinicSuspendedForNinetyDaysOnTheRealDatabase(t *testing.T) {
	x := newExitEnv(t)
	late, cause := x.clinic("REAL"), x.clinic("REAL")
	// The billing clock lifts a suspension for non-payment when nothing is overdue, so this clinic is one
	// the owner closed: the exit's clock treats it the same way as a clinic that did not pay.
	if _, err := x.owner.Exec(context.Background(), `UPDATE tenancy.clinic SET status = 'SUSPENDED', status_reason = 'CLOSURE', suspended_at = $2 WHERE clinic_id = $1`, late, x.clk.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Exec(context.Background(), `UPDATE tenancy.clinic SET status = 'SUSPENDED', status_reason = 'CAUSE', suspended_at = $2 WHERE clinic_id = $1`, cause, x.clk.Now()); err != nil {
		t.Fatal(err)
	}
	x.clk.Advance(89 * 24 * time.Hour)
	if rep, err := x.mod.BillingJobs().RunJobs(context.Background()); err != nil || rep.Archived != 0 {
		t.Fatalf("on day 89: %+v, %v", rep, err)
	}
	x.clk.Advance(24*time.Hour + time.Minute)
	rep, err := x.mod.BillingJobs().RunJobs(context.Background())
	if err != nil || rep.Archived < 1 {
		var st, why string
		var at time.Time
		_ = x.owner.QueryRow(context.Background(), `SELECT status::text, coalesce(status_reason, ''), coalesce(suspended_at, 'epoch') FROM tenancy.clinic WHERE clinic_id = $1`, late).Scan(&st, &why, &at)
		t.Fatalf("on day 90: %+v, %v (clinic %s %s since %s, clock %s)", rep, err, st, why, at, x.clk.Now())
	}
	if st, _ := x.status(late); st != "ARCHIVED" {
		t.Errorf("the clinic that did not pay is %s", st)
	}
	if st, why := x.status(cause); st != "SUSPENDED" || why != "CAUSE" {
		t.Errorf("the clinic suspended for cause is %s %s", st, why)
	}
	if n := x.count(`SELECT count(*) FROM tenancy.erasure WHERE clinic_id = $1 AND status = 'AWAITING_CONFIRMATION'`, late); n != 1 {
		t.Error("the archived clinic has no erasure waiting")
	}
	if n := x.count(`SELECT count(*) FROM tenancy.status_history WHERE clinic_id = $1 AND to_status = 'ARCHIVED' AND actor = 'system:billing-clock'`, late); n != 1 {
		t.Errorf("%d history rows by the clock", n)
	}
	// Nobody confirmed anything, so it cannot be erased, however long it waits.
	x.clk.Advance(400 * 24 * time.Hour)
	x.signInAgain()
	if w := x.post(late, "/erase", map[string]any{"name": "Mercy Clinic"}); w.Code != http.StatusConflict || w.json(t)["error"].(map[string]any)["code"] != "not_ready_to_erase" {
		t.Errorf("an unconfirmed erasure: %d %s", w.Code, w.Body.String())
	}
	// The operator can reopen it, and the erasure that waited is gone.
	if w := x.post(late, "/reopen", map[string]any{"note": "they paid by cheque"}); w.Code != http.StatusOK || w.json(t)["status"] != "ACTIVE" {
		t.Errorf("reopen: %d %s", w.Code, w.Body.String())
	}
	if n := x.count(`SELECT count(*) FROM tenancy.erasure WHERE clinic_id = $1`, late); n != 0 {
		t.Error("the erasure of a reopened clinic is kept")
	}
}

func TestTheClinicSideOfTheDatabaseHasOnlyTheOwnersPartOfTheExitsTables(t *testing.T) {
	x := newExitEnv(t)
	id := x.clinic("REAL")
	(&tenancyEnv{t: t, owner: x.owner}).setStatus(id, "SUSPENDED")
	if w := x.post(id, "/exports", nil); w.Code != http.StatusCreated {
		t.Fatalf("export: %d %s", w.Code, w.Body.String())
	}
	app := asRole(t, "app_role")
	ctx := context.Background()
	// The clinic's own role never deletes from them, never makes an erasure for a clinic it has no context for, and
	// changes only the columns the owner's steps use (not where the objects are, who asked, the erasure's own steps).
	for _, q := range []string{
		`INSERT INTO tenancy.erasure (clinic_id, status, created_at) VALUES (gen_random_uuid(), 'AWAITING_CONFIRMATION', now())`,
		`DELETE FROM tenancy.export_part`,
		`DELETE FROM tenancy.export_bundle`,
		`DELETE FROM tenancy.erasure`,
		`UPDATE tenancy.export_bundle SET prefix = 'elsewhere/'`,
		`UPDATE tenancy.export_bundle SET requested_by = 'owner:x'`,
		`UPDATE tenancy.export_part SET module = 'other'`,
		`UPDATE tenancy.erasure SET started_by = 'owner:x'`,
		`UPDATE tenancy.erasure SET steps_done = '{intake}'`,
		`UPDATE tenancy.erasure SET finished_at = now()`,
	} {
		if _, err := app.Exec(ctx, q); err == nil {
			t.Errorf("the clinic's role ran: %s", q)
		}
	}
	// Without a clinic it sees none of them and changes none, and the migration's own guards are what the owner's
	// steps pass through (tested where they are written: Tenancy's database tests).
	for _, table := range []string{"export_bundle", "export_part", "erasure"} {
		var n int
		if err := app.QueryRow(ctx, `SELECT count(*) FROM tenancy.`+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("the clinic's role counts %d rows of %s with no clinic set, %v", n, table, err)
		}
	}
	tag, err := app.Exec(ctx, `UPDATE tenancy.export_bundle SET last_error = 'x'`)
	if err != nil || tag.RowsAffected() != 0 {
		t.Errorf("an update with no clinic set touched %d rows, %v", tag.RowsAffected(), err)
	}
}
