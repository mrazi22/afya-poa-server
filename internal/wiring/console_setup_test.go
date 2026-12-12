package wiring_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// sentMail keeps the invitations the mailer was asked to send.
type sentMail struct {
	mu   sync.Mutex
	sent []identity.InvitationMessage
}

func (s *sentMail) SendInvitation(_ context.Context, m identity.InvitationMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, m)
	return nil
}

func newSetupEnv(t *testing.T, dir identity.Directory) (*tenancyEnv, *sentMail) {
	t.Helper()
	return newSetupEnvWith(t, dir, &memVault{})
}

func newSetupEnvWith(t *testing.T, dir identity.Directory, vault tenancy.Vault) (*tenancyEnv, *sentMail) {
	t.Helper()
	mail := &sentMail{}
	return newConsoleSetup(t, dir, vault, mail, bytes.Repeat([]byte{8}, crypto.MinKeyBytes)), mail
}

// newConsoleSetup builds the console process's side: the saga with the real door into Identity. A nil
// mailer is what the console process has today (Messaging is not built): the link goes to the operator.
func newConsoleSetup(t *testing.T, dir identity.Directory, vault tenancy.Vault, mail identity.StaffMailer, hasherKey []byte) *tenancyEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	hasher, err := crypto.NewKeyedHasher(hasherKey)
	if err != nil {
		t.Fatal(err)
	}
	console := asRole(t, "console_role")
	late := &wiring.LateProvisioner{}
	mod, err := wiring.Tenancy(wiring.TenancyDeps{
		Vault:   vault,
		API:     &tenancy.APIDeps{Pool: console, BaseURL: "https://afyapoa.example"},
		Console: &tenancy.ConsoleDeps{Pool: console, Identity: wiring.IdentityProvisioner(late)},
	})
	if err != nil {
		t.Fatal(err)
	}
	prov, err := wiring.ConsoleProvisioner(wiring.ConsoleProvisionerDeps{
		Pool: console, Hasher: hasher, Directory: dir, Mailer: mail, Tenancy: mod.Tenancy(), WebBase: "https://afyapoa.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	late.Set(prov)
	return &tenancyEnv{t: t, owner: owner, mod: mod}
}

type recordedDirectory struct {
	mu   sync.Mutex
	orgs map[ids.ID]string
	fail error
}

func (d *recordedDirectory) EnsureOrganisation(_ context.Context, clinic ids.ID, alias, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail != nil {
		return d.fail
	}
	if d.orgs == nil {
		d.orgs = map[ids.ID]string{}
	}
	d.orgs[clinic] = alias
	return nil
}
func (d *recordedDirectory) SetEnabled(context.Context, string, bool) error { return nil }

func TestTheConsoleSetsAClinicUpInIdentityThroughOneDoor(t *testing.T) {
	dir := &recordedDirectory{}
	e, mail := newSetupEnv(t, dir)
	in, got := e.create("setup")
	if !got.Done || got.Failed != nil {
		t.Fatalf("setup did not finish: %+v", got)
	}
	if dir.orgs[in.ID] != in.Slug {
		t.Errorf("organisations = %v", dir.orgs)
	}
	var role string
	var sealed []byte
	if err := e.owner.QueryRow(context.Background(), `SELECT role, email_enc FROM identity.invitation WHERE clinic_id = $1`, in.ID).Scan(&role, &sealed); err != nil {
		t.Fatalf("no invitation was written: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM identity.invitation WHERE clinic_id = $1`, in.ID)
	})
	if role != "OWNER" || bytes.Contains(sealed, []byte("owner@mercy.example")) {
		t.Errorf("role %q; the address is stored sealed: %v", role, !bytes.Contains(sealed, []byte("owner@mercy.example")))
	}
	if len(mail.sent) != 1 || mail.sent[0].To != "owner@mercy.example" || mail.sent[0].Role != identity.RoleOwner ||
		!strings.HasPrefix(mail.sent[0].Link, "https://afyapoa.example/c/"+in.Slug+"/staff/accept?token=") {
		t.Errorf("mail = %+v", mail.sent)
	}
	if u, _ := url.Parse(mail.sent[0].Link); len(u.Query().Get("token")) < 40 {
		t.Errorf("link = %q", mail.sent[0].Link)
	}

	// Pressing Create again does not invite a second time through the saga: the step is done.
	if again, err := e.mod.Platform().CreateClinic(e.operator(), in); err != nil || !again.Done || len(mail.sent) != 1 {
		t.Errorf("repeat: %+v, %v, %d mails", again, err, len(mail.sent))
	}
}

// With no mailer (Messaging is not built) setup completes and the operator is given the owner's link,
// once: it is not stored, so a second call shows none, and a fresh one has to be asked for.
func TestWithNoMailerTheOperatorIsShownTheOwnersLinkOnceAndCanAskForAFreshOne(t *testing.T) {
	e := newConsoleSetup(t, &recordedDirectory{}, &memVault{}, nil, bytes.Repeat([]byte{8}, crypto.MinKeyBytes))
	in, got := e.create("nomail")
	if !got.Done || got.Failed != nil || got.OwnerInvitation == nil {
		t.Fatalf("setup: %+v", got)
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM identity.invitation WHERE clinic_id = $1`, in.ID)
	})
	first := got.OwnerInvitation
	if !strings.HasPrefix(first.Link, "https://afyapoa.example/c/"+in.Slug+"/staff/accept?token=") || first.ExpiresAt.IsZero() {
		t.Errorf("first link = %+v", first)
	}
	var n int
	_ = e.owner.QueryRow(context.Background(), `SELECT count(*) FROM identity.invitation WHERE clinic_id = $1`, in.ID).Scan(&n)
	if n != 1 {
		t.Errorf("%d invitations written", n)
	}
	// Pressing Create again finds the work done and shows no link: it cannot be recovered.
	if again, err := e.mod.Platform().CreateClinic(e.operator(), in); err != nil || !again.Done || again.OwnerInvitation != nil {
		t.Errorf("repeat: %+v, %v", again, err)
	}
	st, err := e.mod.Platform().OwnerState(e.operator(), in.ID)
	if err != nil || st.Status != tenancy.OwnerWaiting || st.At.IsZero() {
		t.Errorf("state before the owner joins = %+v, %v", st, err)
	}
	// A fresh link, with the address copied by the database, not asked for again.
	second, err := e.mod.Platform().ReissueOwnerInvitation(e.operator(), in.ID)
	if err != nil || second.Link == "" || second.Link == first.Link {
		t.Fatalf("fresh link = %+v, %v", second, err)
	}
	_ = e.owner.QueryRow(context.Background(), `SELECT count(*) FROM identity.invitation WHERE clinic_id = $1`, in.ID).Scan(&n)
	if n != 2 {
		t.Errorf("%d invitations after a fresh link, want 2", n)
	}
	var sameAddress bool
	_ = e.owner.QueryRow(context.Background(),
		`SELECT count(DISTINCT email_hash) = 1 AND count(DISTINCT email_enc) = 1 FROM identity.invitation WHERE clinic_id = $1`, in.ID).Scan(&sameAddress)
	if !sameAddress {
		t.Error("the fresh invitation does not carry the first one's address")
	}
}

func TestAClinicWhoseSetupNeverGotToTheInvitationCannotHaveAFreshLink(t *testing.T) {
	// Keycloak is down, so the identity step fails before any invitation is written: there is none to
	// copy the address from.
	e := newConsoleSetup(t, &recordedDirectory{fail: errors.New("keycloak down")}, &memVault{}, nil, bytes.Repeat([]byte{8}, crypto.MinKeyBytes))
	in, got := e.create("fresh")
	if got.Failed == nil || got.OwnerInvitation != nil {
		t.Fatalf("setup = %+v", got)
	}
	if _, err := e.mod.Platform().ReissueOwnerInvitation(e.operator(), in.ID); !errors.Is(err, tenancy.ErrNoOwnerInvitation) {
		t.Errorf("reissue before setup = %v", err)
	}
	st, err := e.mod.Platform().OwnerState(e.operator(), in.ID)
	if err != nil || st.Status != tenancy.OwnerNone {
		t.Errorf("state = %+v, %v", st, err)
	}
	if _, err := e.mod.Platform().ReissueOwnerInvitation(e.operator(), ids.New()); !errors.Is(err, tenancy.ErrNotFound) {
		t.Errorf("a clinic that does not exist: %v", err)
	}
}

// TestTheLinkTheConsoleShowsIsTheOneThatLetsTheOwnerIn runs both processes over one database: the
// console sets a clinic up with no mailer and shows the link; the API process takes the token from the fresh link,
// the owner signs in, and the console then sees that they joined. A fresh link replaces the first.
func TestTheLinkTheConsoleShowsIsTheOneThatLetsTheOwnerIn(t *testing.T) {
	api := newStaffEnv(t)
	e := newConsoleSetup(t, &recordedDirectory{}, api.vault, nil, api.hasherKey)
	in, got := e.create("join")
	if !got.Done || got.OwnerInvitation == nil {
		t.Fatalf("setup: %+v", got)
	}
	api.clinics = append(api.clinics, in.ID)
	u, err := url.Parse(got.OwnerInvitation.Link)
	if err != nil || u.Path != "/c/"+in.Slug+"/staff/accept" {
		t.Fatalf("link = %q, %v", got.OwnerInvitation.Link, err)
	}
	fresh, err := e.mod.Platform().ReissueOwnerInvitation(e.operator(), in.ID)
	if err != nil {
		t.Fatal(err)
	}
	fu, _ := url.Parse(fresh.Link)

	// A fresh link replaces the first: the operator may have asked because it went astray. The API's
	// clock is a fake that started before the console wrote these, so it is moved past them.
	api.clock.Set(time.Now().UTC().Add(time.Minute))
	if old := api.browser().send("GET", "/auth/login?slug="+in.Slug+"&token="+u.Query().Get("token"), nil); old.Header().Get("Location") != staffWeb+"/staff/sign-in?problem=invitation" {
		t.Fatalf("the first link after a fresh one was issued: %d %s", old.Code, old.Header().Get("Location"))
	}
	owner := api.browser()
	cb := owner.signIn(in.Slug, fu.Query().Get("token"), "join-owner", "owner@mercy.example")
	if cb.Code != 302 || cb.Header().Get("Location") != staffWeb+"/staff" {
		t.Fatalf("the owner with the fresh link: %d %s", cb.Code, cb.Header().Get("Location"))
	}
	if me := owner.send("GET", "/v1/staff/me", nil); me.Code != 200 || me.json()["active_clinic"] != in.ID.String() {
		t.Fatalf("me = %d %s", me.Code, me.Body)
	}

	// The console now sees the owner has joined, and has nothing more to invite.
	st, err := e.mod.Platform().OwnerState(e.operator(), in.ID)
	if err != nil || st.Status != tenancy.OwnerJoined || st.At.IsZero() {
		t.Errorf("state after joining = %+v, %v", st, err)
	}
	if again, err := e.mod.Platform().ReissueOwnerInvitation(e.operator(), in.ID); err != nil || again.Link != "" {
		t.Errorf("a link for an owner who has joined: %+v, %v", again, err)
	}
}

// TestTheConsoleSetsAClinicUpInARealKeycloak makes the clinic's organisation in the development
// Keycloak (TEST_KEYCLOAK_URL, see deploy/dev/keycloak), through the same saga.
func TestTheConsoleSetsAClinicUpInARealKeycloak(t *testing.T) {
	base := os.Getenv("TEST_KEYCLOAK_URL")
	if base == "" {
		t.Skip("TEST_KEYCLOAK_URL is not set")
	}
	dir, err := identity.NewKeycloakAdmin(identity.KeycloakAdminConfig{
		Issuer: strings.TrimRight(base, "/") + "/realms/afya", ClientID: "afya-admin", ClientSecret: "afya-admin-dev-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	e, mail := newSetupEnv(t, dir)
	in, got := e.create("kc")
	if !got.Done || got.Failed != nil || len(mail.sent) != 1 {
		t.Fatalf("setup: %+v, %d mails", got, len(mail.sent))
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM identity.invitation WHERE clinic_id = $1`, in.ID)
	})
}

// TestAClinicIsSetUpWithTheRealKeycloakAndTheRealInfisical runs the saga with both real services: the
// clinic's key is made in Infisical (TEST_INFISICAL_*, see deploy/dev/infisical) and its organisation in
// Keycloak (TEST_KEYCLOAK_URL), and the owner's address is sealed with that key.
func TestAClinicIsSetUpWithTheRealKeycloakAndTheRealInfisical(t *testing.T) {
	kc, inf := os.Getenv("TEST_KEYCLOAK_URL"), os.Getenv("TEST_INFISICAL_URL")
	if kc == "" || inf == "" {
		t.Skip("TEST_KEYCLOAK_URL and TEST_INFISICAL_URL are not both set")
	}
	dir, err := identity.NewKeycloakAdmin(identity.KeycloakAdminConfig{
		Issuer: strings.TrimRight(kc, "/") + "/realms/afya", ClientID: "afya-admin", ClientSecret: "afya-admin-dev-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	vault, err := tenancy.NewInfisicalVault(tenancy.InfisicalConfig{
		BaseURL: inf, ClientID: os.Getenv("TEST_INFISICAL_CLIENT_ID"), ClientSecret: os.Getenv("TEST_INFISICAL_CLIENT_SECRET"),
		ProjectID: os.Getenv("TEST_INFISICAL_PROJECT_ID"), Environment: os.Getenv("TEST_INFISICAL_ENV"),
	})
	if err != nil {
		t.Fatal(err)
	}
	e, mail := newSetupEnvWith(t, dir, vault)
	in, got := e.create("real")
	if !got.Done || got.Failed != nil || len(mail.sent) != 1 {
		t.Fatalf("setup: %+v, %d mails", got, len(mail.sent))
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM identity.invitation WHERE clinic_id = $1`, in.ID)
	})
	// The key is in Infisical: reading it through the vault finds 32 bytes.
	key, err := vault.Get(context.Background(), in.ID, 1)
	if err != nil || len(key) != 32 {
		t.Errorf("the clinic's key in Infisical: %d bytes, %v", len(key), err)
	}
}
