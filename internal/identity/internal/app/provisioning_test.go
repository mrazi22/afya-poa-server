package app_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// recordingInvites stands for the database door: it keeps what it was given and says whether the
// clinic already has an owner.
type recordingInvites struct {
	mu       sync.Mutex
	wrote    []domain.Invitation
	sealed   [][]byte
	reissued []domain.Invitation
	hasOwner bool
	state    ports.OwnerState
	err      error
}

func (r *recordingInvites) ReinviteFirstOwner(_ context.Context, i domain.Invitation) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return false, r.err
	}
	if r.hasOwner {
		return false, nil
	}
	if len(r.wrote) == 0 {
		return false, ports.ErrNoOwnerInvitation
	}
	r.reissued = append(r.reissued, i)
	return true, nil
}

func (r *recordingInvites) OwnerState(context.Context, ids.ID) (ports.OwnerState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state, r.err
}

func (r *recordingInvites) InviteFirstOwner(_ context.Context, i domain.Invitation, sealed []byte) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return false, r.err
	}
	if r.hasOwner {
		return false, nil
	}
	r.wrote, r.sealed = append(r.wrote, i), append(r.sealed, sealed)
	return true, nil
}

// failingSealer is the fake's sealer that can be made to fail, as clinic keys that cannot be read do.
type failingSealer struct {
	fake.Sealer
	Fail error
}

func (f *failingSealer) Seal(ctx context.Context, clinic ids.ID, plain []byte) ([]byte, error) {
	if f.Fail != nil {
		return nil, f.Fail
	}
	return f.Sealer.Seal(ctx, clinic, plain)
}

type provRig struct {
	svc     *app.Provisioning
	invites *recordingInvites
	dir     *fake.Directory
	mail    *fake.StaffMailer
	sealer  *failingSealer
}

func newProvRig(t *testing.T) *provRig {
	t.Helper()
	r := &provRig{invites: &recordingInvites{}, dir: fake.NewDirectory(), mail: &fake.StaffMailer{}, sealer: &failingSealer{}}
	svc, err := app.NewProvisioning(app.Provisioning{
		Invites: r.invites, Directory: r.dir, Mailer: r.mail, Sealer: r.sealer,
		Secrets: app.Secrets{Hasher: hasher(t)}, Clock: clock.NewFake(staffStart), WebBase: "https://afyapoa.example/",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	return r
}

func operator() context.Context {
	return principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
}

func provReq(clinic ids.ID) app.ProvisionRequest {
	return app.ProvisionRequest{Clinic: clinic, Slug: "mercy", DisplayName: "Mercy Clinic", OwnerEmail: " Owner@Mercy.example "}
}

func TestTheConsoleInvitesTheFirstOwnerAndMakesTheOrganisation(t *testing.T) {
	r := newProvRig(t)
	clinic := ids.New()
	if err := r.svc.ProvisionClinic(operator(), provReq(clinic)); err != nil {
		t.Fatal(err)
	}
	if r.dir.Organisations[clinic] != "mercy" {
		t.Errorf("organisations = %v", r.dir.Organisations)
	}
	if len(r.invites.wrote) != 1 {
		t.Fatalf("%d invitations written", len(r.invites.wrote))
	}
	inv := r.invites.wrote[0]
	if inv.Clinic != clinic || inv.Role != domain.Owner || inv.InvitedBy.IsZero() || !inv.ExpiresAt.Equal(inv.CreatedAt.Add(domain.InvitationLifetime)) {
		t.Errorf("invitation = %+v", inv)
	}
	// The address is sealed with the clinic's key, hashed for matching, and the token only as a hash.
	if opened, err := r.sealer.Open(context.Background(), clinic, r.invites.sealed[0]); err != nil || string(opened) != "owner@mercy.example" {
		t.Errorf("sealed address opens to %q, %v", opened, err)
	}
	if len(inv.EmailHash) != 32 || len(inv.TokenHash) != 32 {
		t.Errorf("hashes: %d and %d bytes", len(inv.EmailHash), len(inv.TokenHash))
	}
	m, ok := r.mail.Last()
	if !ok || m.To != "owner@mercy.example" || m.Role != domain.Owner || m.ClinicName != "Mercy Clinic" || m.Clinic != clinic || m.Invitation != inv.ID {
		t.Fatalf("mail = %+v", m)
	}
	u, err := url.Parse(m.Link)
	if err != nil || u.Scheme+"://"+u.Host != "https://afyapoa.example" || u.Path != "/c/mercy/staff/accept" || len(u.Query().Get("token")) < 40 {
		t.Errorf("link = %q", m.Link)
	}
	if strings.Contains(string(inv.TokenHash), u.Query().Get("token")) {
		t.Error("the token is stored in the clear")
	}
}

func TestTheClinicsOwnerAlreadyJoinedMeansNothingIsSent(t *testing.T) {
	r := newProvRig(t)
	r.invites.hasOwner = true
	clinic := ids.New()
	if err := r.svc.ProvisionClinic(operator(), provReq(clinic)); err != nil {
		t.Fatal(err)
	}
	if len(r.mail.Sent) != 0 {
		t.Errorf("%d invitations sent to a clinic that has its owner", len(r.mail.Sent))
	}
	if r.dir.Organisations[clinic] != "mercy" {
		t.Error("the organisation was not kept in step")
	}
}

func TestOnlyThePlatformOperatorProvisionsAndBadInputChangesNothing(t *testing.T) {
	r := newProvRig(t)
	clinic := ids.New()
	for name, ctx := range map[string]context.Context{
		"nobody":                       context.Background(),
		"a staff member":               principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: clinic}),
		"a platform caller with no id": principal.With(context.Background(), principal.Principal{Kind: principal.Platform}),
	} {
		if err := r.svc.ProvisionClinic(ctx, provReq(clinic)); !errors.Is(err, app.ErrNotPlatform) {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := provReq(clinic)
	bad.OwnerEmail = "not an address"
	if err := r.svc.ProvisionClinic(operator(), bad); !errors.Is(err, domain.ErrBadEmail) {
		t.Errorf("a bad address: %v", err)
	}
	bad = provReq(clinic)
	bad.Slug = ""
	if err := r.svc.ProvisionClinic(operator(), bad); err == nil {
		t.Error("a clinic with no address was provisioned")
	}
	if len(r.invites.wrote) != 0 || len(r.mail.Sent) != 0 || len(r.dir.Organisations) != 0 {
		t.Errorf("something was done: %d written, %d sent, %d organisations", len(r.invites.wrote), len(r.mail.Sent), len(r.dir.Organisations))
	}
}

func TestEachStepFailsTheSetupAndALaterStepIsNotTried(t *testing.T) {
	boom := errors.New("down")
	for name, tc := range map[string]struct {
		break_ func(*provRig)
		after  func(*provRig) (written, sent int)
	}{
		"Keycloak":        {func(r *provRig) { r.dir.Fail = boom }, func(r *provRig) (int, int) { return len(r.invites.wrote), len(r.mail.Sent) }},
		"the database":    {func(r *provRig) { r.invites.err = boom }, func(r *provRig) (int, int) { return len(r.invites.wrote), len(r.mail.Sent) }},
		"the clinic keys": {func(r *provRig) { r.sealer.Fail = boom }, func(r *provRig) (int, int) { return len(r.invites.wrote), len(r.mail.Sent) }},
	} {
		r := newProvRig(t)
		tc.break_(r)
		if err := r.svc.ProvisionClinic(operator(), provReq(ids.New())); err == nil {
			t.Errorf("%s: failure was swallowed", name)
		}
		if w, s := tc.after(r); w != 0 || s != 0 {
			t.Errorf("%s: %d written and %d sent after the failure", name, w, s)
		}
	}
	// A mail that cannot be sent is a failure, and the retry sends a fresh invitation.
	r := newProvRig(t)
	r.mail.Fail = boom
	clinic := ids.New()
	if err := r.svc.ProvisionClinic(operator(), provReq(clinic)); !errors.Is(err, boom) {
		t.Fatalf("a failing mailer: %v", err)
	}
	r.mail.Fail = nil
	if err := r.svc.ProvisionClinic(operator(), provReq(clinic)); err != nil {
		t.Fatal(err)
	}
	if len(r.invites.wrote) != 2 || len(r.mail.Sent) != 1 {
		t.Errorf("%d invitations written and %d sent after one retry", len(r.invites.wrote), len(r.mail.Sent))
	}
}

func TestProvisioningRefusesMissingNeighboursAndABadWebAddress(t *testing.T) {
	good := app.Provisioning{Invites: &recordingInvites{}, Directory: fake.NewDirectory(), Mailer: &fake.StaffMailer{}, Sealer: &fake.Sealer{}, Secrets: app.Secrets{Hasher: hasher(t)}, WebBase: "https://x.example"}
	if _, err := app.NewProvisioning(good); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*app.Provisioning){
		"no invites":   func(p *app.Provisioning) { p.Invites = nil },
		"no directory": func(p *app.Provisioning) { p.Directory = nil },
		"no sealer":    func(p *app.Provisioning) { p.Sealer = nil },
		"no hasher":    func(p *app.Provisioning) { p.Secrets = app.Secrets{} },
		"http address": func(p *app.Provisioning) { p.WebBase = "http://x.example" },
		"a path":       func(p *app.Provisioning) { p.WebBase = "https://x.example/app" },
	} {
		p := good
		mod(&p)
		if _, err := app.NewProvisioning(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	local := good
	local.WebBase = "http://localhost:3000"
	if _, err := app.NewProvisioning(local); err != nil {
		t.Errorf("localhost over http: %v", err)
	}
}

// With no Mailer (Messaging is not built) the link goes back to the caller and nothing is mailed.
func TestWithNoMailerTheLinkIsReturnedAndOnlyThenShownOnce(t *testing.T) {
	r := newProvRig(t)
	svc, err := app.NewProvisioning(app.Provisioning{
		Invites: r.invites, Directory: r.dir, Sealer: r.sealer,
		Secrets: app.Secrets{Hasher: hasher(t)}, Clock: clock.NewFake(staffStart), WebBase: "https://afyapoa.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	clinic := ids.New()
	got, err := svc.SetUpClinic(operator(), provReq(clinic))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got.Link)
	if err != nil || u.Path != "/c/mercy/staff/accept" || len(u.Query().Get("token")) < 40 {
		t.Fatalf("link = %q, %v", got.Link, err)
	}
	if !got.ExpiresAt.Equal(r.invites.wrote[0].ExpiresAt) {
		t.Errorf("expires %v, stored %v", got.ExpiresAt, r.invites.wrote[0].ExpiresAt)
	}
	// What is stored is a hash that is not the token: the link cannot be recovered from the database.
	if strings.Contains(string(r.invites.wrote[0].TokenHash), u.Query().Get("token")) {
		t.Error("the token is stored in the clear")
	}
	if len(r.mail.Sent) != 0 {
		t.Errorf("%d mails sent with no mailer", len(r.mail.Sent))
	}
	// An owner who has joined needs no link: a zero invitation, nothing written.
	r.invites.hasOwner = true
	if again, err := svc.SetUpClinic(operator(), provReq(clinic)); err != nil || again.Link != "" || len(r.invites.wrote) != 1 {
		t.Errorf("owner joined: %+v, %v, %d written", again, err, len(r.invites.wrote))
	}
}

func TestAFreshLinkForTheFirstOwnerIsMadeWithoutTheAddress(t *testing.T) {
	r := newProvRig(t)
	clinic := ids.New()
	req := app.ReissueRequest{Clinic: clinic, Slug: "mercy", DisplayName: "Mercy Clinic"}
	// Before the clinic's setup wrote an invitation there is nothing to copy the address from.
	if _, err := r.svc.ReissueOwnerInvitation(operator(), req); !errors.Is(err, ports.ErrNoOwnerInvitation) {
		t.Fatalf("no first invitation: %v", err)
	}
	first, err := r.svc.SetUpClinic(operator(), provReq(clinic))
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.svc.ReissueOwnerInvitation(operator(), req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Link == "" || second.Link == first.Link {
		t.Errorf("first %q, second %q: want two different links", first.Link, second.Link)
	}
	u, _ := url.Parse(second.Link)
	if u.Path != "/c/mercy/staff/accept" || len(u.Query().Get("token")) < 40 {
		t.Errorf("link = %q", second.Link)
	}
	re := r.invites.reissued[0]
	if re.Clinic != clinic || re.Role != domain.Owner || len(re.TokenHash) != 32 || re.InvitedBy.IsZero() || !re.ExpiresAt.Equal(second.ExpiresAt) {
		t.Errorf("reissued = %+v", re)
	}
	if len(r.mail.Sent) != 1 { // only the first, from the set-up; a fresh link is the operator's to pass on
		t.Errorf("%d mails sent", len(r.mail.Sent))
	}
	r.invites.hasOwner = true
	if got, err := r.svc.ReissueOwnerInvitation(operator(), req); err != nil || got.Link != "" || len(r.invites.reissued) != 1 {
		t.Errorf("owner joined: %+v, %v", got, err)
	}
}

func TestOnlyThePlatformOperatorReissuesOrReadsTheOwnersState(t *testing.T) {
	r := newProvRig(t)
	clinic := ids.New()
	for name, ctx := range map[string]context.Context{
		"nobody":         context.Background(),
		"a staff member": principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: clinic}),
	} {
		if _, err := r.svc.ReissueOwnerInvitation(ctx, app.ReissueRequest{Clinic: clinic, Slug: "mercy"}); !errors.Is(err, app.ErrNotPlatform) {
			t.Errorf("%s reissued: %v", name, err)
		}
		if _, err := r.svc.OwnerState(ctx, clinic); !errors.Is(err, app.ErrNotPlatform) {
			t.Errorf("%s read the state: %v", name, err)
		}
	}
	if len(r.invites.reissued) != 0 {
		t.Error("a link was made for someone who is not the operator")
	}
	r.invites.state = ports.OwnerState{Status: ports.OwnerJoined}
	if st, err := r.svc.OwnerState(operator(), clinic); err != nil || st.Status != ports.OwnerJoined {
		t.Errorf("state = %+v, %v", st, err)
	}
}
