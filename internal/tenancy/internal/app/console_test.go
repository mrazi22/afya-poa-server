package app_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// consoleRig is a console over fakes with one active operator.
type consoleRig struct {
	*rig
	cs     *fake.ConsoleStore
	oidc   *fake.OIDC
	facts  *fake.Facts
	reader *fake.Reader
	c      *app.Console
	op     domain.Operator
}

const opSubject = "kc-operator-1"

func newConsoleRig(t *testing.T) *consoleRig {
	t.Helper()
	base := newRig(t)
	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{7}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	r := &consoleRig{rig: base, cs: fake.NewConsoleStore(), oidc: &fake.OIDC{Issuer: "https://kc.example/realms/platform"},
		facts: &fake.Facts{}, reader: &fake.Reader{Details: map[ids.ID]domain.ClinicDetail{}}}
	r.c, err = app.NewConsole(&app.Console{
		Store: r.cs, Reader: r.reader, OIDC: r.oidc, Facts: r.facts, Secrets: app.Secrets{Hasher: hasher},
		Prov: base.prov, Live: base.live, Bill: base.bill, Content: base.ct, Exit: base.exit, Clock: base.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.op = domain.Operator{ID: ids.New(), Subject: opSubject, DisplayName: "Old name", Status: domain.OperatorActive, CreatedAt: base.clock.Now()}
	if err := r.cs.AddOperator(context.Background(), r.op); err != nil {
		t.Fatal(err)
	}
	return r
}

// claims is what Keycloak says about the operator who has just signed in with a second factor.
func (r *consoleRig) claims() domain.Claims {
	return domain.Claims{Subject: opSubject, Name: "Dr Operator", AuthTime: r.clock.Now(), MFA: true}
}

// signIn runs the whole visit and returns the cookie.
func (r *consoleRig) signIn(t *testing.T) string {
	t.Helper()
	red, err := r.c.BeginLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.oidc.Next, r.oidc.Err = r.claims(), nil
	in, err := r.c.FinishLogin(context.Background(), app.Callback{Code: "code", State: red.StateCookie, StateCookie: red.StateCookie})
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	return in.Cookie
}

// session authenticates a cookie and returns the context of the signed-in operator.
func (r *consoleRig) session(t *testing.T, cookie string) context.Context {
	t.Helper()
	ctx, _, err := r.c.Authenticate(context.Background(), cookie, app.UserAction)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	return ctx
}

func TestTheOperatorSignsInWithASecondFactorAndIsOnTheTrail(t *testing.T) {
	r := newConsoleRig(t)
	red, err := r.c.BeginLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(red.URL, "code_challenge=") || red.StateCookie == "" || !red.Expires.After(r.clock.Now()) {
		t.Fatalf("redirect: %+v", red)
	}
	if r.cs.Logins() != 1 {
		t.Fatalf("%d visits kept, want 1", r.cs.Logins())
	}
	r.oidc.Next = r.claims()
	in, err := r.c.FinishLogin(context.Background(), app.Callback{Code: "c", State: red.StateCookie, StateCookie: red.StateCookie})
	if err != nil || in.Cookie == "" || in.ExpiresAt != r.clock.Now().Add(domain.ConsoleAbsoluteLimit) {
		t.Fatalf("FinishLogin = %+v, %v", in, err)
	}
	if r.cs.Logins() != 0 {
		t.Error("the visit was not used up")
	}
	// The verifier and the nonce that were kept are what the token is checked against.
	if len(r.oidc.Asked) != 1 || r.oidc.Asked[0].Verifier == "" || r.oidc.Asked[0].Nonce == "" {
		t.Errorf("exchange: %+v", r.oidc.Asked)
	}
	got := r.facts.Recorded()
	if len(got) != 1 || got[0].Fact != ports.FactConsoleLogin || got[0].Principal.Kind != principal.Platform ||
		got[0].Principal.ID != r.op.ID || got[0].Subject.Kind != "session" || got[0].Subject.ID != got[0].Principal.SessionID {
		t.Fatalf("the trail: %+v", got)
	}
	// Only a hash of the cookie is kept.
	for _, s := range r.cs.Sessions() {
		if bytes.Contains(s.TokenHash, []byte(in.Cookie)) || len(s.TokenHash) != 32 {
			t.Errorf("the session keeps %x for cookie %q", s.TokenHash, in.Cookie)
		}
	}
	ctx, view, err := r.c.Authenticate(context.Background(), in.Cookie, app.UserAction)
	if err != nil || view.Name != "Dr Operator" || !view.Fresh {
		t.Fatalf("Authenticate = %+v, %v", view, err)
	}
	if p, _ := principal.From(ctx); p.Kind != principal.Platform || p.ID != r.op.ID || p.Role != "operator" || p.SessionID != view.SessionID {
		t.Errorf("principal: %+v", p)
	}
}

func TestEveryWayOfFailingTheSignInIsOneRefusalAndLeavesNoSession(t *testing.T) {
	good := func(r *consoleRig) domain.Claims { return r.claims() }
	for name, tc := range map[string]struct {
		claims func(*consoleRig) domain.Claims
		setup  func(*consoleRig)
		state  func(state string) (state2, cookie string)
		err    error
	}{
		"no second factor": {claims: func(r *consoleRig) domain.Claims { c := good(r); c.MFA = false; return c }},
		"a stranger":       {claims: func(r *consoleRig) domain.Claims { c := good(r); c.Subject = "somebody-else"; return c }},
		"no subject":       {claims: func(r *consoleRig) domain.Claims { c := good(r); c.Subject = ""; return c }},
		"no auth time":     {claims: func(r *consoleRig) domain.Claims { c := good(r); c.AuthTime = time.Time{}; return c }},
		"an auth time in the future": {claims: func(r *consoleRig) domain.Claims {
			c := good(r)
			c.AuthTime = r.clock.Now().Add(time.Hour)
			return c
		}},
		"a disabled operator": {claims: good, setup: func(r *consoleRig) {
			_, _ = r.cs.SetOperatorStatus(context.Background(), opSubject, domain.OperatorDisabled, r.clock.Now())
		}},
		"a token Keycloak's checks refuse": {claims: good, err: errors.New("bad signature")},
		"another browser's cookie":         {claims: good, state: func(s string) (string, string) { return s, "not-the-state" }},
		"no cookie":                        {claims: good, state: func(s string) (string, string) { return s, "" }},
		"a state nobody started":           {claims: good, state: func(string) (string, string) { return "forged", "forged" }},
	} {
		t.Run(name, func(t *testing.T) {
			r := newConsoleRig(t)
			red, err := r.c.BeginLogin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tc.setup != nil {
				tc.setup(r)
			}
			r.oidc.Next, r.oidc.Err = tc.claims(r), tc.err
			state, cookie := red.StateCookie, red.StateCookie
			if tc.state != nil {
				state, cookie = tc.state(red.StateCookie)
			}
			_, err = r.c.FinishLogin(context.Background(), app.Callback{Code: "c", State: state, StateCookie: cookie})
			if !errors.Is(err, app.ErrLoginRefused) {
				t.Fatalf("err = %v, want ErrLoginRefused", err)
			}
			if n := len(r.cs.Sessions()); n != 0 {
				t.Errorf("%d sessions after a refusal", n)
			}
			if n := len(r.facts.Recorded()); n != 0 {
				t.Errorf("%d entries after a refusal", n)
			}
		})
	}
}

func TestAVisitWorksOnceAndNotAfterTenMinutes(t *testing.T) {
	r := newConsoleRig(t)
	red, _ := r.c.BeginLogin(context.Background())
	r.oidc.Next = r.claims()
	cb := app.Callback{Code: "c", State: red.StateCookie, StateCookie: red.StateCookie}
	if _, err := r.c.FinishLogin(context.Background(), cb); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.FinishLogin(context.Background(), cb); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("the same visit twice: %v", err)
	}
	red, _ = r.c.BeginLogin(context.Background())
	r.clock.Advance(domain.ConsoleLoginLifetime)
	if _, err := r.c.FinishLogin(context.Background(), app.Callback{Code: "c", State: red.StateCookie, StateCookie: red.StateCookie}); !errors.Is(err, app.ErrLoginRefused) {
		t.Errorf("a visit that waited ten minutes: %v", err)
	}
}

func TestASignInWhoseEntryCannotBeWrittenDoesNotHappen(t *testing.T) {
	r := newConsoleRig(t)
	red, _ := r.c.BeginLogin(context.Background())
	r.oidc.Next = r.claims()
	r.facts.Err = errors.New("audit is down")
	_, err := r.c.FinishLogin(context.Background(), app.Callback{Code: "c", State: red.StateCookie, StateCookie: red.StateCookie})
	if err == nil || errors.Is(err, app.ErrLoginRefused) {
		t.Fatalf("err = %v, want the audit failure", err)
	}
	if n := len(r.cs.Sessions()); n != 0 {
		t.Errorf("%d sessions without an entry", n)
	}
}

func TestASessionEndsWhenItIsIdleOldRevokedOrItsOperatorDisabled(t *testing.T) {
	for name, tc := range map[string]struct {
		do   func(r *consoleRig, ctx context.Context)
		want bool
	}{
		"in use":                  {do: func(r *consoleRig, _ context.Context) { r.clock.Advance(domain.ConsoleIdleLimit - time.Minute) }, want: true},
		"idle past the limit":     {do: func(r *consoleRig, _ context.Context) { r.clock.Advance(domain.ConsoleIdleLimit) }},
		"past the absolute limit": {do: func(r *consoleRig, _ context.Context) { r.clock.Advance(domain.ConsoleAbsoluteLimit) }},
		"signed out":              {do: func(r *consoleRig, ctx context.Context) { _, _ = r.c.SignOut(ctx, "https://x") }},
		"the operator was switched off with the session left alive": {do: func(r *consoleRig, _ context.Context) {
			r.cs.SetStatusOnly(opSubject, domain.OperatorDisabled)
		}},
		"the operator was disabled": {do: func(r *consoleRig, _ context.Context) {
			_, _ = r.cs.SetOperatorStatus(context.Background(), opSubject, domain.OperatorDisabled, r.clock.Now())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newConsoleRig(t)
			cookie := r.signIn(t)
			ctx := r.session(t, cookie)
			tc.do(r, ctx)
			_, _, err := r.c.Authenticate(context.Background(), cookie, app.UserAction)
			if (err == nil) != tc.want || (err != nil && !errors.Is(err, app.ErrNoConsoleSession)) {
				t.Errorf("err = %v, want usable=%v", err, tc.want)
			}
		})
	}
}

func TestOnlyTheOperatorsOwnActionsKeepASessionFromGoingIdle(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	// The page polls in the background every few minutes: that never extends the session.
	for i := 0; i < 3; i++ {
		r.clock.Advance(domain.ConsoleIdleLimit / 3)
		if _, _, err := r.c.Authenticate(context.Background(), cookie, app.Background); err != nil && i < 2 {
			t.Fatalf("background poll %d: %v", i, err)
		}
	}
	if _, _, err := r.c.Authenticate(context.Background(), cookie, app.Background); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Fatalf("a session kept alive by polling: %v", err)
	}
	// The operator's own requests do.
	cookie = r.signIn(t)
	for i := 0; i < 5; i++ {
		r.clock.Advance(domain.ConsoleIdleLimit - time.Minute)
		if _, _, err := r.c.Authenticate(context.Background(), cookie, app.UserAction); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
}

func TestBadCookiesAreRefusedWithoutTouchingTheStore(t *testing.T) {
	r := newConsoleRig(t)
	for _, c := range []string{"", strings.Repeat("a", 300), "no-such-cookie"} {
		if _, _, err := r.c.Authenticate(context.Background(), c, app.UserAction); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("cookie %q: %v", c, err)
		}
	}
}

func TestSensitiveActionsNeedASecondFactorFromTheLastFifteenMinutes(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	in := form("fresh")

	r.clock.Advance(domain.StepUpWindow + time.Minute)
	ctx := r.session(t, cookie)
	if _, err := r.c.CreateClinic(ctx, in); !errors.Is(err, app.ErrStepUp) {
		t.Fatalf("creating with a stale second factor: %v", err)
	}
	if _, err := r.c.Provision(ctx, ids.New()); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("provisioning with a stale second factor: %v", err)
	}
	if _, err := r.c.ReissueOwnerInvitation(ctx, ids.New()); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("a fresh owner link with a stale second factor: %v", err)
	}
	if n := len(r.facts.Recorded()); n != 1 { // the sign-in only
		t.Errorf("%d entries, want just the sign-in", n)
	}
	// Reading needs only the session.
	if _, err := r.c.List(ctx, domain.ListFilter{}); err != nil {
		t.Errorf("listing with a stale second factor: %v", err)
	}
	// A second factor given again makes it work.
	cookie = r.signIn(t)
	if _, err := r.c.CreateClinic(r.session(t, cookie), in); err != nil {
		t.Errorf("creating after signing in again: %v", err)
	}
}

func TestCreatingAClinicIsOnTheTrailBeforeAnythingIsDone(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	in := form("mercy")
	res, err := r.c.CreateClinic(ctx, in)
	if err != nil || !res.Done || !res.Created {
		t.Fatalf("CreateClinic = %+v, %v", res, err)
	}
	got := r.facts.Recorded()
	if len(got) != 2 || got[1].Fact != ports.FactClinicCreateRequested || got[1].Subject != (ports.Subject{Kind: "clinic", ID: in.ID}) || got[1].Principal.ID != r.op.ID {
		t.Fatalf("the trail: %+v", got)
	}

	// If the entry cannot be written the clinic is not created.
	in2 := form("second")
	r.facts.Err = errors.New("audit is down")
	if _, err := r.c.CreateClinic(ctx, in2); err == nil {
		t.Fatal("a clinic was created with no entry")
	}
	if _, ok, _ := r.store.Find(ctx, in2.ID); ok {
		t.Error("the clinic exists although its entry failed")
	}
	r.facts.Err = nil

	// A form that is wrong writes no entry.
	before := len(r.facts.Recorded())
	bad := form("x")
	bad.DisplayName = ""
	if _, err := r.c.CreateClinic(ctx, bad); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a bad form: %v", err)
	}
	if _, err := r.c.CreateClinic(ctx, domain.NewClinic{}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("no id: %v", err)
	}
	if n := len(r.facts.Recorded()); n != before {
		t.Errorf("%d entries for forms that were refused", n-before)
	}
}

func TestRetryingASetupIsOnTheTrailAndNeedsAClinic(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	r.ident.Fail(errors.New("keycloak is down"))
	in := form("retry")
	res, err := r.c.CreateClinic(ctx, in)
	if err != nil || res.Failed == nil || res.Done {
		t.Fatalf("CreateClinic = %+v, %v", res, err)
	}
	r.ident.Fail(nil)
	res, err = r.c.Provision(ctx, in.ID)
	if err != nil || !res.Done {
		t.Fatalf("Provision = %+v, %v", res, err)
	}
	var runs int
	for _, f := range r.facts.Recorded() {
		if f.Fact == ports.FactClinicSetupRun && f.Subject.ID == in.ID {
			runs++
		}
	}
	if runs != 1 {
		t.Errorf("%d setup entries, want 1", runs)
	}
	before := len(r.facts.Recorded())
	if _, err := r.c.Provision(ctx, ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("provisioning a clinic that does not exist: %v", err)
	}
	if n := len(r.facts.Recorded()); n != before {
		t.Error("an entry was written for a clinic that does not exist")
	}
}

func TestNothingRunsWithoutTheContextAuthenticateReturns(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	someone := principal.Principal{Kind: principal.Platform, ID: ids.New(), Role: "operator"}
	staff := principal.Principal{Kind: principal.Staff, ID: r.op.ID, Clinic: ids.New()}
	_ = cookie
	for name, ctx := range map[string]context.Context{
		"a bare context":                      context.Background(),
		"a platform principal nobody checked": principal.With(context.Background(), someone),
		"a staff principal":                   principal.With(context.Background(), staff),
	} {
		if _, err := r.c.List(ctx, domain.ListFilter{}); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, List: %v", name, err)
		}
		if _, err := r.c.Clinic(ctx, ids.New()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, Clinic: %v", name, err)
		}
		if _, err := r.c.Health(ctx); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, Health: %v", name, err)
		}
		if _, err := r.c.Alerts(ctx); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, Alerts: %v", name, err)
		}
		if _, err := r.c.CreateClinic(ctx, form("nope")); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, CreateClinic: %v", name, err)
		}
		if _, err := r.c.Provision(ctx, ids.New()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, Provision: %v", name, err)
		}
		if _, err := r.c.SetupStatus(ctx, ids.New()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, SetupStatus: %v", name, err)
		}
		if _, err := r.c.ReissueOwnerInvitation(ctx, ids.New()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, ReissueOwnerInvitation: %v", name, err)
		}
		if _, err := r.c.OwnerState(ctx, ids.New()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, OwnerState: %v", name, err)
		}
		if _, err := r.c.SignOut(ctx, "x"); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, SignOut: %v", name, err)
		}
	}
}

func TestListFiltersAreCheckedAndPagesAreBounded(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	if _, err := r.c.List(ctx, domain.ListFilter{Status: "BOGUS"}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a bad status: %v", err)
	}
	if _, err := r.c.List(ctx, domain.ListFilter{Kind: "MAYBE"}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a bad kind: %v", err)
	}
	if _, err := r.c.List(ctx, domain.ListFilter{Limit: -1}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a negative limit: %v", err)
	}
	for limit, want := range map[int]int{0: 50, 7: 7, 10_000: 200} {
		if _, err := r.c.List(ctx, domain.ListFilter{Limit: limit}); err != nil || r.reader.Last.Limit != want {
			t.Errorf("limit %d reached the store as %d (err %v), want %d", limit, r.reader.Last.Limit, err, want)
		}
	}
	if _, err := r.c.Clinic(ctx, ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a clinic that is not there: %v", err)
	}
}

func TestSigningOutEndsTheSessionAndSendsTheBrowserToKeycloak(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	to, err := r.c.SignOut(r.session(t, cookie), "https://console.example/signed-out")
	if err != nil || !strings.HasPrefix(to, "https://kc.example/realms/platform/logout") {
		t.Fatalf("SignOut = %q, %v", to, err)
	}
	if _, _, err := r.c.Authenticate(context.Background(), cookie, app.UserAction); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Errorf("the cookie still works: %v", err)
	}
}

func TestNewConsoleRefusesMissingDependencies(t *testing.T) {
	r := newConsoleRig(t)
	full := app.Console{Store: r.cs, Reader: r.reader, OIDC: r.oidc, Facts: r.facts, Secrets: app.Secrets{}, Prov: r.prov, Live: r.live, Bill: r.bill, Content: r.ct, Exit: r.exit}
	for name, mutate := range map[string]func(*app.Console){
		"store": func(c *app.Console) { c.Store = nil }, "reader": func(c *app.Console) { c.Reader = nil },
		"oidc": func(c *app.Console) { c.OIDC = nil }, "facts": func(c *app.Console) { c.Facts = nil },
		"secrets": func(c *app.Console) { c.Secrets = nil }, "provisioner": func(c *app.Console) { c.Prov = nil },
		"go-live": func(c *app.Console) { c.Live = nil }, "billing": func(c *app.Console) { c.Bill = nil },
		"content": func(c *app.Console) { c.Content = nil },
		"exit":    func(c *app.Console) { c.Exit = nil },
	} {
		c := full
		mutate(&c)
		if _, err := app.NewConsole(&c); err == nil {
			t.Errorf("NewConsole accepted no %s", name)
		}
	}
	_ = clock.System{}
}

func TestAContextWhoseCallerIsNotThePlatformOperatorRunsNothing(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	for name, p := range map[string]principal.Principal{
		"a patient":                    {Kind: principal.Patient, ID: ids.New()},
		"another platform id":          {Kind: principal.Platform, ID: ids.New()},
		"a platform caller with no id": {Kind: principal.Platform},
	} {
		if _, err := r.c.Health(principal.With(ctx, p)); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := r.c.Alerts(principal.With(ctx, p)); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s, Alerts: %v", name, err)
		}
	}
}

func TestAFreshOwnerLinkIsOnTheTrailBeforeItIsMadeAndNeedsAClinic(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	in := form("link")
	if res, err := r.c.CreateClinic(ctx, in); err != nil || !res.Done || res.OwnerInvitation == nil {
		t.Fatalf("CreateClinic = %+v, %v", res, err)
	}
	inv, err := r.c.ReissueOwnerInvitation(ctx, in.ID)
	if err != nil || inv.Link == "" {
		t.Fatalf("ReissueOwnerInvitation = %+v, %v", inv, err)
	}
	var issued int
	for _, f := range r.facts.Recorded() {
		if f.Fact == ports.FactClinicOwnerLinkIssued && f.Subject == (ports.Subject{Kind: "clinic", ID: in.ID}) && f.Principal.ID == r.op.ID {
			issued++
		}
	}
	if issued != 1 {
		t.Errorf("%d entries for the fresh link, want 1", issued)
	}
	// A clinic that does not exist leaves no entry; an entry that cannot be written means no link.
	before := len(r.facts.Recorded())
	if _, err := r.c.ReissueOwnerInvitation(ctx, ids.New()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("a clinic that does not exist: %v", err)
	}
	if n := len(r.facts.Recorded()); n != before {
		t.Error("an entry was written for a clinic that does not exist")
	}
	r.facts.Err = errors.New("audit is down")
	asked := len(r.ident.Reissued())
	if _, err := r.c.ReissueOwnerInvitation(ctx, in.ID); err == nil {
		t.Error("a link was made with no entry")
	}
	if len(r.ident.Reissued()) != asked {
		t.Error("Identity was asked for a link although the entry failed")
	}
	r.facts.Err = nil
	// Reading where the owner stands needs only the session and writes no entry.
	n := len(r.facts.Recorded())
	if st, err := r.c.OwnerState(ctx, in.ID); err != nil || st.Status != ports.OwnerWaiting {
		t.Errorf("OwnerState = %+v, %v", st, err)
	}
	if len(r.facts.Recorded()) != n {
		t.Error("reading the owner's state wrote an entry")
	}
}

// readyToOpen makes a REAL clinic that passes every check and has every manual item recorded, with the
// real-data gate open, and returns its id and address.
func (r *consoleRig) readyToOpen(t *testing.T, slug string) ids.ID {
	t.Helper()
	id := r.create(t, slug)
	r.recordAll(t, id)
	r.openGate(t)
	return id
}

func TestGoLiveAndTheGateNeedAFreshSecondFactorAndLeaveNothingWhenTheyDoNot(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	id := r.readyToOpen(t, "needs-fresh")
	entries := len(r.facts.Recorded())
	r.clock.Advance(domain.StepUpWindow + time.Minute) // the second factor is now stale
	ctx := r.session(t, cookie)

	if err := r.c.GoLive(ctx, id, "needs-fresh"); !errors.Is(err, app.ErrStepUp) {
		t.Errorf("GoLive: %v", err)
	}
	so := domain.SignoffInput{Signer: "S", Role: "R", Reference: "Ref", SignedOn: "2026-12-01"}
	for _, open := range []bool{true, false} {
		if _, err := r.c.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: open, Hosting: so, Consent: so}); !errors.Is(err, app.ErrStepUp) {
			t.Errorf("SetGate(open=%v): %v", open, err)
		}
	}
	if c, _, _ := r.store.Find(ctx, id); c.Status != domain.PendingSetup || len(r.store.Activated()) != 0 || len(r.facts.Recorded()) != entries {
		t.Errorf("something happened without a fresh second factor: status %s", c.Status)
	}
	// Reading, and recording a manual item (which opens nothing by itself), need only the session.
	if _, err := r.c.Checklist(ctx, id); err != nil {
		t.Errorf("Checklist: %v", err)
	}
	if _, err := r.c.Gate(ctx, domain.SettingRealDataAllowed); err != nil {
		t.Errorf("Gate: %v", err)
	}
	if _, err := r.c.RecordManualCheck(ctx, id, "public_phone", domain.ManualInput{Done: true, Note: "n", Evidence: "e"}); err != nil {
		t.Errorf("RecordManualCheck: %v", err)
	}
}

func TestGoLiveAndEveryChangeToTheGateAndTheItemsAreOnThePlatformTrailWithTheirSubject(t *testing.T) {
	r := newConsoleRig(t)
	ctx := r.session(t, r.signIn(t))
	id := r.create(t, "on-the-trail")
	before := len(r.facts.Recorded())

	if _, err := r.c.RecordManualCheck(ctx, id, "public_phone", domain.ManualInput{Done: true, Note: "rang it", Evidence: "call on 12 Dec"}); err != nil {
		t.Fatal(err)
	}
	r.recordAllViaConsole(t, ctx, id)
	view, err := r.c.Gate(ctx, domain.SettingRealDataAllowed)
	if err != nil {
		t.Fatal(err)
	}
	so := domain.SignoffInput{Signer: "S", Role: "R", Reference: "Ref", SignedOn: "2026-12-01"}
	if _, err := r.c.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Confirm: view.Phrase, Hosting: so, Consent: so}); err != nil {
		t.Fatal(err)
	}
	if err := r.c.GoLive(ctx, id, "on-the-trail"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: false}); err != nil {
		t.Fatal(err)
	}

	got := r.facts.Recorded()[before:]
	var kinds []ports.Fact
	for _, f := range got {
		kinds = append(kinds, f.Fact)
		if f.Principal.Kind != principal.Platform || f.Principal.ID != r.op.ID {
			t.Errorf("%s was recorded as %+v", f.Fact, f.Principal)
		}
	}
	// 7 items (public_phone twice: once alone and once with the rest), the gate opened, the clinic live, the gate closed.
	want := slices.Repeat([]ports.Fact{ports.FactClinicManualCheckRecorded}, 8)
	want = append(want, ports.FactRealDataOpened, ports.FactClinicWentLive, ports.FactRealDataClosed)
	if !slices.Equal(kinds, want) {
		t.Fatalf("the trail:\n got %v\nwant %v", kinds, want)
	}
	clinicSubject := ports.Subject{Kind: "clinic", ID: id}
	for i, f := range got {
		switch f.Fact {
		case ports.FactClinicManualCheckRecorded, ports.FactClinicWentLive:
			if f.Subject != clinicSubject {
				t.Errorf("entry %d (%s): subject %+v", i, f.Fact, f.Subject)
			}
		default:
			if f.Subject != (ports.Subject{}) {
				t.Errorf("entry %d (%s): the gate is the platform's and takes no subject, got %+v", i, f.Fact, f.Subject)
			}
		}
	}
}

func (r *consoleRig) recordAllViaConsole(t *testing.T, ctx context.Context, clinic ids.ID) {
	t.Helper()
	for _, item := range domain.ManualItems {
		if _, err := r.c.RecordManualCheck(ctx, clinic, item.Key, domain.ManualInput{Done: true, Note: "checked", Evidence: "ref"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWhenTheEntryCannotBeWrittenNeitherTheClinicOpensNorTheGateChangesNorTheItemIsKept(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	id := r.readyToOpen(t, "audit-down")
	ctx := r.session(t, cookie)
	gateVersion := func() int { g, _ := r.store.Gate(ctx); return g.Version }
	versionBefore, logBefore := gateVersion(), len(r.store.ManualLog())

	r.facts.Err = errors.New("audit is down")
	if err := r.c.GoLive(ctx, id, "audit-down"); err == nil {
		t.Error("the clinic opened with no entry")
	}
	if _, err := r.c.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: false}); err == nil {
		t.Error("the gate closed with no entry")
	}
	if _, err := r.c.RecordManualCheck(ctx, id, "public_phone", domain.ManualInput{Done: false, Note: "oops"}); err == nil {
		t.Error("an item was recorded with no entry")
	}
	if c, _, _ := r.store.Find(ctx, id); c.Status != domain.PendingSetup || len(r.store.Activated()) != 0 || gateVersion() != versionBefore || len(r.store.ManualLog()) != logBefore {
		t.Errorf("state changed: status %s, gate version %d, %d manual records", c.Status, gateVersion(), len(r.store.ManualLog()))
	}
	r.facts.Err = nil
	if err := r.c.GoLive(ctx, id, "audit-down"); err != nil {
		t.Errorf("once audit is back: %v", err)
	}
}

func TestTheGoLiveCallsRefuseAContextThatIsNotASignedInOperator(t *testing.T) {
	r := newConsoleRig(t)
	id := r.create(t, "no-session")
	ctx := context.Background()
	so := domain.SignoffInput{}
	if _, err := r.c.Checklist(ctx, id); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Errorf("Checklist: %v", err)
	}
	if _, err := r.c.RecordManualCheck(ctx, id, "public_phone", domain.ManualInput{Done: true, Note: "n", Evidence: "e"}); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Errorf("RecordManualCheck: %v", err)
	}
	if err := r.c.GoLive(ctx, id, "no-session"); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Errorf("GoLive: %v", err)
	}
	if _, err := r.c.Gate(ctx, domain.SettingRealDataAllowed); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Errorf("Gate: %v", err)
	}
	if _, err := r.c.SetGate(ctx, app.GateRequest{Setting: domain.SettingRealDataAllowed, Open: true, Hosting: so, Consent: so}); !errors.Is(err, app.ErrNoConsoleSession) {
		t.Errorf("SetGate: %v", err)
	}
	if _, err := app.NewConsole(&app.Console{Store: r.cs, Reader: r.reader, OIDC: r.oidc, Facts: r.facts, Secrets: app.Secrets{}, Prov: r.prov}); err == nil {
		t.Error("a console with no go-live side was built")
	}
}
