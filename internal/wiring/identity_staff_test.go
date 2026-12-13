package wiring_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests are staff sign-in and the team whole: Tenancy creates the clinic and asks Identity to
// set it up, the owner follows the invitation through the redirects, and everything after that goes
// over HTTP. The database, the audit trail, Tenancy's clinic registry and keys and the permission
// catalogue are the real ones. Only Keycloak (a stand-in that issues the claims a test says), the
// Keycloak admin API and Messaging are replaced.

const staffWeb = "https://afyapoa.example"

// idp is a Keycloak that vouches for whatever the test approves, and checks PKCE and the nonce.
type idp struct {
	mu    sync.Mutex
	codes map[string]struct {
		claims identity.Claims
		chal   string
		nonce  string
	}
}

func (p *idp) AuthURL(a identity.AuthRequest) string {
	return "https://keycloak.test/auth?" + url.Values{"state": {a.State}, "nonce": {a.Nonce}, "code_challenge": {a.Challenge}}.Encode()
}

func (p *idp) EndSessionURL(back string) string {
	return "https://keycloak.test/logout?post_logout_redirect_uri=" + url.QueryEscape(back)
}

func (p *idp) Exchange(_ context.Context, code, verifier, nonce string) (identity.Claims, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.codes[code]
	delete(p.codes, code)
	sum := sha256.Sum256([]byte(verifier))
	if !ok || c.nonce != nonce || c.chal != base64.RawURLEncoding.EncodeToString(sum[:]) {
		return identity.Claims{}, errors.New("the code, verifier or nonce does not match")
	}
	return c.claims, nil
}

func (p *idp) approve(authURL string, c identity.Claims) string {
	u, _ := url.Parse(authURL)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.codes == nil {
		p.codes = map[string]struct {
			claims identity.Claims
			chal   string
			nonce  string
		}{}
	}
	code := "code-" + ids.New().String()
	p.codes[code] = struct {
		claims identity.Claims
		chal   string
		nonce  string
	}{c, u.Query().Get("code_challenge"), u.Query().Get("nonce")}
	return code
}

type keycloakAdmin struct {
	mu      sync.Mutex
	orgs    map[string]bool
	enabled map[string]bool
}

func (k *keycloakAdmin) EnsureOrganisation(_ context.Context, _ ids.ID, alias, _ string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.orgs[alias] = true
	return nil
}

func (k *keycloakAdmin) SetEnabled(_ context.Context, subject string, on bool) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.enabled[subject] = on
	return nil
}

type inviteMail struct {
	mu   sync.Mutex
	sent []identity.InvitationMessage
}

func (m *inviteMail) SendInvitation(_ context.Context, msg identity.InvitationMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg)
	return nil
}

func (m *inviteMail) last() identity.InvitationMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent[len(m.sent)-1]
}

// lateProvisioner lets Tenancy be built before Identity, which itself needs Tenancy.
type lateProvisioner struct{ p identity.ClinicProvisioner }

func (l *lateProvisioner) ProvisionClinic(ctx context.Context, r tenancy.ProvisionRequest) (tenancy.OwnerInvitation, error) {
	return wiring.MailedIdentityProvisioner(l.p).ProvisionClinic(ctx, r)
}

func (l *lateProvisioner) ReissueOwnerInvitation(ctx context.Context, r tenancy.ReissueRequest) (tenancy.OwnerInvitation, error) {
	return wiring.MailedIdentityProvisioner(l.p).ReissueOwnerInvitation(ctx, r)
}

func (l *lateProvisioner) OwnerState(ctx context.Context, c ids.ID) (tenancy.OwnerState, error) {
	return wiring.MailedIdentityProvisioner(l.p).OwnerState(ctx, c)
}

type staffEnv struct {
	t       *testing.T
	owner   *pgxpool.Pool
	idp     *idp
	dir     *keycloakAdmin
	mail    *inviteMail
	clock   *clock.Fake
	tenancy *tenancy.Module
	ident   *identity.Module
	web     http.Handler
	clinics []ids.ID
	// vault and hasherKey are shared with a console process built over the same database, so what it
	// seals and hashes is what this API process opens and compares.
	vault     *memVault
	hasherKey []byte
}

func newStaffEnv(t *testing.T) *staffEnv { return newStaffEnvWith(t, tenancy.ExitDeps{}) }

// newStaffEnvWith is the same API process with the clinic owner's way out wired to these modules and this store.
func newStaffEnvWith(t *testing.T, exit tenancy.ExitDeps) *staffEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	app := asRole(t, "app_role")
	hasherKey := bytes.Repeat([]byte{5}, crypto.MinKeyBytes)
	hasher, err := crypto.NewKeyedHasher(hasherKey)
	if err != nil {
		t.Fatal(err)
	}
	trail, err := wiring.Audit(audit.Deps{Pool: app, Hasher: hasher})
	if err != nil {
		t.Fatal(err)
	}
	e := &staffEnv{
		t: t, owner: owner, idp: &idp{}, mail: &inviteMail{}, clock: clock.NewFake(time.Now().UTC()),
		dir: &keycloakAdmin{orgs: map[string]bool{}, enabled: map[string]bool{}}, vault: &memVault{}, hasherKey: hasherKey,
	}
	late := &lateProvisioner{}
	link := wiring.NewOwnerLink(trail.Audit())
	e.tenancy, err = wiring.Tenancy(wiring.TenancyDeps{
		Vault:   e.vault,
		API:     &tenancy.APIDeps{Pool: app, BaseURL: staffWeb, Owner: link.Deps(exit)},
		Console: &tenancy.ConsoleDeps{Pool: asRole(t, "console_role"), Identity: late},
	})
	if err != nil {
		t.Fatal(err)
	}
	platformKeys := bytes.Repeat([]byte{9}, 32)
	keys, err := crypto.NewStaticKeys(1, map[int][]byte{1: platformKeys})
	if err != nil {
		t.Fatal(err)
	}
	e.ident, err = wiring.Identity(wiring.IdentityDeps{
		Audit: trail.Audit(), Clock: e.clock, Pool: app, Hasher: hasher,
		Sealer: wiring.ClinicSealer(e.tenancy.Tenancy()), Clinics: openClinics{}, Bookings: nobodyBooked{}, Messenger: &captureMessenger{},
		WebBase: staffWeb, OIDC: e.idp, Directory: e.dir, StaffMailer: e.mail,
		StaffClinics: wiring.TenancyStaffClinics(e.tenancy.Tenancy()), People: wiring.PlatformSealer(keys),
	})
	if err != nil {
		t.Fatal(err)
	}
	late.p = e.ident.Provisioner()
	link.Bind(e.ident)
	e.web = wiring.APIHandler(nil, e.tenancy, e.ident)
	t.Cleanup(e.cleanUp)
	return e
}

func (e *staffEnv) cleanUp() {
	ctx := context.Background()
	tx, err := e.owner.Begin(ctx)
	if err != nil {
		e.t.Errorf("clean up: %v", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, _ = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	sub := `(SELECT id FROM identity.staff_user WHERE keycloak_sub LIKE 'e2e-%')`
	_, _ = tx.Exec(ctx, `DELETE FROM identity.staff_session WHERE user_id IN `+sub)
	_, _ = tx.Exec(ctx, `DELETE FROM identity.staff_login WHERE expires_at > now() - interval '1 hour'`)
	for _, c := range e.clinics {
		for _, q := range []string{
			`DELETE FROM identity.membership WHERE clinic_id = $1`, `DELETE FROM identity.invitation WHERE clinic_id = $1`,
			`DELETE FROM identity.outbox WHERE clinic_id = $1`, `DELETE FROM audit.entry WHERE clinic_id = $1`,
			`DELETE FROM tenancy.export_part WHERE clinic_id = $1`, `DELETE FROM tenancy.export_bundle WHERE clinic_id = $1`,
			`DELETE FROM tenancy.erasure WHERE clinic_id = $1`,
			`DELETE FROM tenancy.invoice_milestone WHERE clinic_id = $1`, `DELETE FROM tenancy.credit_note WHERE clinic_id = $1`,
			`DELETE FROM tenancy.invoice_payment WHERE clinic_id = $1`, `DELETE FROM tenancy.invoice_line WHERE clinic_id = $1`,
			`DELETE FROM tenancy.invoice WHERE clinic_id = $1`, `DELETE FROM tenancy.subscription_item WHERE clinic_id = $1`,
			`DELETE FROM tenancy.billing_account WHERE clinic_id = $1`,
			`DELETE FROM tenancy.manual_check_history WHERE clinic_id = $1`, `DELETE FROM tenancy.manual_check WHERE clinic_id = $1`,
			`DELETE FROM tenancy.status_history WHERE clinic_id = $1`, `DELETE FROM tenancy.provision_step WHERE clinic_id = $1`,
			`DELETE FROM tenancy.clinic_key WHERE clinic_id = $1`, `DELETE FROM tenancy.outbox WHERE clinic_id = $1`,
			`DELETE FROM tenancy.clinic WHERE clinic_id = $1`,
		} {
			if _, err := tx.Exec(ctx, q, c); err != nil {
				e.t.Errorf("clean up %q: %v", q, err)
			}
		}
	}
	_, _ = tx.Exec(ctx, `DELETE FROM identity.staff_user WHERE keycloak_sub LIKE 'e2e-%'`)
	_ = tx.Commit(ctx)
}

// newClinic has the platform operator create a clinic and returns its id and slug. Tenancy asks
// Identity to set it up, which sends the owner's invitation.
func (e *staffEnv) newClinic(ownerEmail string) (ids.ID, string) {
	e.t.Helper()
	id := ids.New()
	slug := "mercy-" + id.String()[24:]
	e.clinics = append(e.clinics, id)
	op := principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
	got, err := e.tenancy.Platform().CreateClinic(op, tenancy.NewClinic{
		ID: id, Slug: slug, Kind: tenancy.Real, LegalName: "Mercy Medical Services Ltd", DisplayName: "Mercy Clinic",
		OwnerEmail: ownerEmail, PublicPhone: "0722 000 000",
	})
	if err != nil || !got.Done || got.Failed != nil {
		e.t.Fatalf("CreateClinic = %+v, %v", got, err)
	}
	return id, slug
}

type browser struct {
	e       *staffEnv
	cookies map[string]*http.Cookie
}

func (e *staffEnv) browser() *browser { return &browser{e: e, cookies: map[string]*http.Cookie{}} }

type answer struct {
	*httptest.ResponseRecorder
}

func (b *browser) send(method, target string, body any) answer {
	b.e.t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, "https://api.afyapoa.example"+target, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" {
		req.Header.Set("Origin", staffWeb)
	}
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	b.e.web.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	return answer{rec}
}

func (a answer) json() map[string]any {
	var m map[string]any
	_ = json.Unmarshal(a.Body.Bytes(), &m)
	return m
}

func (a answer) code() string {
	if e, ok := a.json()["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

// signIn runs the visit: the redirect to Keycloak, Keycloak approving the claims, the callback.
// invite is the link of an invitation, or empty for a person who already has an account.
func (b *browser) signIn(slug, token, sub, email string) answer {
	b.e.t.Helper()
	q := url.Values{}
	if token != "" {
		q.Set("slug", slug)
		q.Set("token", token)
	}
	login := b.send("GET", "/auth/login?"+q.Encode(), nil)
	if login.Code != 302 || !strings.HasPrefix(login.Header().Get("Location"), "https://keycloak.test/") {
		b.e.t.Fatalf("login = %d %s", login.Code, login.Header().Get("Location"))
	}
	loc := login.Header().Get("Location")
	u, _ := url.Parse(loc)
	code := b.e.idp.approve(loc, identity.Claims{Subject: sub, Email: email, EmailVerified: true, Name: "Staff " + sub, AuthTime: b.e.clock.Now(), MFA: true})
	return b.send("GET", "/auth/callback?code="+code+"&state="+u.Query().Get("state"), nil)
}

func tokenOf(m identity.InvitationMessage) string {
	u, _ := url.Parse(m.Link)
	return u.Query().Get("token")
}

type entryRow struct {
	Action, Outcome, Category, ActorKind string
	ActorID, SubjectKind, Reason         *string
}

func (e *staffEnv) trail(clinic ids.ID) []entryRow {
	e.t.Helper()
	rows, err := e.owner.Query(context.Background(), `
		SELECT action, outcome, category, actor_kind, actor_id::text, subject_kind, reason
		  FROM audit.entry WHERE clinic_id = $1 ORDER BY id`, clinic)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entryRow])
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func countAction(rows []entryRow, action string) int {
	n := 0
	for _, r := range rows {
		if r.Action == action {
			n++
		}
	}
	return n
}

func TestAnOwnerFollowsTheirInvitationAndRunsTheTeamOverHTTP(t *testing.T) {
	e := newStaffEnv(t)
	clinic, slug := e.newClinic("Owner@Mercy.example")
	if !e.dir.orgs[slug] {
		t.Error("the clinic's Keycloak organisation was not made")
	}
	invite := e.mail.last()
	if invite.To != "owner@mercy.example" || invite.Role != identity.RoleOwner || invite.Clinic != clinic ||
		!strings.HasPrefix(invite.Link, staffWeb+"/c/"+slug+"/staff/accept?token=") {
		t.Fatalf("the owner's invitation = %+v", invite)
	}

	owner := e.browser()
	cb := owner.signIn(slug, tokenOf(invite), "e2e-owner", "owner@mercy.example")
	if cb.Code != 302 || cb.Header().Get("Location") != staffWeb+"/staff" {
		t.Fatalf("callback = %d %s", cb.Code, cb.Header().Get("Location"))
	}

	me := owner.send("GET", "/v1/staff/me", nil)
	if me.Code != 200 || me.json()["active_clinic"] != clinic.String() || me.json()["roles"].([]any)[0] != "owner" {
		t.Fatalf("me = %d %s", me.Code, me.Body)
	}

	// Invite a nurse and an admin; each follows their link.
	nurse, admin := e.browser(), e.browser()
	for _, p := range []struct {
		b           *browser
		email, role string
		sub         string
	}{{nurse, "nurse@mercy.example", "nurse", "e2e-nurse"}, {admin, "admin@mercy.example", "admin", "e2e-admin"}} {
		got := owner.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": p.email, "role": p.role})
		if got.Code != 201 {
			t.Fatalf("invite %s = %d %s", p.role, got.Code, got.Body)
		}
		if cb := p.b.signIn(slug, tokenOf(e.mail.last()), p.sub, p.email); cb.Code != 302 || cb.Header().Get("Location") != staffWeb+"/staff" {
			t.Fatalf("%s callback = %d %s", p.role, cb.Code, cb.Header().Get("Location"))
		}
	}

	team := owner.send("GET", "/v1/admin/staff", nil)
	members := team.json()["members"].([]any)
	if team.Code != 200 || len(members) != 3 {
		t.Fatalf("team = %d %s", team.Code, team.Body)
	}
	idOf := map[string]string{}
	for _, m := range members {
		mm := m.(map[string]any)
		idOf[mm["email"].(string)] = mm["id"].(string)
	}
	for _, addr := range []string{"owner@mercy.example", "nurse@mercy.example", "admin@mercy.example"} {
		if idOf[addr] == "" {
			t.Errorf("%s is not on the team: %s", addr, team.Body)
		}
	}

	// What an admin may and may not do is the real catalogue's answer.
	if got := admin.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": "boss@mercy.example", "role": "owner"}); got.Code != 403 || got.code() != "forbidden" {
		t.Errorf("an admin inviting an owner: %d %s", got.Code, got.Body)
	}
	if got := admin.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": "doc@mercy.example", "role": "doctor"}); got.Code != 201 {
		t.Errorf("an admin inviting a doctor: %d %s", got.Code, got.Body)
	}
	if got := admin.send("PUT", "/v1/admin/staff/"+idOf["owner@mercy.example"]+"/roles", map[string]any{"roles": []string{"nurse"}}); got.Code != 403 {
		t.Errorf("an admin demoting an owner: %d %s", got.Code, got.Body)
	}
	if got := nurse.send("GET", "/v1/admin/staff", nil); got.Code != 403 {
		t.Errorf("a nurse listing the team: %d", got.Code)
	}

	// The window for sensitive actions is fifteen minutes from the second-factor sign-in.
	e.clock.Advance(16 * time.Minute)
	if got := owner.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": "late@mercy.example", "role": "nurse"}); got.Code != 403 || got.code() != "step_up" {
		t.Errorf("an owner 16 minutes after signing in: %d %s", got.Code, got.Body)
	}
	owner = e.browser()
	owner.signIn(slug, "", "e2e-owner", "owner@mercy.example")
	if got := owner.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": "late@mercy.example", "role": "nurse"}); got.Code != 201 {
		t.Errorf("an owner who signed in again: %d %s", got.Code, got.Body)
	}

	// Removing the nurse ends their session at once and turns their Keycloak account off.
	if got := owner.send("PUT", "/v1/admin/staff/"+idOf["nurse@mercy.example"]+"/roles", map[string]any{"roles": []string{}}); got.Code != 200 {
		t.Fatalf("removing the nurse: %d %s", got.Code, got.Body)
	}
	if got := nurse.send("GET", "/v1/staff/me", nil); got.Code != 401 {
		t.Errorf("the removed nurse's old cookie: %d", got.Code)
	}
	if on, asked := e.dir.enabled["e2e-nurse"]; !asked || on {
		t.Errorf("the nurse's Keycloak account: enabled=%v asked=%v", on, asked)
	}
	if got := e.browser().signIn("", "", "e2e-nurse", "nurse@mercy.example"); got.Header().Get("Location") != staffWeb+"/staff/sign-in?problem=failed" {
		t.Errorf("the removed nurse signing in again: %s", got.Header().Get("Location"))
	}
	if got := owner.send("PUT", "/v1/admin/staff/"+idOf["owner@mercy.example"]+"/roles", map[string]any{"roles": []string{"admin"}}); got.Code != 409 || got.code() != "last_owner" {
		t.Errorf("the only owner stepping down: %d %s", got.Code, got.Body)
	}

	// Signing out ends the session and the cookie.
	out := owner.send("POST", "/auth/logout", nil)
	if out.Code != 200 || !strings.Contains(out.json()["next"].(string), "keycloak.test/logout") {
		t.Errorf("logout = %d %s", out.Code, out.Body)
	}

	// The trail holds each of those, in the clinic, as the person who did them.
	rows := e.trail(clinic)
	for action, want := range map[string]int{
		"identity.staff.joined": 3, "identity.staff.invited": 4, "identity.staff.removed": 1, "identity.staff.session.revoked": 1,
	} {
		if got := countAction(rows, action); got < want {
			t.Errorf("%s recorded %d times, want at least %d (trail %v)", action, got, want, actionsOf(rows))
		}
	}
	if countAction(rows, "identity.staff.login.succeeded") < 4 {
		t.Errorf("sign-ins recorded: %v", actionsOf(rows))
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Action, "identity.staff.") && r.ActorKind != "STAFF" && r.ActorKind != "staff" {
			t.Errorf("%s was recorded as %q", r.Action, r.ActorKind)
		}
	}
}

func actionsOf(rows []entryRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Action)
	}
	return out
}

func TestNothingSecretIsStoredAndNobodyReadsAnotherClinicsTeam(t *testing.T) {
	e := newStaffEnv(t)
	clinicA, slugA := e.newClinic("owner-a@mercy.example")
	clinicB, slugB := e.newClinic("owner-b@elsewhere.example")
	inviteA := e.mail.sent[len(e.mail.sent)-2]
	inviteB := e.mail.last()

	a, b := e.browser(), e.browser()
	a.signIn(slugA, tokenOf(inviteA), "e2e-a", "owner-a@mercy.example")
	cb := b.signIn(slugB, tokenOf(inviteB), "e2e-b", "owner-b@elsewhere.example")
	if cb.Code != 302 {
		t.Fatalf("callback = %d", cb.Code)
	}

	// An invitation is for its own clinic: A's token at B's address does not work.
	if got := e.browser().send("GET", "/auth/login?slug="+slugB+"&token="+tokenOf(inviteA), nil); got.Header().Get("Location") != staffWeb+"/staff/sign-in?problem=invitation" {
		t.Errorf("a token at another clinic's address: %s", got.Header().Get("Location"))
	}

	teamB := b.send("GET", "/v1/admin/staff", nil).json()["members"].([]any)
	if len(teamB) != 1 || teamB[0].(map[string]any)["email"] != "owner-b@elsewhere.example" {
		t.Errorf("clinic B's team = %v", teamB)
	}
	var ownerA string
	for _, m := range a.send("GET", "/v1/admin/staff", nil).json()["members"].([]any) {
		ownerA = m.(map[string]any)["id"].(string)
	}
	// B's owner cannot touch A's people: to B's clinic, that person is not on the team.
	if got := b.send("PUT", "/v1/admin/staff/"+ownerA+"/roles", map[string]any{"roles": []string{}}); got.Code != 404 {
		t.Errorf("changing another clinic's member: %d %s", got.Code, got.Body)
	}
	if got := b.send("POST", "/v1/admin/staff/"+ownerA+"/revoke-sessions", nil); got.Code != 404 {
		t.Errorf("revoking another clinic's member: %d %s", got.Code, got.Body)
	}
	if got := a.send("GET", "/v1/staff/me", nil); got.Code != 200 {
		t.Errorf("A's own session after B's attempts: %d", got.Code)
	}
	// Choosing a clinic one does not work at is refused.
	if got := b.send("PUT", "/v1/staff/active-clinic", map[string]string{"clinic": clinicA.String()}); got.Code != 404 {
		t.Errorf("B choosing A's clinic: %d %s", got.Code, got.Body)
	}

	// What is stored is sealed or hashed: no address, no cookie, no invitation token.
	ctx := context.Background()
	sealed := 0
	for _, check := range []struct {
		query string
		args  []any
	}{
		{`SELECT email_enc FROM identity.staff_user WHERE keycloak_sub LIKE 'e2e-%'`, nil},
		{`SELECT email_enc FROM identity.invitation WHERE clinic_id = ANY($1)`, []any{[]ids.ID{clinicA, clinicB}}},
	} {
		rows, err := e.owner.Query(ctx, check.query, check.args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(raw, []byte("mercy")) || bytes.Contains(raw, []byte("elsewhere")) {
				t.Errorf("an address is readable in %q", check.query)
			}
			sealed++
		}
		rows.Close()
	}
	if sealed < 4 {
		t.Errorf("only %d sealed addresses were checked", sealed)
	}
	cookie := a.cookies["__Host-afya_staff"].Value
	for _, table := range []string{"identity.staff_session", "identity.staff_login", "identity.invitation", "identity.staff_user", "identity.membership"} {
		var n int
		q := `SELECT count(*) FROM ` + table + ` t WHERE t::text LIKE '%' || $1 || '%' OR t::text LIKE '%' || $2 || '%'`
		if err := e.owner.QueryRow(ctx, q, cookie, tokenOf(inviteA)).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s holds a cookie or a token in the clear: %d, %v", table, n, err)
		}
	}
	var inTrail int
	if err := e.owner.QueryRow(ctx, `SELECT count(*) FROM audit.entry t WHERE clinic_id = ANY($3) AND (t::text LIKE '%' || $1 || '%' OR t::text LIKE '%' || $2 || '%' OR t::text LIKE '%@%')`,
		cookie, tokenOf(inviteA), []ids.ID{clinicA, clinicB}).Scan(&inTrail); err != nil || inTrail != 0 {
		t.Errorf("the trail holds a secret or an address: %d, %v", inTrail, err)
	}
}

func TestAnInvitationWorksForTheRightPersonOnceOverHTTP(t *testing.T) {
	e := newStaffEnv(t)
	_, slug := e.newClinic("owner@mercy.example")
	invite := e.mail.last()
	token := tokenOf(invite)

	// Keycloak vouches for another address: refused, and the link still works afterwards.
	wrong := e.browser().signIn(slug, token, "e2e-intruder", "intruder@evil.example")
	if wrong.Header().Get("Location") != staffWeb+"/staff/sign-in?problem=invitation" {
		t.Errorf("another address: %s", wrong.Header().Get("Location"))
	}
	good := e.browser()
	if cb := good.signIn(slug, token, "e2e-owner", "OWNER@mercy.example"); cb.Header().Get("Location") != staffWeb+"/staff" {
		t.Errorf("the right person: %s", cb.Header().Get("Location"))
	}
	if again := e.browser().send("GET", "/auth/login?slug="+slug+"&token="+token, nil); again.Header().Get("Location") != staffWeb+"/staff/sign-in?problem=invitation" {
		t.Errorf("the link used twice: %s", again.Header().Get("Location"))
	}
}

func (e *staffEnv) setStatus(clinic ids.ID, status string) {
	e.t.Helper()
	reason := "NULL"
	if status == "SUSPENDED" {
		reason = "'NONPAYMENT'"
	}
	if _, err := e.owner.Exec(context.Background(),
		`UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = `+reason+` WHERE clinic_id = $1`, clinic, status); err != nil {
		e.t.Fatal(err)
	}
}

// Staff keep their way in while a clinic winds down, and a sealed (archived) clinic is open to its
// owner alone, for the export; a deleted clinic is open to nobody (design 4.3).
func TestStaffSignInFollowsTheClinicsModeFromTenancy(t *testing.T) {
	e := newStaffEnv(t)
	clinic, slug := e.newClinic("owner@mercy.example")
	owner, nurse := e.browser(), e.browser()
	owner.signIn(slug, tokenOf(e.mail.last()), "e2e-owner", "owner@mercy.example")
	if got := owner.send("POST", "/v1/admin/staff/invitations", map[string]string{"email": "nurse@mercy.example", "role": "nurse"}); got.Code != 201 {
		t.Fatalf("invite = %d %s", got.Code, got.Body)
	}
	nurse.signIn(slug, tokenOf(e.mail.last()), "e2e-nurse", "nurse@mercy.example")
	active := func(b *browser) any { return b.send("GET", "/v1/staff/me", nil).json()["active_clinic"] }

	e.setStatus(clinic, "SUSPENDED") // non-payment: WIND_DOWN
	if active(owner) != clinic.String() || active(nurse) != clinic.String() {
		t.Errorf("staff at a clinic that is winding down: owner %v, nurse %v", active(owner), active(nurse))
	}
	if got := e.browser().signIn("", "", "e2e-nurse", "nurse@mercy.example"); got.Header().Get("Location") != staffWeb+"/staff" {
		t.Errorf("signing in while winding down: %s", got.Header().Get("Location"))
	}

	e.setStatus(clinic, "ARCHIVED") // SEALED: the owner alone
	if active(owner) != clinic.String() {
		t.Errorf("the owner of a sealed clinic: %v", active(owner))
	}
	if active(nurse) != nil {
		t.Errorf("a nurse at a sealed clinic is still working there: %v", active(nurse))
	}
	if got := nurse.send("GET", "/v1/admin/staff", nil); got.Code != 409 {
		t.Errorf("a nurse's admin call at a sealed clinic: %d %s", got.Code, got.Body)
	}
	if got := nurse.send("PUT", "/v1/staff/active-clinic", map[string]string{"clinic": clinic.String()}); got.Code != 403 || got.code() != "clinic_closed" {
		t.Errorf("a nurse choosing a sealed clinic: %d %s", got.Code, got.Body)
	}

	e.setStatus(clinic, "DELETED")
	if active(owner) != nil {
		t.Errorf("the owner of a deleted clinic: %v", active(owner))
	}
	if got := e.browser().send("GET", "/auth/login?slug="+slug+"&token=anything", nil); got.Header().Get("Location") != staffWeb+"/staff/sign-in?problem=invitation" {
		t.Errorf("an invitation to a deleted clinic: %s", got.Header().Get("Location"))
	}
}
