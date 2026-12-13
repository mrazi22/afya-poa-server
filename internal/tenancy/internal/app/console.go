package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"log/slog"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Errors of the console's sign-in and of its guards.
var (
	// ErrLoginRefused is every failure of a finished visit to Keycloak: a state that does not match,
	// a token that does not check out, no second factor, someone who is not an operator. One answer
	// for all, so the page cannot be used to learn which; the log has the reason.
	ErrLoginRefused = errors.New("tenancy: the console sign-in was refused")
	// ErrNoConsoleSession means there is no live console session for the cookie (or none at all).
	ErrNoConsoleSession = errors.New("tenancy: no console session")
	// ErrStepUp means the action needs a second factor given in the last 15 minutes and the operator's
	// last one is older. The page sends them through Keycloak again.
	ErrStepUp = errors.New("tenancy: this action needs a fresh second-factor sign-in")
)

// maxToken bounds every token read from a browser, so a hostile one cannot be large.
const maxToken = 256

// The purposes mixed into the console's hashes, so a state's hash and a cookie's hash differ even for
// the same text, and neither equals a hash another module makes.
const (
	purposeState   = "tenancy.console.state"
	purposeSession = "tenancy.console.session"
)

// Console is what the platform operator's console does: sign in, and read and change the registry.
// Every method but BeginLogin and FinishLogin needs the context Authenticate returned.
type Console struct {
	Store   ports.ConsoleStore
	Reader  ports.ConsoleReader
	OIDC    ports.OIDC
	Facts   ports.Facts
	Secrets ports.Secrets
	Prov    *Provisioner
	Live    *GoLive
	Bill    *Billing
	Content *Content
	Exit    *Exit
	Watch   *AlertWatch // optional: built over Reader when absent
	Clock   clock.Clock
	Log     *slog.Logger
}

// NewConsole checks the dependencies: a console that could not check a token, keep a session, write
// its audit entries or create a clinic must not start.
func NewConsole(c *Console) (*Console, error) {
	if c.Store == nil || c.Reader == nil || c.OIDC == nil || c.Facts == nil || c.Secrets == nil || c.Prov == nil || c.Live == nil || c.Bill == nil || c.Content == nil || c.Exit == nil {
		return nil, errors.New("tenancy: a Console needs a Store, Reader, OIDC, Facts, Secrets, Provisioner, GoLive, Billing, Content and Exit")
	}
	if c.Clock == nil {
		c.Clock = clock.System{}
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Watch == nil {
		w, err := NewAlertWatch(&AlertWatch{Reader: c.Reader, Clock: c.Clock, Log: c.Log})
		if err != nil {
			return nil, err
		}
		c.Watch = w
	}
	return c, nil
}

// Redirect is where the browser goes to sign in, and the value its state cookie must hold.
type Redirect struct {
	URL         string
	StateCookie string
	Expires     time.Time
}

// BeginLogin starts a visit to Keycloak: it keeps the state's hash, the nonce and the PKCE verifier
// for ten minutes and returns the address to send the browser to.
func (c *Console) BeginLogin(ctx context.Context) (Redirect, error) {
	now := c.Clock.Now()
	state, err := c.Secrets.NewToken()
	if err != nil {
		return Redirect{}, err
	}
	nonce, err := c.Secrets.NewToken()
	if err != nil {
		return Redirect{}, err
	}
	verifier, err := c.Secrets.NewToken()
	if err != nil {
		return Redirect{}, err
	}
	l := domain.ConsoleLogin{
		StateHash: c.Secrets.HashToken(purposeState, state), Nonce: nonce, Verifier: verifier,
		CreatedAt: now, ExpiresAt: now.Add(domain.ConsoleLoginLifetime),
	}
	if err := c.Store.InsertLogin(ctx, l); err != nil {
		return Redirect{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	return Redirect{
		URL:         c.OIDC.AuthURL(ports.AuthRequest{State: state, Nonce: nonce, Challenge: base64.RawURLEncoding.EncodeToString(sum[:])}),
		StateCookie: state, Expires: l.ExpiresAt,
	}, nil
}

// Callback is what the browser brings back from Keycloak.
type Callback struct {
	Code        string
	State       string
	StateCookie string // the value of the state cookie the browser holds
}

// SignedIn is the result of a finished sign-in.
type SignedIn struct {
	Cookie    string
	ExpiresAt time.Time
}

// FinishLogin completes a visit: the state must be the browser's own, the visit must be known and
// unexpired, the token must check out, carry a second factor and a recent authentication time, and
// name an operator who is active. The session and the audit entry that says it started are written
// together. Every refusal is ErrLoginRefused.
func (c *Console) FinishLogin(ctx context.Context, in Callback) (SignedIn, error) {
	now := c.Clock.Now()
	refuse := func(reason string) (SignedIn, error) {
		c.Log.Warn("tenancy: console sign-in refused", "reason", reason, "request_id", principal.RequestFrom(ctx).ID.String())
		return SignedIn{}, ErrLoginRefused
	}
	if in.Code == "" || in.State == "" || len(in.State) > maxToken || len(in.Code) > 2048 ||
		subtle.ConstantTimeCompare([]byte(in.State), []byte(in.StateCookie)) != 1 {
		return refuse("state does not match the browser")
	}
	login, found, err := c.Store.TakeLogin(ctx, c.Secrets.HashToken(purposeState, in.State), now)
	if err != nil {
		return SignedIn{}, err
	}
	if !found {
		return refuse("unknown or expired visit")
	}
	claims, err := c.OIDC.Exchange(ctx, in.Code, login.Verifier, login.Nonce)
	if err != nil {
		c.Log.Warn("tenancy: console token refused", "error", err.Error())
		return SignedIn{}, ErrLoginRefused
	}
	if claims.Subject == "" || len(claims.Subject) > 255 {
		return refuse("token has no usable subject")
	}
	if !claims.MFA {
		return refuse("no second factor")
	}
	if claims.AuthTime.IsZero() || claims.AuthTime.After(now.Add(time.Minute)) {
		return refuse("no usable authentication time")
	}
	cookie, err := c.Secrets.NewToken()
	if err != nil {
		return SignedIn{}, err
	}
	sess := domain.ConsoleSession{
		ID: ids.New(), TokenHash: c.Secrets.HashToken(purposeSession, cookie),
		AuthTime: claims.AuthTime, CreatedAt: now, LastSeenAt: now, ExpiresAt: now.Add(domain.ConsoleAbsoluteLimit),
	}
	name := domain.CleanName(claims.Name)
	if name == "" {
		name = "Operator"
	}
	_, ok, err := c.Store.StartSession(ctx, claims.Subject, name, sess, now,
		func(ctx context.Context, tx db.DBTX, op domain.Operator) error {
			ctx = principal.With(ctx, principal.Principal{Kind: principal.Platform, ID: op.ID, Role: domain.OperatorRole, SessionID: sess.ID})
			return c.Facts.RecordPlatform(ctx, tx, ports.FactConsoleLogin, ports.Subject{Kind: "session", ID: sess.ID})
		})
	if err != nil {
		return SignedIn{}, err
	}
	if !ok {
		return refuse("not an active operator")
	}
	return SignedIn{Cookie: cookie, ExpiresAt: sess.ExpiresAt}, nil
}

// Activity says whether a request is the operator doing something or the page asking on its own.
type Activity int

// The two kinds of request. Only the operator's own actions keep a session from going idle.
const (
	UserAction Activity = iota
	Background
)

// OperatorView is who is signed in, for the page.
type OperatorView struct {
	ID        ids.ID
	Name      string
	SessionID ids.ID
	// AuthTime is when they last gave a second factor; Fresh says it is recent enough for a
	// sensitive action right now.
	AuthTime  time.Time
	Fresh     bool
	ExpiresAt time.Time
}

type viewKey struct{}

// touchEvery is how often a session's last-seen time is moved forward: a write per request would
// make every read a write for no gain.
const touchEvery = 30 * time.Second

// Authenticate finds the live session for a cookie and returns a context that carries the operator as
// the principal, and the view of who they are. A cookie with no live session, or whose operator was
// disabled, is ErrNoConsoleSession.
func (c *Console) Authenticate(ctx context.Context, token string, activity Activity) (context.Context, OperatorView, error) {
	if token == "" || len(token) > maxToken {
		return ctx, OperatorView{}, ErrNoConsoleSession
	}
	now := c.Clock.Now()
	sess, op, ok, err := c.Store.Session(ctx, c.Secrets.HashToken(purposeSession, token))
	if err != nil {
		return ctx, OperatorView{}, err
	}
	if !ok || !sess.Usable(now) || op.Status != domain.OperatorActive {
		return ctx, OperatorView{}, ErrNoConsoleSession
	}
	if activity == UserAction && now.Sub(sess.LastSeenAt) >= touchEvery {
		if err := c.Store.Touch(ctx, sess.ID, now); err != nil {
			return ctx, OperatorView{}, err
		}
	}
	view := OperatorView{ID: op.ID, Name: op.DisplayName, SessionID: sess.ID, AuthTime: sess.AuthTime, Fresh: sess.Fresh(now), ExpiresAt: sess.ExpiresAt}
	ctx = principal.With(ctx, principal.Principal{Kind: principal.Platform, ID: op.ID, Role: domain.OperatorRole, SessionID: sess.ID})
	return context.WithValue(ctx, viewKey{}, view), view, nil
}

// SignOut ends the operator's session and returns where to send the browser to end Keycloak's too.
func (c *Console) SignOut(ctx context.Context, postLogout string) (string, error) {
	v, err := c.operator(ctx)
	if err != nil {
		return "", err
	}
	if err := c.Store.Revoke(ctx, v.SessionID, c.Clock.Now()); err != nil {
		return "", err
	}
	return c.OIDC.EndSessionURL(postLogout), nil
}

// operator is the guard at the door of every use case: the context must carry what Authenticate put
// there. Without it nothing runs, so a handler that forgot to authenticate fails closed.
func (c *Console) operator(ctx context.Context) (OperatorView, error) {
	v, ok := ctx.Value(viewKey{}).(OperatorView)
	p, pok := principal.From(ctx)
	if !ok || !pok || p.Kind != principal.Platform || p.ID != v.ID || v.ID.IsZero() {
		return OperatorView{}, ErrNoConsoleSession
	}
	return v, nil
}

// sensitive is operator plus the fresh second factor of design section 8. It judges freshness again
// at the time of the action, not at the time of the request's start.
func (c *Console) sensitive(ctx context.Context) (OperatorView, error) {
	v, err := c.operator(ctx)
	if err != nil {
		return OperatorView{}, err
	}
	if !(domain.ConsoleSession{AuthTime: v.AuthTime}).Fresh(c.Clock.Now()) {
		return OperatorView{}, ErrStepUp
	}
	return v, nil
}

// --- The registry -----------------------------------------------------------------------------

// CreateClinic creates a clinic and runs its setup (see Provisioner.CreateClinic). It needs a fresh
// second factor. The operator's entry is written before anything is done, so a creation that fails
// part way still has its record; repeating the call with the same id repeats the entry.
func (c *Console) CreateClinic(ctx context.Context, in domain.NewClinic) (Provisioning, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return Provisioning{}, err
	}
	if _, err := in.New(c.Clock.Now()); err != nil {
		return Provisioning{}, err
	}
	if err := c.record(ctx, ports.FactClinicCreateRequested, in.ID); err != nil {
		return Provisioning{}, err
	}
	return c.Prov.CreateClinic(ctx, in)
}

// Provision runs a clinic's steps that are not done: the retry button. It needs a fresh second factor.
func (c *Console) Provision(ctx context.Context, clinic ids.ID) (Provisioning, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return Provisioning{}, err
	}
	if _, err := c.Prov.Status(ctx, clinic); err != nil { // ErrNotFound before an entry is made for nothing
		return Provisioning{}, err
	}
	if err := c.record(ctx, ports.FactClinicSetupRun, clinic); err != nil {
		return Provisioning{}, err
	}
	return c.Prov.Provision(ctx, clinic)
}

// ReissueOwnerInvitation makes a fresh link for the clinic's first owner and returns it to the operator.
// It needs a fresh second factor, and its entry is written before the link is made.
func (c *Console) ReissueOwnerInvitation(ctx context.Context, clinic ids.ID) (ports.OwnerInvitation, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return ports.OwnerInvitation{}, err
	}
	if _, err := c.Prov.Status(ctx, clinic); err != nil { // ErrNotFound before an entry is made for nothing
		return ports.OwnerInvitation{}, err
	}
	if err := c.record(ctx, ports.FactClinicOwnerLinkIssued, clinic); err != nil {
		return ports.OwnerInvitation{}, err
	}
	return c.Prov.ReissueOwnerInvitation(ctx, clinic)
}

// OwnerState says whether the clinic's first owner has joined. It carries no address and no link.
func (c *Console) OwnerState(ctx context.Context, clinic ids.ID) (ports.OwnerState, error) {
	if _, err := c.operator(ctx); err != nil {
		return ports.OwnerState{}, err
	}
	return c.Prov.OwnerState(ctx, clinic)
}

// SetupStatus shows where a clinic's setup stands without running anything.
func (c *Console) SetupStatus(ctx context.Context, clinic ids.ID) (Provisioning, error) {
	if _, err := c.operator(ctx); err != nil {
		return Provisioning{}, err
	}
	return c.Prov.Status(ctx, clinic)
}

// --- Going live -------------------------------------------------------------------------------

// recorder returns the function that writes a fact in the transaction of the action it describes.
func (c *Console) recorder(f ports.Fact, s ports.Subject) func(ctx context.Context, tx db.DBTX) error {
	return func(ctx context.Context, tx db.DBTX) error { return c.Facts.RecordPlatform(ctx, tx, f, s) }
}

// Checklist computes what the clinic needs before it opens.
func (c *Console) Checklist(ctx context.Context, clinic ids.ID) (Checklist, error) {
	if _, err := c.operator(ctx); err != nil {
		return Checklist{}, err
	}
	return c.Live.Checklist(ctx, clinic)
}

// RecordManualCheck records the operator's word on one manual item. The entry is written in the same
// transaction as the record. It needs no fresh second factor: it opens nothing by itself, and going
// live does.
func (c *Console) RecordManualCheck(ctx context.Context, clinic ids.ID, key string, in domain.ManualInput) (domain.ManualCheck, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.ManualCheck{}, err
	}
	return c.Live.RecordManual(ctx, clinic, key, in, c.recorder(ports.FactClinicManualCheckRecorded, ports.Subject{Kind: "clinic", ID: clinic}))
}

// GoLive opens a clinic. It needs a fresh second factor and the clinic's address typed; the entry is
// written in the same transaction as the status change.
func (c *Console) GoLive(ctx context.Context, clinic ids.ID, typedSlug string) error {
	if _, err := c.sensitive(ctx); err != nil {
		return err
	}
	return c.Live.GoLive(ctx, clinic, typedSlug, c.recorder(ports.FactClinicWentLive, ports.Subject{Kind: "clinic", ID: clinic}))
}

// Gate returns the real-data gate with the clinics it would let through.
func (c *Console) Gate(ctx context.Context, setting string) (GateView, error) {
	if _, err := c.operator(ctx); err != nil {
		return GateView{}, err
	}
	return c.Live.Gate(ctx, setting)
}

// SetGate opens or closes the real-data gate. Either way needs a fresh second factor.
func (c *Console) SetGate(ctx context.Context, req GateRequest) (GateView, error) {
	if _, err := c.sensitive(ctx); err != nil {
		return GateView{}, err
	}
	fact := ports.FactRealDataClosed
	if req.Open {
		fact = ports.FactRealDataOpened
	}
	return c.Live.SetGate(ctx, req, c.recorder(fact, ports.Subject{}))
}

func (c *Console) record(ctx context.Context, f ports.Fact, clinic ids.ID) error {
	return c.Store.InTx(ctx, func(tx db.DBTX) error {
		return c.Facts.RecordPlatform(ctx, tx, f, ports.Subject{Kind: "clinic", ID: clinic})
	})
}

// List returns one page of the clinics, newest first.
func (c *Console) List(ctx context.Context, f domain.ListFilter) ([]domain.ClinicSummary, error) {
	if _, err := c.operator(ctx); err != nil {
		return nil, err
	}
	if f.Status != "" && !f.Status.Valid() || f.Kind != "" && !f.Kind.Valid() || f.Limit < 0 {
		return nil, domain.ErrInvalid
	}
	switch {
	case f.Limit == 0:
		f.Limit = 50
	case f.Limit > 200:
		f.Limit = 200
	}
	return c.Reader.List(ctx, f)
}

// Clinic returns one clinic with its setup and history. ErrNotFound when there is none.
func (c *Console) Clinic(ctx context.Context, clinic ids.ID) (domain.ClinicDetail, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.ClinicDetail{}, err
	}
	d, ok, err := c.Reader.Detail(ctx, clinic)
	if err != nil {
		return domain.ClinicDetail{}, err
	}
	if !ok {
		return domain.ClinicDetail{}, ErrNotFound
	}
	return d, nil
}

// Alerts returns the alerts that are firing, for a signed-in operator.
func (c *Console) Alerts(ctx context.Context) (AlertReport, error) {
	if _, err := c.operator(ctx); err != nil {
		return AlertReport{}, err
	}
	return c.Watch.Report(ctx)
}

// Health returns the platform's counts.
func (c *Console) Health(ctx context.Context) (domain.Health, error) {
	if _, err := c.operator(ctx); err != nil {
		return domain.Health{}, err
	}
	return c.Reader.Health(ctx, c.Clock.Now())
}
