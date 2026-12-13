package wiring_test

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests are the tenancy module whole: the real module on the real migrated database, as the
// API's role and as the console's role, with stand-ins only for the secrets store and for Identity.

type memVault struct {
	mu   sync.Mutex
	keys map[string][]byte
}

func (v *memVault) name(c ids.ID, version int) string {
	return c.String() + "/" + string(rune('0'+version))
}

func (v *memVault) Create(_ context.Context, c ids.ID, version int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys == nil {
		v.keys = map[string][]byte{}
	}
	if _, ok := v.keys[v.name(c, version)]; ok {
		return nil
	}
	k := make([]byte, 32)
	_, _ = crand.Read(k)
	v.keys[v.name(c, version)] = k
	return nil
}

func (v *memVault) Get(_ context.Context, c ids.ID, version int) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[v.name(c, version)]; ok {
		return append([]byte(nil), k...), nil
	}
	return nil, tenancy.ErrKeyNotFound
}

func (v *memVault) has(c ids.ID, version int) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	_, ok := v.keys[v.name(c, version)]
	return ok
}

func (v *memVault) Destroy(_ context.Context, c ids.ID, version int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.keys, v.name(c, version))
	return nil
}

type recordingIdentity struct {
	mu       sync.Mutex
	asked    []tenancy.ProvisionRequest
	reissued []tenancy.ReissueRequest
}

func (r *recordingIdentity) ProvisionClinic(_ context.Context, q tenancy.ProvisionRequest) (tenancy.OwnerInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, q)
	return tenancy.OwnerInvitation{}, nil
}

func (r *recordingIdentity) ReissueOwnerInvitation(_ context.Context, q tenancy.ReissueRequest) (tenancy.OwnerInvitation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reissued = append(r.reissued, q)
	return tenancy.OwnerInvitation{Link: "https://afyapoa.example/c/" + q.Slug + "/staff/accept?token=fresh", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (r *recordingIdentity) OwnerState(context.Context, ids.ID) (tenancy.OwnerState, error) {
	return tenancy.OwnerState{}, nil
}

type tenancyEnv struct {
	t     *testing.T
	owner *pgxpool.Pool
	mod   *tenancy.Module
	ident *recordingIdentity
	web   http.Handler
}

func asRole(t *testing.T, role string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, err := c.Exec(ctx, `SET ROLE `+role); return err }
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func newTenancyEnv(t *testing.T) *tenancyEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	e := &tenancyEnv{t: t, owner: owner, ident: &recordingIdentity{}}
	var err error
	e.mod, err = wiring.Tenancy(wiring.TenancyDeps{
		Vault:   &memVault{},
		API:     &tenancy.APIDeps{Pool: asRole(t, "app_role"), BaseURL: "https://afyapoa.example"},
		Console: &tenancy.ConsoleDeps{Pool: asRole(t, "console_role"), Identity: e.ident},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.web = wiring.APIHandler(nil, e.mod)
	return e
}

func (e *tenancyEnv) operator() context.Context {
	return principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
}

func (e *tenancyEnv) create(name string) (tenancy.NewClinic, tenancy.Provisioning) {
	e.t.Helper()
	id := ids.New()
	in := tenancy.NewClinic{
		ID: id, Slug: name + "-" + id.String()[24:], Kind: tenancy.Real, LegalName: "Mercy Medical Services Ltd",
		DisplayName: "Mercy Clinic", OwnerEmail: "owner@mercy.example", PublicPhone: "0722 000 000",
	}
	e.t.Cleanup(func() { e.remove(id) })
	got, err := e.mod.Platform().CreateClinic(e.operator(), in)
	if err != nil {
		e.t.Fatal(err)
	}
	return in, got
}

func (e *tenancyEnv) remove(id ids.ID) {
	ctx := context.Background()
	tx, err := e.owner.Begin(ctx)
	if err != nil {
		e.t.Errorf("clean up: %v", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, _ = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	for _, table := range []string{"export_part", "export_bundle", "erasure", "invoice_milestone", "credit_note", "invoice_payment", "invoice_line", "invoice", "subscription_item", "billing_account", "manual_check_history", "manual_check", "status_history", "provision_step", "clinic_key", "outbox", "clinic"} {
		if _, err := tx.Exec(ctx, `DELETE FROM tenancy.`+table+` WHERE clinic_id = $1`, id); err != nil {
			e.t.Errorf("clean up %s: %v", table, err)
		}
	}
	_ = tx.Commit(ctx)
}

func (e *tenancyEnv) setStatus(id ids.ID, status string) {
	e.t.Helper()
	reason := "NULL"
	if status == "SUSPENDED" {
		reason = "'NONPAYMENT'"
	}
	if _, err := e.owner.Exec(context.Background(),
		`UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = `+reason+` WHERE clinic_id = $1`, id, status); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenancyEnv) entry(slug string) (int, string) {
	rec := httptest.NewRecorder()
	e.web.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/public/clinics/"+slug+"/entry", nil))
	return rec.Code, rec.Body.String()
}

func TestACreatedClinicIsSetUpAndItsEntryPageFollowsItsStatus(t *testing.T) {
	e := newTenancyEnv(t)
	in, got := e.create("mercy")
	if !got.Done || got.Failed != nil {
		t.Fatalf("setup did not finish: %+v", got)
	}
	if len(e.ident.asked) != 1 || e.ident.asked[0].Clinic != in.ID || e.ident.asked[0].OwnerEmail != "owner@mercy.example" {
		t.Errorf("Identity was asked %+v", e.ident.asked)
	}

	// Pressing Create again makes nothing new and asks nothing again.
	if again, err := e.mod.Platform().CreateClinic(e.operator(), in); err != nil || !again.Done || len(e.ident.asked) != 1 {
		t.Errorf("repeat: %+v, %v, asked %d times", again, err, len(e.ident.asked))
	}
	var events int
	if err := e.owner.QueryRow(context.Background(), `SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.created'`, in.ID).Scan(&events); err != nil || events != 1 {
		t.Errorf("%d clinic.created events, %v", events, err)
	}
	var owner *string
	if err := e.owner.QueryRow(context.Background(), `SELECT owner_email FROM tenancy.clinic WHERE clinic_id = $1`, in.ID).Scan(&owner); err != nil || owner != nil {
		t.Errorf("the owner's address was kept after the invitation: %v, %v", owner, err)
	}

	state := func(slug string) (string, map[string]any) {
		code, body := e.entry(slug)
		if code != 200 {
			t.Fatalf("%s: %d %s", slug, code, body)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		return m["state"].(string), m
	}

	if s, m := state(in.Slug); s != "NOT_OPEN_YET" || m["name"] != "Mercy Clinic" {
		t.Errorf("a clinic being set up: %s %v", s, m)
	}
	_, unknown := e.entry("no-such-clinic-anywhere")
	for status, want := range map[string]string{"ACTIVE": "OPEN", "PAST_DUE": "OPEN", "SUSPENDED": "NOT_TAKING_NEW"} {
		e.setStatus(in.ID, status)
		if s, m := state(in.Slug); s != want || m["name"] != "Mercy Clinic" || m["phone"] != "+254722000000" {
			t.Errorf("%s: %s %v, want %s", status, s, m, want)
		}
	}
	for _, status := range []string{"ARCHIVED", "DELETED"} {
		if status == "DELETED" {
			if _, err := e.owner.Exec(context.Background(), `UPDATE tenancy.clinic SET status = 'DELETED', legal_name = '', display_name = '' WHERE clinic_id = $1`, in.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			e.setStatus(in.ID, status)
		}
		if _, body := e.entry(in.Slug); body != unknown {
			t.Errorf("%s answers %q, an unknown address answers %q: they must be the same bytes", status, body, unknown)
		}
	}
	if strings.TrimSpace(unknown) != `{"state":"UNAVAILABLE"}` {
		t.Errorf("a closed page answers %q: it must carry the state and nothing else", unknown)
	}
	if strings.Contains(unknown, "Mercy") || strings.Contains(unknown, "payment") {
		t.Errorf("the closed page says too much: %s", unknown)
	}
}

func TestIdentityLinkOpensSignInOnlyWhereTenancySaysSo(t *testing.T) {
	e := newTenancyEnv(t)
	in, _ := e.create("link")
	clinics := wiring.TenancyClinics(e.mod.Tenancy())
	ctx := context.Background()
	for status, open := range map[string]bool{"PENDING_SETUP": false, "ACTIVE": true, "PAST_DUE": true, "SUSPENDED": true, "ARCHIVED": false} {
		e.setStatus(in.ID, status)
		got, err := clinics.SignInPolicy(ctx, in.ID)
		if err != nil || got.SignInOpen != open {
			t.Errorf("%s: %+v, %v; sign-in open should be %v", status, got, err, open)
		}
	}
	if got, err := clinics.SignInPolicy(ctx, ids.New()); err != nil || got.SignInOpen {
		t.Errorf("an unknown clinic: %+v, %v; it must be closed, not an error", got, err)
	}
}

func TestEachClinicSealsWithItsOwnKey(t *testing.T) {
	e := newTenancyEnv(t)
	a, _ := e.create("seal-a")
	b, _ := e.create("seal-b")
	s := wiring.ClinicSealer(e.mod.Tenancy())
	ctx := context.Background()
	sealed, err := s.Seal(ctx, a.ID, []byte("+254733987654"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Open(ctx, a.ID, sealed); err != nil || string(got) != "+254733987654" {
		t.Errorf("Open = %q, %v", got, err)
	}
	if _, err := s.Open(ctx, b.ID, sealed); err == nil {
		t.Error("another clinic opened it")
	}
	if _, err := s.Seal(ctx, ids.New(), []byte("x")); err == nil {
		t.Error("a clinic with no key sealed something")
	}
}

func TestOnlyThePlatformOperatorCreatesClinicsAndEachSideNeedsItsOwnConfiguration(t *testing.T) {
	e := newTenancyEnv(t)
	in := tenancy.NewClinic{ID: ids.New(), Slug: "refused-" + ids.New().String()[24:], Kind: tenancy.Real, LegalName: "x ltd", DisplayName: "X", OwnerEmail: "o@x.example"}
	t.Cleanup(func() { e.remove(in.ID) })
	for name, ctx := range map[string]context.Context{
		"no principal":                    context.Background(),
		"a patient":                       principal.With(context.Background(), principal.Principal{Kind: principal.Patient, ID: ids.New()}),
		"staff":                           principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: ids.New()}),
		"a platform principal with no id": principal.With(context.Background(), principal.Principal{Kind: principal.Platform}),
	} {
		if _, err := e.mod.Platform().CreateClinic(ctx, in); !errors.Is(err, tenancy.ErrNotAllowed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := countRows(t, e.owner, in.ID); n != 0 {
		t.Errorf("a refused request left %d rows", n)
	}

	apiOnly, err := wiring.Tenancy(wiring.TenancyDeps{API: &tenancy.APIDeps{Pool: asRole(t, "app_role"), BaseURL: "https://afyapoa.example"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := apiOnly.Platform().CreateClinic(e.operator(), in); !errors.Is(err, tenancy.ErrNotConfigured) {
		t.Errorf("the API process created a clinic: %v", err)
	}
	// Without a secrets store nothing is made and nothing is read: the key step fails and the clinic waits.
	got, err := apiOnly.Tenancy().Entry(context.Background(), "nothing-here")
	if err != nil || got.State != tenancy.EntryUnavailable {
		t.Errorf("entry on an API-only process: %+v, %v", got, err)
	}
}

func countRows(t *testing.T, p *pgxpool.Pool, id ids.ID) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(), `SELECT count(*) FROM tenancy.clinic WHERE clinic_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
