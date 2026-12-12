package wiring_test

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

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
	owner, _ := migratedPool(t)
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{8}, crypto.MinKeyBytes))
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
	mail := &sentMail{}
	prov, err := wiring.ConsoleProvisioner(wiring.ConsoleProvisionerDeps{
		Pool: console, Hasher: hasher, Directory: dir, Mailer: mail, Tenancy: mod.Tenancy(), WebBase: "https://afyapoa.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	late.Set(prov)
	return &tenancyEnv{t: t, owner: owner, mod: mod}, mail
}

type recordedDirectory struct {
	mu   sync.Mutex
	orgs map[ids.ID]string
}

func (d *recordedDirectory) EnsureOrganisation(_ context.Context, clinic ids.ID, alias, _ string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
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

func TestAStandInMailerLeavesTheClinicPendingAndTheRetrySendsAFreshInvitation(t *testing.T) {
	owner, _ := migratedPool(t)
	hasher, _ := crypto.NewKeyedHasher(bytes.Repeat([]byte{8}, crypto.MinKeyBytes))
	console := asRole(t, "console_role")
	late := &wiring.LateProvisioner{}
	mod, err := wiring.Tenancy(wiring.TenancyDeps{
		Vault:   &memVault{},
		API:     &tenancy.APIDeps{Pool: console, BaseURL: "https://afyapoa.example"},
		Console: &tenancy.ConsoleDeps{Pool: console, Identity: wiring.IdentityProvisioner(late)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Until Messaging exists the process gives no mailer: the stand-in refuses.
	prov, err := wiring.ConsoleProvisioner(wiring.ConsoleProvisionerDeps{
		Pool: console, Hasher: hasher, Directory: &recordedDirectory{}, Tenancy: mod.Tenancy(), WebBase: "https://afyapoa.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	late.Set(prov)
	e := &tenancyEnv{t: t, owner: owner, mod: mod}
	in, got := e.create("nomail")
	if got.Done || got.Failed == nil {
		t.Fatalf("setup finished with no way to send the invitation: %+v", got)
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(context.Background(), `DELETE FROM identity.invitation WHERE clinic_id = $1`, in.ID)
	})
	var n int
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM identity.invitation WHERE clinic_id = $1`, in.ID).Scan(&n)
	if n != 1 {
		t.Errorf("%d invitations written before the failed send", n)
	}
	if _, err := e.mod.Platform().Provision(e.operator(), in.ID); err != nil {
		t.Fatal(err)
	}
	_ = owner.QueryRow(context.Background(), `SELECT count(*) FROM identity.invitation WHERE clinic_id = $1`, in.ID).Scan(&n)
	if n != 2 {
		t.Errorf("%d invitations after the retry, want a fresh one", n)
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
