package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// askedFor is an Authorizer that records what it was asked and refuses what a test says to refuse.
type askedFor struct {
	mu     sync.Mutex
	asked  []authz.Resource
	refuse func(authz.Resource) error
}

func (a *askedFor) Can(_ context.Context, _ authz.Permission, res authz.Resource) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, res)
	if a.refuse != nil {
		return a.refuse(res)
	}
	return nil
}

func (a *askedFor) roles() []domain.Role {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []domain.Role
	for _, r := range a.asked {
		out = append(out, r.TargetRole)
	}
	return out
}

type staffRig struct {
	t       *testing.T
	svc     *app.Staff
	clock   *clock.Fake
	store   *fake.StaffStore
	oidc    *fake.OIDC
	dir     *fake.Directory
	mail    *fake.StaffMailer
	clinics *fake.StaffClinics
	audit   *fake.Audit
	asked   *askedFor
	logs    *bytes.Buffer
	clinic  ids.ID
}

var staffStart = time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)

func newStaffRig(t *testing.T) *staffRig {
	t.Helper()
	r := &staffRig{
		t: t, clock: clock.NewFake(staffStart), store: fake.NewStaffStore(), oidc: fake.NewOIDC(), dir: fake.NewDirectory(),
		mail: &fake.StaffMailer{}, clinics: fake.NewStaffClinics(), audit: &fake.Audit{}, asked: &askedFor{}, logs: &bytes.Buffer{}, clinic: ids.New(),
	}
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true})
	cat := authz.NewCatalogue()
	manage := cat.Define("staff.manage", authz.Rule{Doc: "test", Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}})
	svc, err := app.NewStaff(app.Staff{
		Store: r.store, OIDC: r.oidc, Directory: r.dir, Mailer: r.mail, Clinics: r.clinics,
		Sealer: &fake.Sealer{}, People: fake.People{}, Secrets: app.Secrets{Hasher: hasher(t)},
		Clock: r.clock, Audit: r.audit, Authz: r.asked, Manage: manage,
		Log:     slog.New(slog.NewJSONHandler(r.logs, nil)),
		WebBase: "https://afyapoa.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	return r
}

func (r *staffRig) platform() context.Context {
	return principal.With(context.Background(), principal.Principal{Kind: principal.Platform, ID: ids.New()})
}

func (r *staffRig) claims(sub, email string) domain.Claims {
	return domain.Claims{Subject: sub, Email: email, EmailVerified: true, Name: "Dr " + sub, AuthTime: r.clock.Now(), MFA: true}
}

// signIn runs a whole visit: begin, Keycloak approves with the given claims, the callback.
func (r *staffRig) signIn(c domain.Claims, begin app.BeginLogin) (app.StaffSignedIn, error) {
	r.t.Helper()
	red, err := r.svc.BeginLogin(context.Background(), begin)
	if err != nil {
		return app.StaffSignedIn{}, err
	}
	u, _ := url.Parse(red.URL)
	code := r.oidc.Approve(red.URL, c)
	return r.svc.FinishLogin(context.Background(), app.Callback{Code: code, State: u.Query().Get("state"), StateCookie: red.StateCookie})
}

// inviteLink invites as an owner already signed in, and returns the slug and token from the link.
func (r *staffRig) token() (slug, token string) {
	r.t.Helper()
	m, ok := r.mail.Last()
	if !ok {
		r.t.Fatal("no invitation was sent")
	}
	u, err := url.Parse(m.Link)
	if err != nil {
		r.t.Fatal(err)
	}
	parts := strings.Split(u.Path, "/") // "", c, slug, staff, accept
	return parts[2], u.Query().Get("token")
}

// provisioned makes the clinic's owner invitation the way Tenancy does and returns the link's parts.
func (r *staffRig) provisioned(email string) (slug, token string) {
	r.t.Helper()
	if err := r.svc.ProvisionClinic(r.platform(), app.ProvisionRequest{Clinic: r.clinic, Slug: "mercy", DisplayName: "Mercy Clinic", OwnerEmail: email}); err != nil {
		r.t.Fatal(err)
	}
	return r.token()
}

// owner signs in an owner through an invitation and returns the cookie and the person.
func (r *staffRig) owner(email string) (app.StaffSignedIn, ids.ID) {
	r.t.Helper()
	slug, token := r.provisioned(email)
	in, err := r.signIn(r.claims("sub-"+email, email), app.BeginLogin{Slug: slug, InviteToken: token})
	if err != nil {
		r.t.Fatal(err)
	}
	for _, u := range r.store.Users() {
		if u.Subject == "sub-"+email {
			return in, u.ID
		}
	}
	r.t.Fatal("the owner was not created")
	return in, ids.ID{}
}

func (r *staffRig) auth(cookie string, a app.Activity) (context.Context, app.StaffView, error) {
	return r.svc.Authenticate(context.Background(), cookie, a)
}

func TestAnOwnerIsInvitedAcceptsAndWorksInTheirClinic(t *testing.T) {
	r := newStaffRig(t)
	in, user := r.owner("Owner@Mercy.example")
	if in.NeedsClinic || in.Cookie == "" {
		t.Fatalf("sign-in = %+v", in)
	}
	m, _ := r.mail.Last()
	if m.To != "owner@mercy.example" || m.Role != domain.Owner || m.ClinicName != "Mercy Clinic" || !strings.HasPrefix(m.Link, "https://afyapoa.example/c/mercy/staff/accept?token=") {
		t.Errorf("the invitation = %+v", m)
	}
	if r.dir.Organisations[r.clinic] != "mercy" {
		t.Error("the clinic's Keycloak organisation was not made")
	}

	ctx, view, err := r.auth(in.Cookie, app.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	if view.User != user || view.Active != r.clinic || !slices(view.Roles, domain.Owner) || view.NeedsClinic || view.MFAAt.IsZero() {
		t.Errorf("view = %+v", view)
	}
	if c, ok := tenant.From(ctx); !ok || c != r.clinic {
		t.Errorf("the request's clinic = %v, %v; row-level security follows it", c, ok)
	}
	a, ok := authz.From(ctx)
	if !ok || a.Kind != principal.Staff || a.ID != user || a.Clinic != r.clinic || !a.MFAAt.Equal(staffStart) || len(a.Roles) != 1 {
		t.Errorf("actor = %+v", a)
	}
	if p, _ := principal.From(ctx); p.Kind != principal.Staff || p.Clinic != r.clinic || p.Role != "owner" || p.SessionID.IsZero() {
		t.Errorf("principal = %+v", p)
	}
	if r.audit.Count(ports.FactStaffJoined) != 1 || r.audit.Count(ports.FactStaffLoginSucceeded) != 1 {
		t.Errorf("trail: joined %d, login %d", r.audit.Count(ports.FactStaffJoined), r.audit.Count(ports.FactStaffLoginSucceeded))
	}
	for _, row := range r.audit.Rows() {
		if row.Clinic != r.clinic || row.ActorKind != principal.Staff {
			t.Errorf("entry %+v is not the person's, in the clinic", row)
		}
	}
}

func slices(roles []domain.Role, r domain.Role) bool {
	for _, x := range roles {
		if x == r {
			return true
		}
	}
	return false
}

func TestAnInvitationWorksOnce(t *testing.T) {
	r := newStaffRig(t)
	slug, token := r.provisioned("owner@mercy.example")
	if _, err := r.signIn(r.claims("sub-1", "owner@mercy.example"), app.BeginLogin{Slug: slug, InviteToken: token}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.signIn(r.claims("sub-2", "owner@mercy.example"), app.BeginLogin{Slug: slug, InviteToken: token}); !errors.Is(err, app.ErrInvitationInvalid) {
		t.Errorf("the link used a second time: %v", err)
	}
	if n := len(r.store.Users()); n != 1 {
		t.Errorf("%d people after a refused second use", n)
	}
}

func TestTwoPeopleRacingForOneInvitationLeaveOne(t *testing.T) {
	r := newStaffRig(t)
	slug, token := r.provisioned("owner@mercy.example")
	type visit struct {
		red  app.Redirect
		code string
	}
	var visits []visit
	for _, sub := range []string{"sub-a", "sub-b"} {
		red, err := r.svc.BeginLogin(context.Background(), app.BeginLogin{Slug: slug, InviteToken: token})
		if err != nil {
			t.Fatal(err)
		}
		visits = append(visits, visit{red, r.oidc.Approve(red.URL, r.claims(sub, "owner@mercy.example"))})
	}
	var wg sync.WaitGroup
	results := make([]error, len(visits))
	for i, v := range visits {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, _ := url.Parse(v.red.URL)
			_, results[i] = r.svc.FinishLogin(context.Background(), app.Callback{Code: v.code, State: u.Query().Get("state"), StateCookie: v.red.StateCookie})
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		if err == nil {
			won++
		} else if !errors.Is(err, app.ErrInvitationInvalid) {
			t.Errorf("the loser got %v", err)
		}
	}
	if won != 1 || len(r.store.Users()) != 1 {
		t.Errorf("%d won and %d people exist, want 1 and 1", won, len(r.store.Users()))
	}
}

func TestAnInvitationForAnotherAddressOrAnUnverifiedOneDoesNotWork(t *testing.T) {
	r := newStaffRig(t)
	slug, token := r.provisioned("owner@mercy.example")
	other := r.claims("sub-x", "someone.else@mercy.example")
	if _, err := r.signIn(other, app.BeginLogin{Slug: slug, InviteToken: token}); !errors.Is(err, app.ErrInvitationInvalid) {
		t.Errorf("another address: %v", err)
	}
	unverified := r.claims("sub-y", "owner@mercy.example")
	unverified.EmailVerified = false
	if _, err := r.signIn(unverified, app.BeginLogin{Slug: slug, InviteToken: token}); !errors.Is(err, app.ErrInvitationInvalid) {
		t.Errorf("an unverified address: %v", err)
	}
	if len(r.store.Users()) != 0 {
		t.Error("a refused invitation made a person")
	}
	// The link is still good for the right person afterwards: a refusal does not use it up.
	if _, err := r.signIn(r.claims("sub-z", "OWNER@mercy.example"), app.BeginLogin{Slug: slug, InviteToken: token}); err != nil {
		t.Errorf("the right person after two refusals: %v", err)
	}
}

func TestAnInvitationLinkThatCannotBeUsedIsOneAnswer(t *testing.T) {
	r := newStaffRig(t)
	slug, token := r.provisioned("owner@mercy.example")
	for name, b := range map[string]app.BeginLogin{
		"wrong token": {Slug: slug, InviteToken: token + "x"},
		"wrong slug":  {Slug: "elsewhere", InviteToken: token},
		"no token":    {Slug: slug},
		"no slug":     {InviteToken: token},
		"huge token":  {Slug: slug, InviteToken: strings.Repeat("a", 5000)},
	} {
		if _, err := r.svc.BeginLogin(context.Background(), b); !errors.Is(err, app.ErrInvitationInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r.clock.Advance(7*24*time.Hour + time.Second)
	if _, err := r.svc.BeginLogin(context.Background(), app.BeginLogin{Slug: slug, InviteToken: token}); !errors.Is(err, app.ErrInvitationInvalid) {
		t.Errorf("after seven days: %v", err)
	}
}

func TestACallbackThatDidNotStartHereOrWasUsedIsRefused(t *testing.T) {
	r := newStaffRig(t)
	r.owner("owner@mercy.example")
	c := r.claims("sub-owner@mercy.example", "owner@mercy.example")

	red, _ := r.svc.BeginLogin(context.Background(), app.BeginLogin{})
	u, _ := url.Parse(red.URL)
	state := u.Query().Get("state")
	code := r.oidc.Approve(red.URL, c)
	cb := app.Callback{Code: code, State: state, StateCookie: red.StateCookie}

	for name, bad := range map[string]app.Callback{
		"another browser (no cookie)":    {Code: code, State: state},
		"a cookie that is not the state": {Code: code, State: state, StateCookie: "x"},
		"no code":                        {State: state, StateCookie: red.StateCookie},
		"a state nobody made":            {Code: code, State: "nobody", StateCookie: "nobody"},
	} {
		if _, err := r.svc.FinishLogin(context.Background(), bad); !errors.Is(err, app.ErrLoginRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := r.svc.FinishLogin(context.Background(), cb); err != nil {
		t.Fatalf("the real callback after the refused ones: %v", err)
	}
	if _, err := r.svc.FinishLogin(context.Background(), cb); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("the same callback again: %v", err)
	}

	slow, _ := r.svc.BeginLogin(context.Background(), app.BeginLogin{})
	us, _ := url.Parse(slow.URL)
	slowCode := r.oidc.Approve(slow.URL, c)
	r.clock.Advance(11 * time.Minute)
	if _, err := r.svc.FinishLogin(context.Background(), app.Callback{Code: slowCode, State: us.Query().Get("state"), StateCookie: slow.StateCookie}); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("a visit that took eleven minutes: %v", err)
	}
}

func TestOnlyAVerifiedSecondFactorAndAKnownActivePersonGetIn(t *testing.T) {
	r := newStaffRig(t)
	in, owner := r.owner("owner@mercy.example")
	_ = in
	good := r.claims("sub-owner@mercy.example", "owner@mercy.example")

	noMFA := good
	noMFA.MFA = false
	noTime := good
	noTime.AuthTime = time.Time{}
	future := good
	future.AuthTime = r.clock.Now().Add(time.Hour)
	stranger := r.claims("sub-stranger", "stranger@elsewhere.example")
	for name, c := range map[string]domain.Claims{"no second factor": noMFA, "no authentication time": noTime, "a time in the future": future, "a person nobody invited": stranger} {
		if _, err := r.signIn(c, app.BeginLogin{}); !errors.Is(err, app.ErrLoginRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	noEmail := good
	noEmail.Email = "not an address"
	if _, err := r.signIn(noEmail, app.BeginLogin{}); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("a bad address: %v", err)
	}
	if _, err := r.signIn(good, app.BeginLogin{}); err != nil {
		t.Errorf("the owner again: %v", err)
	}

	// A deactivated person is refused whatever Keycloak says.
	r.store.AddUser(domain.StaffUser{ID: owner, Subject: "sub-owner@mercy.example", DisplayName: "x", Status: domain.StaffDeactivate}, "e", nil, r.clinic, domain.Owner)
	if _, err := r.signIn(good, app.BeginLogin{}); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("a deactivated person: %v", err)
	}
	if strings.Contains(r.logs.String(), "owner@mercy.example") {
		t.Error("an address is in the log")
	}
}

func TestACookieStopsWorkingWhenItShouldAndOnlyAnActionKeepsItAlive(t *testing.T) {
	r := newStaffRig(t)
	in, _ := r.owner("owner@mercy.example")

	if _, _, err := r.auth("", app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("no cookie: %v", err)
	}
	if _, _, err := r.auth("not-a-cookie", app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("a cookie nobody made: %v", err)
	}
	if _, _, err := r.auth(strings.Repeat("x", 500), app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("a huge cookie: %v", err)
	}

	// Twenty-five minutes of background polling does not keep it alive; one action does.
	r.clock.Advance(25 * time.Minute)
	if _, _, err := r.auth(in.Cookie, app.Background); err != nil {
		t.Fatal(err)
	}
	r.clock.Advance(10 * time.Minute)
	if _, _, err := r.auth(in.Cookie, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("35 minutes after the last action: %v", err)
	}

	again, _ := r.signIn(r.claims("sub-owner@mercy.example", "owner@mercy.example"), app.BeginLogin{})
	for range 40 { // an action every 20 minutes keeps it for hours
		r.clock.Advance(20 * time.Minute)
		if _, _, err := r.auth(again.Cookie, app.UserAction); err != nil {
			break
		}
	}
	if _, _, err := r.auth(again.Cookie, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("after the ten-hour limit, however busy: %v", err)
	}
}

func TestARemovedRoleOrAClosedClinicOrADeactivatedPersonStopsAtOnce(t *testing.T) {
	r := newStaffRig(t)
	in, user := r.owner("owner@mercy.example")

	// Sealed (archived): only the owner works there, so a clinic with a nurse's session has none.
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true, OwnerOnly: true})
	if _, view, err := r.auth(in.Cookie, app.UserAction); err != nil || view.Active != r.clinic {
		t.Errorf("the owner in a sealed clinic: %+v, %v", view, err)
	}
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic"}) // gone
	_, view, err := r.auth(in.Cookie, app.UserAction)
	if err != nil || !view.Active.IsZero() || len(view.Clinics) != 0 {
		t.Errorf("a clinic that is gone: %+v, %v", view, err)
	}
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true})

	// Tenancy cannot be read: that is an error, never "closed".
	r.clinics.Fail = errors.New("tenancy is down")
	if _, _, err := r.auth(in.Cookie, app.UserAction); err == nil || errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("an outage of Tenancy: %v", err)
	}
	r.clinics.Fail = nil

	r.store.AddUser(domain.StaffUser{ID: user, Subject: "sub-owner@mercy.example", DisplayName: "x", Status: domain.StaffDeactivate}, "e", nil, r.clinic, domain.Owner)
	if _, _, err := r.auth(in.Cookie, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("a deactivated person's cookie: %v", err)
	}
}

// team is a clinic with an owner and two more people, all signed in.
type team struct {
	r                     *staffRig
	owner, admin, nurse   ids.ID
	ownerCtx, adminCtx    context.Context
	ownerCk, adminCk, nCk string
}

func newTeam(t *testing.T) *team {
	t.Helper()
	r := newStaffRig(t)
	tm := &team{r: r}
	var in app.StaffSignedIn
	in, tm.owner = r.owner("owner@mercy.example")
	tm.ownerCk = in.Cookie
	tm.ownerCtx, _, _ = r.auth(in.Cookie, app.UserAction)

	join := func(email string, role domain.Role) (string, ids.ID) {
		t.Helper()
		if _, err := r.svc.Invite(tm.ownerCtx, app.InviteStaff{Email: email, Role: role}); err != nil {
			t.Fatal(err)
		}
		slug, token := r.token()
		got, err := r.signIn(r.claims("sub-"+email, email), app.BeginLogin{Slug: slug, InviteToken: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range r.store.Users() {
			if u.Subject == "sub-"+email {
				return got.Cookie, u.ID
			}
		}
		t.Fatal("not created")
		return "", ids.ID{}
	}
	tm.adminCk, tm.admin = join("admin@mercy.example", domain.Admin)
	tm.adminCtx, _, _ = r.auth(tm.adminCk, app.UserAction)
	tm.nCk, tm.nurse = join("nurse@mercy.example", domain.Nurse)
	return tm
}

func TestInvitingAsksForTheRoleBeingGivenAndStoresNothingWhenRefused(t *testing.T) {
	tm := newTeam(t)
	r := tm.r
	r.asked.asked = nil
	if _, err := r.svc.Invite(tm.ownerCtx, app.InviteStaff{Email: " New@Mercy.example ", Role: domain.Doctor}); err != nil {
		t.Fatal(err)
	}
	if got := r.asked.roles(); len(got) != 1 || got[0] != domain.Doctor {
		t.Errorf("Can was asked about roles %v", got)
	}
	m, _ := r.mail.Last()
	if m.To != "new@mercy.example" || m.Role != domain.Doctor {
		t.Errorf("sent %+v", m)
	}

	deny := errors.New("denied")
	r.asked.refuse = func(res authz.Resource) error {
		if res.TargetRole == domain.Owner {
			return deny
		}
		return nil
	}
	before := len(r.mail.Sent)
	if _, err := r.svc.Invite(tm.adminCtx, app.InviteStaff{Email: "boss@mercy.example", Role: domain.Owner}); !errors.Is(err, deny) {
		t.Errorf("an admin inviting an owner: %v", err)
	}
	if len(r.mail.Sent) != before {
		t.Error("an invitation was sent after Can refused")
	}
	for name, in := range map[string]app.InviteStaff{
		"a role nobody has": {Email: "a@b.com", Role: "boss"}, "a bad address": {Email: "nonsense", Role: domain.Nurse},
	} {
		if _, err := r.svc.Invite(tm.ownerCtx, in); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := r.svc.Invite(context.Background(), app.InviteStaff{Email: "a@b.com", Role: domain.Nurse}); !errors.Is(err, app.ErrNotStaff) {
		t.Errorf("with nobody signed in: %v", err)
	}
	r.asked.refuse = nil
	r.mail.Fail = errors.New("messaging is down")
	if _, err := r.svc.Invite(tm.ownerCtx, app.InviteStaff{Email: "late@mercy.example", Role: domain.Nurse}); err == nil || !strings.Contains(err.Error(), "could not be sent") {
		t.Errorf("a mailer that is down: %v", err)
	}
}

func TestTheTeamIsListedWithItsAddresses(t *testing.T) {
	tm := newTeam(t)
	got, err := tm.r.svc.Team(tm.ownerCtx)
	if err != nil || len(got) != 3 {
		t.Fatalf("Team = %+v, %v", got, err)
	}
	seen := map[string]bool{}
	for _, m := range got {
		seen[m.Email] = true
	}
	for _, e := range []string{"owner@mercy.example", "admin@mercy.example", "nurse@mercy.example"} {
		if !seen[e] {
			t.Errorf("%s is missing from %+v", e, got)
		}
	}
}

func TestChangingRolesAsksAboutEveryRoleTouchedEndsTheirSessionsAndKeepsAnOwner(t *testing.T) {
	tm := newTeam(t)
	r := tm.r

	r.asked.asked = nil
	// Nurse becomes nurse and doctor, with the nurse switch on: touches doctor and the nurse switch.
	if err := r.svc.SetRoles(tm.adminCtx, tm.nurse, domain.RoleChange{Roles: []domain.Role{domain.Nurse, domain.Doctor}, ClinicalAccess: true}); err != nil {
		t.Fatal(err)
	}
	asked := r.asked.roles()
	if !slices(asked, domain.Doctor) || !slices(asked, domain.Nurse) || slices(asked, domain.Owner) || slices(asked, domain.Admin) {
		t.Errorf("Can was asked about %v", asked)
	}
	if _, _, err := r.auth(tm.nCk, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("the nurse's old cookie after a role change: %v", err)
	}
	if got, ok := r.store.Ended(sessionOf(r, tm.nurse)); !ok || got != domain.StaffRoleChanged {
		t.Errorf("the nurse's session: ended %v, %v", got, ok)
	}
	if r.audit.Count(ports.FactStaffRolesChanged) != 1 || r.audit.Count(ports.FactStaffSessionRevoked) != 1 {
		t.Errorf("trail: roles %d, revoked %d", r.audit.Count(ports.FactStaffRolesChanged), r.audit.Count(ports.FactStaffSessionRevoked))
	}

	// A refused role stops the whole change.
	r.asked.refuse = func(res authz.Resource) error {
		if res.TargetRole == domain.Admin {
			return errors.New("denied")
		}
		return nil
	}
	err := r.svc.SetRoles(tm.adminCtx, tm.nurse, domain.RoleChange{Roles: []domain.Role{domain.Nurse, domain.Doctor, domain.Admin}, ClinicalAccess: true})
	if err == nil {
		t.Error("a change Can refused went through")
	}
	r.asked.refuse = nil

	// The only owner cannot be demoted or removed, by anyone, themselves included.
	for name, change := range map[string]domain.RoleChange{"removed": {}, "demoted": {Roles: []domain.Role{domain.Admin}}} {
		if err := r.svc.SetRoles(tm.ownerCtx, tm.owner, change); !errors.Is(err, domain.ErrLastOwner) {
			t.Errorf("the last owner %s: %v", name, err)
		}
	}
	if err := r.svc.SetRoles(tm.ownerCtx, tm.admin, domain.RoleChange{Roles: []domain.Role{domain.Owner, domain.Admin}}); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.SetRoles(tm.ownerCtx, tm.owner, domain.RoleChange{Roles: []domain.Role{domain.Doctor}}); err != nil {
		t.Errorf("an owner stepping down when another exists: %v", err)
	}
	if err := r.svc.SetRoles(tm.ownerCtx, ids.New(), domain.RoleChange{}); !errors.Is(err, app.ErrNotMember) {
		t.Errorf("someone who is not on the team: %v", err)
	}
	if err := r.svc.SetRoles(tm.ownerCtx, tm.nurse, domain.RoleChange{Roles: []domain.Role{domain.Doctor}, ClinicalAccess: true}); !errors.Is(err, domain.ErrBadRoles) {
		t.Errorf("a nurse switch on a doctor: %v", err)
	}
}

func sessionOf(r *staffRig, user ids.ID) ids.ID {
	for _, s := range r.store.Sessions() {
		if s.UserID == user {
			return s.ID
		}
	}
	return ids.ID{}
}

func TestRemovingTheLastClinicDeactivatesThePersonAndTheirKeycloakAccount(t *testing.T) {
	tm := newTeam(t)
	r := tm.r
	if err := r.svc.SetRoles(tm.ownerCtx, tm.nurse, domain.RoleChange{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.auth(tm.nCk, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("a removed person's cookie: %v", err)
	}
	if r.audit.Count(ports.FactStaffRemoved) != 1 {
		t.Error("the removal is not on the trail")
	}
	if enabled, ok := r.dir.Enabled["sub-nurse@mercy.example"]; !ok || enabled {
		t.Errorf("Keycloak account enabled = %v (asked %v)", enabled, ok)
	}
	for _, u := range r.store.Users() {
		if u.ID == tm.nurse && u.Status != domain.StaffDeactivate {
			t.Errorf("status = %s", u.Status)
		}
	}
	// Signing in again is refused whatever Keycloak says.
	if _, err := r.signIn(r.claims("sub-nurse@mercy.example", "nurse@mercy.example"), app.BeginLogin{}); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("sign-in after removal: %v", err)
	}
	// A Keycloak that is down does not undo it.
	r.dir.Fail = errors.New("down")
	if err := r.svc.SetRoles(tm.ownerCtx, tm.admin, domain.RoleChange{}); err != nil {
		t.Errorf("removal with Keycloak down: %v", err)
	}
	if !strings.Contains(r.logs.String(), "disable the Keycloak account") {
		t.Error("the Keycloak failure was not logged")
	}
}

func TestRevokingSessionsEndsThemAtThisClinicOnly(t *testing.T) {
	tm := newTeam(t)
	r := tm.r
	if err := r.svc.RevokeSessions(tm.ownerCtx, tm.nurse); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.auth(tm.nCk, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("the nurse after revoke: %v", err)
	}
	if why, _ := r.store.Ended(sessionOf(r, tm.nurse)); why != domain.StaffRevokedByAdmin {
		t.Errorf("reason %s", why)
	}
	if _, _, err := r.auth(tm.adminCk, app.UserAction); err != nil {
		t.Errorf("another person's session: %v", err)
	}
	if err := r.svc.RevokeSessions(tm.ownerCtx, ids.New()); !errors.Is(err, app.ErrNotMember) {
		t.Errorf("a stranger: %v", err)
	}
}

func TestAPersonAtTwoClinicsChoosesOneAndCannotChooseAnother(t *testing.T) {
	tm := newTeam(t)
	r := tm.r
	other := ids.New()
	r.clinics.Set(other, ports.StaffClinic{Slug: "other", Name: "Other Clinic", Open: true})
	third := ids.New()
	r.clinics.Set(third, ports.StaffClinic{Slug: "third", Name: "Third", Open: true})

	// The nurse also works at "other" (added directly: the team page of that clinic is not under test).
	r.store.AddUser(domain.StaffUser{ID: tm.nurse, Subject: "sub-nurse@mercy.example", DisplayName: "Nurse", Status: domain.StaffActive}, "nurse@mercy.example", nil, other, domain.Doctor)

	got, err := r.signIn(r.claims("sub-nurse@mercy.example", "nurse@mercy.example"), app.BeginLogin{})
	if err != nil || !got.NeedsClinic {
		t.Fatalf("sign-in = %+v, %v; a person at two clinics must choose", got, err)
	}
	ctx, view, err := r.auth(got.Cookie, app.UserAction)
	if err != nil || !view.NeedsClinic || len(view.Clinics) != 2 || !view.Active.IsZero() {
		t.Fatalf("view = %+v, %v", view, err)
	}
	if _, ok := tenant.From(ctx); ok {
		t.Error("a clinic was set before the person chose")
	}
	if _, ok := authz.From(ctx); ok {
		t.Error("an actor was built before the person chose a clinic")
	}
	if err := r.svc.ChooseClinic(ctx, third); !errors.Is(err, app.ErrNotMember) {
		t.Errorf("a clinic they do not work at: %v", err)
	}
	before := r.audit.Count(ports.FactStaffLoginSucceeded)
	if err := r.svc.ChooseClinic(ctx, other); err != nil {
		t.Fatal(err)
	}
	if r.audit.Count(ports.FactStaffLoginSucceeded) != before+1 {
		t.Error("choosing a clinic is not on the clinic's trail")
	}
	ctx2, view2, err := r.auth(got.Cookie, app.UserAction)
	if err != nil || view2.Active != other || !slices(view2.Roles, domain.Doctor) {
		t.Fatalf("after choosing: %+v, %v", view2, err)
	}
	if a, _ := authz.From(ctx2); a.Clinic != other || slices(a.Roles, domain.Nurse) {
		t.Errorf("the actor carries roles of the other clinic: %+v", a)
	}
	r.clinics.Set(other, ports.StaffClinic{Slug: "other", Name: "Other Clinic", Open: true, OwnerOnly: true})
	if err := r.svc.ChooseClinic(ctx, other); !errors.Is(err, app.ErrClinicClosed) {
		t.Errorf("a sealed clinic for a non-owner: %v", err)
	}
	if err := r.svc.ChooseClinic(context.Background(), other); !errors.Is(err, app.ErrNotStaff) {
		t.Errorf("with nobody signed in: %v", err)
	}
}

func TestSigningOutEndsTheSessionAndPointsAtKeycloak(t *testing.T) {
	tm := newTeam(t)
	r := tm.r
	ctx, _, _ := r.auth(tm.nCk, app.UserAction)
	next, err := r.svc.SignOut(ctx, "https://afyapoa.example/")
	if err != nil || !strings.Contains(next, "keycloak.test/logout") {
		t.Errorf("SignOut = %q, %v", next, err)
	}
	if _, _, err := r.auth(tm.nCk, app.UserAction); !errors.Is(err, app.ErrNoStaffSession) {
		t.Errorf("after sign-out: %v", err)
	}
	if why, _ := r.store.Ended(sessionOf(r, tm.nurse)); why != domain.StaffSignedOut {
		t.Errorf("reason %s", why)
	}
	if _, err := r.svc.SignOut(context.Background(), "/"); !errors.Is(err, app.ErrNotStaff) {
		t.Errorf("nobody signed in: %v", err)
	}
}

func TestProvisioningNeedsThePlatformAndIsRepeatable(t *testing.T) {
	r := newStaffRig(t)
	req := app.ProvisionRequest{Clinic: r.clinic, Slug: "mercy", DisplayName: "Mercy Clinic", OwnerEmail: "owner@mercy.example"}
	for name, ctx := range map[string]context.Context{
		"nobody":                          context.Background(),
		"staff":                           principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New(), Clinic: r.clinic}),
		"a platform principal with no id": principal.With(context.Background(), principal.Principal{Kind: principal.Platform}),
	} {
		if err := r.svc.ProvisionClinic(ctx, req); !errors.Is(err, app.ErrNotPlatform) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(r.mail.Sent) != 0 || len(r.dir.Organisations) != 0 {
		t.Error("a refused call did something")
	}
	bad := req
	bad.OwnerEmail = "nonsense"
	if err := r.svc.ProvisionClinic(r.platform(), bad); !errors.Is(err, domain.ErrBadEmail) {
		t.Errorf("a bad owner address: %v", err)
	}

	r.dir.Fail = errors.New("keycloak is down")
	if err := r.svc.ProvisionClinic(r.platform(), req); err == nil || len(r.mail.Sent) != 0 {
		t.Errorf("Keycloak down: %v, %d sent", err, len(r.mail.Sent))
	}
	r.dir.Fail = nil
	if err := r.svc.ProvisionClinic(r.platform(), req); err != nil {
		t.Fatal(err)
	}
	if len(r.mail.Sent) != 1 || r.mail.Sent[0].Role != domain.Owner {
		t.Fatalf("sent %+v", r.mail.Sent)
	}
	// Before the owner joins, a retry sends a fresh link; after, it does nothing.
	if err := r.svc.ProvisionClinic(r.platform(), req); err != nil || len(r.mail.Sent) != 2 {
		t.Errorf("retry before the owner joined: %v, %d sent", err, len(r.mail.Sent))
	}
	slug, token := r.token()
	if _, err := r.signIn(r.claims("sub-o", "owner@mercy.example"), app.BeginLogin{Slug: slug, InviteToken: token}); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.ProvisionClinic(r.platform(), req); err != nil || len(r.mail.Sent) != 2 {
		t.Errorf("retry after the owner joined: %v, %d sent", err, len(r.mail.Sent))
	}
}

func TestStaffSignInIsNotBuiltWithoutItsNeighbours(t *testing.T) {
	good := newStaffRig(t)
	_ = good
	cat := authz.NewCatalogue()
	manage := cat.Define("staff.manage", authz.Rule{Doc: "test", Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}})
	base := func() app.Staff {
		return app.Staff{
			Store: fake.NewStaffStore(), OIDC: fake.NewOIDC(), Directory: fake.NewDirectory(), Mailer: &fake.StaffMailer{}, Clinics: fake.NewStaffClinics(),
			Sealer: &fake.Sealer{}, People: fake.People{}, Secrets: app.Secrets{Hasher: hasher(t)}, Audit: &fake.Audit{}, Authz: &askedFor{}, Manage: manage,
			WebBase: "https://afyapoa.example",
		}
	}
	if _, err := app.NewStaff(base()); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*app.Staff){
		"no store":      func(s *app.Staff) { s.Store = nil },
		"no oidc":       func(s *app.Staff) { s.OIDC = nil },
		"no directory":  func(s *app.Staff) { s.Directory = nil },
		"no mailer":     func(s *app.Staff) { s.Mailer = nil },
		"no clinics":    func(s *app.Staff) { s.Clinics = nil },
		"no sealer":     func(s *app.Staff) { s.Sealer = nil },
		"no people":     func(s *app.Staff) { s.People = nil },
		"no hasher":     func(s *app.Staff) { s.Secrets = app.Secrets{} },
		"no audit":      func(s *app.Staff) { s.Audit = nil },
		"no authz":      func(s *app.Staff) { s.Authz = nil },
		"no permission": func(s *app.Staff) { s.Manage = authz.Permission{} },
		"plain http":    func(s *app.Staff) { s.WebBase = "http://afyapoa.example" },
		"a path":        func(s *app.Staff) { s.WebBase = "https://afyapoa.example/app" },
	} {
		s := base()
		mod(&s)
		if _, err := app.NewStaff(s); err == nil {
			t.Errorf("%s: built anyway", name)
		}
	}
	local := base()
	local.WebBase = "http://localhost:3000"
	if _, err := app.NewStaff(local); err != nil {
		t.Errorf("localhost over http: %v", err)
	}
}

func TestSigningInAgainAtOnlyOneClinicEntersItAndIsOnItsTrail(t *testing.T) {
	r := newStaffRig(t)
	r.owner("owner@mercy.example")
	before := r.audit.Count(ports.FactStaffLoginSucceeded)
	in, err := r.signIn(r.claims("sub-owner@mercy.example", "owner@mercy.example"), app.BeginLogin{})
	if err != nil || in.NeedsClinic {
		t.Fatalf("sign-in = %+v, %v", in, err)
	}
	if got := r.audit.Count(ports.FactStaffLoginSucceeded); got != before+1 {
		t.Errorf("sign-ins on the trail: %d, want %d", got, before+1)
	}
	last := r.audit.Rows()[len(r.audit.Rows())-1]
	if last.Fact != ports.FactStaffLoginSucceeded || last.Clinic != r.clinic || last.ActorKind != principal.Staff || last.Session.IsZero() {
		t.Errorf("the entry = %+v", last)
	}
	if _, view, err := r.auth(in.Cookie, app.UserAction); err != nil || view.Active != r.clinic {
		t.Errorf("view = %+v, %v", view, err)
	}

	// A sealed clinic is open to its owner only: a person who is not one is left to choose, and nothing
	// is recorded for a clinic they did not enter.
	tm := newTeam(t)
	tm.r.clinics.Set(tm.r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true, OwnerOnly: true})
	n := tm.r.audit.Count(ports.FactStaffLoginSucceeded)
	in, err = tm.r.signIn(tm.r.claims("sub-nurse@mercy.example", "nurse@mercy.example"), app.BeginLogin{})
	if err != nil || !in.NeedsClinic {
		t.Errorf("a nurse at a sealed clinic: %+v, %v", in, err)
	}
	if tm.r.audit.Count(ports.FactStaffLoginSucceeded) != n {
		t.Error("a sign-in that entered no clinic is on a clinic's trail")
	}
}

func TestARestrictedClinicsTeamCannotGrowButAccessCanStillBeTakenAwayAndSessionsEnded(t *testing.T) {
	tm := newTeam(t)
	r := tm.r
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true, Locked: true, Banner: "READ_ONLY"})
	sent := len(r.mail.Sent)

	if _, err := r.svc.Invite(tm.ownerCtx, app.InviteStaff{Email: "late@mercy.example", Role: domain.Nurse}); !errors.Is(err, app.ErrClinicLocked) {
		t.Errorf("inviting: %v", err)
	}
	if len(r.mail.Sent) != sent {
		t.Error("an invitation was sent from a restricted clinic")
	}
	// Giving someone a role is refused; taking every role away is not, and ending a session never is.
	if err := r.svc.SetRoles(tm.ownerCtx, tm.nurse, domain.RoleChange{Roles: []domain.Role{domain.Nurse, domain.Doctor}, ClinicalAccess: true}); !errors.Is(err, app.ErrClinicLocked) {
		t.Errorf("adding a role: %v", err)
	}
	if err := r.svc.SetRoles(tm.ownerCtx, tm.nurse, domain.RoleChange{}); err != nil {
		t.Errorf("taking a person's access away from a restricted clinic: %v", err)
	}
	if err := r.svc.RevokeSessions(tm.ownerCtx, tm.admin); err != nil {
		t.Errorf("ending sessions in a restricted clinic: %v", err)
	}

	// Lifted, the same calls work again.
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true})
	if _, err := r.svc.Invite(tm.ownerCtx, app.InviteStaff{Email: "late@mercy.example", Role: domain.Nurse}); err != nil {
		t.Errorf("inviting after the restriction is lifted: %v", err)
	}
}

func TestTheBannerOfEachClinicReachesThePersonsOwnView(t *testing.T) {
	r := newStaffRig(t)
	in, _ := r.owner("owner@mercy.example")
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true, Banner: "PAST_DUE"})
	_, view, err := r.auth(in.Cookie, app.UserAction)
	if err != nil || len(view.Clinics) != 1 || view.Clinics[0].Banner != "PAST_DUE" {
		t.Fatalf("%+v, %v", view, err)
	}
	r.clinics.Set(r.clinic, ports.StaffClinic{Slug: "mercy", Name: "Mercy Clinic", Open: true})
	if _, view, _ = r.auth(in.Cookie, app.UserAction); view.Clinics[0].Banner != "" {
		t.Errorf("a banner that was lifted is still shown: %q", view.Clinics[0].Banner)
	}
}
