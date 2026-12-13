package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// What a caller of staff sign-in can be told.
var (
	// ErrLoginRefused is the one answer to a sign-in that Keycloak finished and this module refused or
	// could not complete: a callback that did not start here, an expired visit, a token that does not
	// check, no second factor, no account, a deactivated person. The person is told to start again,
	// and nothing says which.
	ErrLoginRefused = errors.New("identity: that sign-in could not be completed")
	// ErrInvitationInvalid is an invitation link that does not work: unknown, used, expired, for
	// another address or for another clinic. It is the only answer, so a link cannot be probed.
	ErrInvitationInvalid = errors.New("identity: that invitation does not work")
	// ErrNoStaffSession is the one answer to a cookie that cannot be used: none, unknown, idle, past
	// its limit, ended, or its person deactivated.
	ErrNoStaffSession = errors.New("identity: no usable staff session")
	// ErrNotMember means the person has no role at the clinic.
	ErrNotMember = errors.New("identity: not a member of that clinic")
	// ErrClinicClosed means the clinic cannot be worked in: it does not exist, or it is sealed and the
	// person is not its owner.
	ErrClinicClosed = errors.New("identity: that clinic cannot be worked in")

	// ErrClinicLocked means the clinic's mode (suspended, sealed) does not allow its team to be changed.
	// Taking a person's access away and ending sessions stay allowed: they protect.
	ErrClinicLocked = errors.New("identity: the clinic is restricted and its team cannot be changed now")
	// ErrNotStaff means the call needs a signed-in staff member working in a clinic.
	ErrNotStaff = errors.New("identity: this needs a signed-in staff member working in a clinic")
	// ErrNotPlatform means only the platform operator may do that.
	ErrNotPlatform = errors.New("identity: only the platform operator may do that")
)

// Authorizer is the check every use case that changes the team makes first. *authz.Authz is one; a
// test may give another to see what the use case asks.
type Authorizer interface {
	Can(ctx context.Context, perm authz.Permission, res authz.Resource) error
}

// Staff is staff sign-in and the team of a clinic. Build it with NewStaff.
type Staff struct {
	Store     ports.StaffStore
	OIDC      ports.OIDC
	Directory ports.Directory
	Mailer    ports.StaffMailer
	Clinics   ports.StaffClinics
	// Sealer seals what belongs to one clinic (an invitation's address); People seals what belongs to
	// a person (a staff member's address).
	Sealer  ports.Sealer
	People  ports.PersonSealer
	Secrets Secrets
	Clock   clock.Clock
	Audit   ports.Audit
	Authz   Authorizer
	// Manage is the staff.manage permission, minted by the module's catalogue.
	Manage authz.Permission
	Log    *slog.Logger
	// WebBase is the web app's address with no path, https (http only for localhost): where
	// invitation links point.
	WebBase string
}

// NewStaff checks the neighbours and returns the service. Nothing is optional: sign-in that could
// not be audited, sealed or checked against Tenancy would be a hole, not a missing feature.
func NewStaff(s Staff) (*Staff, error) {
	switch {
	case s.Store == nil || s.OIDC == nil || s.Directory == nil || s.Mailer == nil || s.Clinics == nil:
		return nil, errors.New("identity: staff sign-in needs a Store, OIDC, Directory, Mailer and Clinics")
	case s.Sealer == nil || s.People == nil || s.Secrets.Hasher == nil || s.Audit == nil || s.Authz == nil || s.Manage.String() == "":
		return nil, errors.New("identity: staff sign-in needs Sealer, People, Secrets, Audit, Authz and the staff.manage permission")
	}
	u, err := url.Parse(s.WebBase)
	local := u != nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "https" && !(u.Scheme == "http" && local)) {
		return nil, errors.New("identity: staff WebBase must be an https address with no path")
	}
	s.WebBase = strings.TrimRight(s.WebBase, "/")
	if s.Clock == nil {
		s.Clock = clock.System{}
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	return &s, nil
}

// --- Sign-in ---------------------------------------------------------------------------------

// BeginLogin is what the browser asks for first.
type BeginLogin struct {
	// ReturnTo is a path on this site to come back to; anything else is dropped.
	ReturnTo string
	// Slug and InviteToken are set together when the visit is to accept an invitation.
	Slug        string
	InviteToken string
}

// Redirect is where to send the browser, and the value of the cookie that binds the visit to it.
type Redirect struct {
	URL         string
	StateCookie string
	Expires     time.Time
}

// BeginLogin starts a visit to Keycloak.
func (s *Staff) BeginLogin(ctx context.Context, in BeginLogin) (Redirect, error) {
	now := s.Clock.Now()
	back, ok := domain.ParseReturnTo(in.ReturnTo)
	if !ok {
		back = ""
	}
	l := domain.StaffLogin{ID: ids.New(), ReturnTo: string(back), CreatedAt: now, ExpiresAt: now.Add(domain.LoginLifetime)}
	var err error
	if in.InviteToken != "" || in.Slug != "" {
		if l.InviteClinic, l.InvitationID, err = s.findInvitation(ctx, in.Slug, in.InviteToken, now); err != nil {
			return Redirect{}, err
		}
	}
	state, err := s.Secrets.NewToken()
	if err != nil {
		return Redirect{}, err
	}
	if l.Nonce, err = s.Secrets.NewToken(); err != nil {
		return Redirect{}, err
	}
	if l.Verifier, err = s.Secrets.NewToken(); err != nil {
		return Redirect{}, err
	}
	l.StateHash = s.Secrets.HashStaffState(state)
	if err := s.Store.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error { return tx.InsertLogin(ctx, l) }); err != nil {
		return Redirect{}, err
	}
	sum := sha256.Sum256([]byte(l.Verifier))
	return Redirect{
		URL:         s.OIDC.AuthURL(ports.AuthRequest{State: state, Nonce: l.Nonce, Challenge: base64.RawURLEncoding.EncodeToString(sum[:])}),
		StateCookie: state, Expires: l.ExpiresAt,
	}, nil
}

// findInvitation checks that the link names a usable invitation at the clinic its address names.
func (s *Staff) findInvitation(ctx context.Context, slug, token string, now time.Time) (clinic, invitation ids.ID, err error) {
	if slug == "" || token == "" || len(token) > maxToken {
		return ids.ID{}, ids.ID{}, ErrInvitationInvalid
	}
	clinic, ok, err := s.Clinics.BySlug(ctx, slug)
	if err != nil {
		return ids.ID{}, ids.ID{}, err
	}
	if !ok {
		return ids.ID{}, ids.ID{}, ErrInvitationInvalid
	}
	var inv domain.Invitation
	var found bool
	err = s.Store.InTx(ctx, clinic, func(tx ports.StaffTx) error {
		var err error
		inv, found, err = tx.InvitationByTokenHash(ctx, s.Secrets.HashInvitationToken(token))
		return err
	})
	if err != nil {
		return ids.ID{}, ids.ID{}, err
	}
	if !found || !inv.Usable(now) {
		return ids.ID{}, ids.ID{}, ErrInvitationInvalid
	}
	return clinic, inv.ID, nil
}

// Callback is what Keycloak sent the browser back with, and the cookie set at the start.
type Callback struct {
	Code, State, StateCookie string
}

// StaffSignedIn is a session that has begun.
type StaffSignedIn struct {
	// Cookie is the value to set; only its hash is stored.
	Cookie      string
	ExpiresAt   time.Time
	ReturnTo    string
	NeedsClinic bool // the person works at several clinics and must choose one
}

// FinishLogin completes a visit: it checks the callback belongs to a visit started here, has Keycloak
// vouch for the person, applies an invitation if there was one, and begins the session. Every
// failure is ErrLoginRefused (or ErrInvitationInvalid for a link that stopped working), and the
// reason goes to the log with no personal data.
func (s *Staff) FinishLogin(ctx context.Context, in Callback) (StaffSignedIn, error) {
	now := s.Clock.Now()
	refuse := func(reason string) (StaffSignedIn, error) {
		s.Log.Warn("identity: staff sign-in refused", "reason", reason, "request_id", principal.RequestFrom(ctx).ID.String())
		return StaffSignedIn{}, ErrLoginRefused
	}
	if in.Code == "" || in.State == "" || len(in.State) > maxToken || len(in.Code) > 2048 ||
		subtle.ConstantTimeCompare([]byte(in.State), []byte(in.StateCookie)) != 1 {
		return refuse("state does not match the browser")
	}
	var login domain.StaffLogin
	var found bool
	if err := s.Store.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
		var err error
		login, found, err = tx.TakeLogin(ctx, s.Secrets.HashStaffState(in.State), now)
		return err
	}); err != nil {
		return StaffSignedIn{}, err
	}
	if !found {
		return refuse("unknown or expired visit")
	}
	claims, err := s.OIDC.Exchange(ctx, in.Code, login.Verifier, login.Nonce)
	if err != nil {
		s.Log.Warn("identity: staff token refused", "error", err.Error())
		return StaffSignedIn{}, ErrLoginRefused
	}
	email, err := domain.NormalizeEmail(claims.Email)
	if claims.Subject == "" || len(claims.Subject) > 255 || err != nil {
		return refuse("token has no usable subject or email")
	}
	if !claims.MFA {
		return refuse("no second factor")
	}
	if claims.AuthTime.IsZero() || claims.AuthTime.After(now.Add(time.Minute)) {
		return refuse("no usable authentication time")
	}
	emailHash, err := s.Secrets.HashEmail(email)
	if err != nil {
		return refuse("address cannot be hashed")
	}
	sealed, err := s.People.Seal(ctx, []byte(email))
	if err != nil {
		return StaffSignedIn{}, err
	}
	cookie, err := s.Secrets.NewToken()
	if err != nil {
		return StaffSignedIn{}, err
	}
	name := strings.TrimSpace(claims.Name)
	if name == "" {
		name = email
	}

	var out StaffSignedIn
	var refusal error
	var solo ids.ID
	var who principal.Principal
	err = s.Store.InTx(ctx, login.InviteClinic, func(tx ports.StaffTx) error {
		user, exists, err := tx.UserBySubject(ctx, claims.Subject)
		if err != nil {
			return err
		}
		if exists && user.Status == domain.StaffDeactivate {
			refusal = ErrLoginRefused
			s.Log.Warn("identity: staff sign-in refused", "reason", "deactivated")
			return nil
		}
		active := login.InviteClinic
		if !login.InvitationID.IsZero() {
			ok, err := s.acceptInvitation(ctx, tx, login, claims, emailHash, sealed, now, &user, exists, name)
			if err != nil {
				return err
			}
			if !ok {
				refusal = ErrInvitationInvalid
				return nil
			}
		} else if !exists {
			refusal = ErrLoginRefused
			s.Log.Warn("identity: staff sign-in refused", "reason", "no account")
			return nil
		}
		user.DisplayName, user.LastLoginAt, user.Status = name, now, domain.StaffActive
		if err := tx.SaveUser(ctx, user, emailHash, sealed); err != nil {
			return err
		}
		if active.IsZero() {
			// A person at exactly one clinic starts there; at several they choose (ID8). The clinic is
			// entered after this transaction, which has none: its trail entry needs a transaction of
			// that clinic.
			clinics, err := tx.ClinicsOf(ctx, user.ID)
			if err != nil {
				return err
			}
			if len(clinics) == 1 {
				solo = clinics[0].Clinic
			}
		}
		sess := domain.NewStaffSession(ids.New(), user.ID, s.Secrets.HashStaffToken(cookie), now, claims.AuthTime, claims.MFA)
		sess.ActiveClinic = active
		if err := tx.InsertSession(ctx, sess); err != nil {
			return err
		}
		if !active.IsZero() && active == login.InviteClinic {
			// The trail is per clinic, so the entry is written where the session starts working. A person
			// who starts with no clinic has no entry until they choose one (ChooseClinic writes it).
			actx := principal.With(tenant.With(ctx, active), principal.Principal{Kind: principal.Staff, ID: user.ID, Clinic: active, SessionID: sess.ID})
			if err := s.Audit.Record(actx, tx.DB(), ports.FactStaffLoginSucceeded, ports.Subject{Kind: "session", ID: sess.ID}, ""); err != nil {
				return err
			}
		}
		out = StaffSignedIn{Cookie: cookie, ExpiresAt: sess.ExpiresAt, ReturnTo: login.ReturnTo, NeedsClinic: active.IsZero()}
		who = principal.Principal{Kind: principal.Staff, ID: user.ID, SessionID: sess.ID}
		return nil
	})
	if err != nil {
		return StaffSignedIn{}, err
	}
	if refusal != nil {
		return StaffSignedIn{}, refusal
	}
	if !solo.IsZero() {
		// Entering the person's one clinic is a choice like any other: it checks the clinic can be
		// worked in and writes the entry. A clinic that cannot be (sealed, and they are not its owner)
		// leaves them to choose; any other failure is a failed sign-in, and the cookie is never sent.
		switch err := s.ChooseClinic(principal.With(ctx, who), solo); {
		case err == nil:
			out.NeedsClinic = false
		case errors.Is(err, ErrClinicClosed), errors.Is(err, ErrNotMember):
		default:
			return StaffSignedIn{}, err
		}
	}
	return out, nil
}

// acceptInvitation applies an invitation inside the sign-in's transaction. It says false when the
// invitation cannot be used: used by someone else a moment ago, expired, or made for another
// address than the one Keycloak verified.
func (s *Staff) acceptInvitation(ctx context.Context, tx ports.StaffTx, l domain.StaffLogin, c domain.Claims, emailHash, emailSealed []byte, now time.Time, user *domain.StaffUser, exists bool, name string) (bool, error) {
	inv, ok, err := tx.InvitationByID(ctx, l.InvitationID)
	if err != nil || !ok || inv.Clinic != l.InviteClinic || !inv.Usable(now) {
		return false, err
	}
	if !c.EmailVerified || subtle.ConstantTimeCompare(inv.EmailHash, emailHash) != 1 {
		s.Log.Warn("identity: invitation refused", "reason", "address is not the one invited")
		return false, nil
	}
	won, err := tx.AcceptInvitation(ctx, inv.ID, now)
	if err != nil || !won {
		return false, err
	}
	if !exists {
		*user = domain.StaffUser{ID: ids.New(), Subject: c.Subject, Status: domain.StaffActive}
	}
	user.DisplayName, user.LastLoginAt = name, now
	// The person's row must exist before the membership that points at it.
	if err := tx.SaveUser(ctx, *user, emailHash, emailSealed); err != nil {
		return false, err
	}
	m, _, err := tx.MembershipOf(ctx, user.ID)
	if err != nil {
		return false, err
	}
	m.User = user.ID
	if !m.Has(inv.Role) {
		m.Roles = append(m.Roles, inv.Role)
	}
	if err := tx.PutMembership(ctx, m, inv.InvitedBy, now); err != nil {
		return false, err
	}
	actor := principal.With(tenant.With(ctx, l.InviteClinic), principal.Principal{Kind: principal.Staff, ID: user.ID, Clinic: l.InviteClinic})
	return true, s.Audit.Record(actor, tx.DB(), ports.FactStaffJoined, ports.Subject{Kind: "user", ID: user.ID}, "")
}

// --- Who is calling --------------------------------------------------------------------------

// A ClinicChoice is a clinic a person may work in.
type ClinicChoice struct {
	Clinic ids.ID
	Slug   string
	Name   string
	Roles  []domain.Role
	// Banner is the notice to show above this clinic's pages, as a code ("" for none).
	Banner string
}

// StaffView is what the person's own page may be told about its session.
type StaffView struct {
	User        ids.ID
	Name        string
	Clinics     []ClinicChoice
	Active      ids.ID // the clinic being worked in; zero when none is chosen or it cannot be worked in
	Roles       []domain.Role
	NeedsClinic bool
	MFAAt       time.Time
	ExpiresAt   time.Time
}

// Authenticate turns a cookie value into the actor of this request. It reads the session, the person
// and the membership from the database every time, so a removed role or a deactivated person stops
// working at once. The context it returns carries the principal, the authorisation actor and, when a
// clinic is being worked in, the clinic that row-level security follows.
func (s *Staff) Authenticate(ctx context.Context, token string, activity Activity) (context.Context, StaffView, error) {
	if token == "" || len(token) > maxToken {
		return ctx, StaffView{}, ErrNoStaffSession
	}
	now := s.Clock.Now()
	var sess domain.StaffSession
	var user domain.StaffUser
	var clinics []domain.ClinicRoles
	err := s.Store.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
		var ok bool
		var err error
		if sess, ok, err = tx.SessionByToken(ctx, s.Secrets.HashStaffToken(token)); err != nil || !ok {
			sess = domain.StaffSession{}
			return err
		}
		if !sess.Usable(now) {
			sess = domain.StaffSession{}
			return nil
		}
		if user, ok, err = tx.UserByID(ctx, sess.UserID); err != nil || !ok || user.Status != domain.StaffActive {
			sess = domain.StaffSession{}
			return err
		}
		if clinics, err = tx.ClinicsOf(ctx, user.ID); err != nil {
			return err
		}
		if activity == UserAction {
			return tx.TouchSession(ctx, sess.ID, now)
		}
		return nil
	})
	if err != nil {
		return ctx, StaffView{}, err
	}
	if sess.ID.IsZero() {
		return ctx, StaffView{}, ErrNoStaffSession
	}

	view := StaffView{User: user.ID, Name: user.DisplayName, MFAAt: sess.MFAAt(), ExpiresAt: sess.ExpiresAt}
	for _, c := range clinics {
		info, err := s.Clinics.StaffClinic(ctx, c.Clinic)
		if err != nil {
			return ctx, StaffView{}, err
		}
		if !s.mayWork(info, c.Roles) {
			continue
		}
		view.Clinics = append(view.Clinics, ClinicChoice{Clinic: c.Clinic, Slug: info.Slug, Name: info.Name, Roles: c.Roles, Banner: info.Banner})
	}
	p := principal.Principal{Kind: principal.Staff, ID: user.ID, SessionID: sess.ID}
	ctx = principal.With(ctx, p)
	idx := slices.IndexFunc(view.Clinics, func(c ClinicChoice) bool { return c.Clinic == sess.ActiveClinic })
	if idx < 0 {
		view.NeedsClinic = len(view.Clinics) > 0
		return ctx, view, nil
	}
	chosen := view.Clinics[idx]
	var m domain.Membership
	err = s.Store.InTx(ctx, chosen.Clinic, func(tx ports.StaffTx) error {
		var err error
		m, _, err = tx.MembershipOf(ctx, user.ID)
		return err
	})
	if err != nil {
		return ctx, StaffView{}, err
	}
	if len(m.Roles) == 0 {
		view.NeedsClinic = true
		return ctx, view, nil
	}
	view.Active, view.Roles = chosen.Clinic, m.Roles
	top, _ := domain.Highest(m.Roles)
	p.Clinic, p.Role = chosen.Clinic, string(top)
	ctx = principal.With(tenant.With(ctx, chosen.Clinic), p)
	ctx = authz.With(ctx, authz.Actor{
		Kind: principal.Staff, ID: user.ID, Clinic: chosen.Clinic, SessionID: sess.ID,
		Roles: m.Roles, ClinicalAccess: m.ClinicalAccess, ClinicWideClinical: m.ClinicWideClinical,
		MFAAt: sess.MFAAt(),
	})
	return ctx, view, nil
}

// mayWork reports whether a person with these roles may work in a clinic as it stands now.
func (s *Staff) mayWork(c ports.StaffClinic, roles []domain.Role) bool {
	if !c.Open || len(roles) == 0 {
		return false
	}
	return !c.OwnerOnly || slices.Contains(roles, domain.Owner)
}

// ChooseClinic makes the clinic the one the session works in. The person must hold a role there and
// the clinic must be one that can be worked in. Each choice is a trail entry of the clinic chosen.
func (s *Staff) ChooseClinic(ctx context.Context, clinic ids.ID) error {
	p, ok := principal.From(ctx)
	if !ok || p.Kind != principal.Staff || p.SessionID.IsZero() {
		return ErrNotStaff
	}
	info, err := s.Clinics.StaffClinic(ctx, clinic)
	if err != nil {
		return err
	}
	return s.Store.InTx(ctx, clinic, func(tx ports.StaffTx) error {
		m, found, err := tx.MembershipOf(ctx, p.ID)
		if err != nil {
			return err
		}
		if !found || len(m.Roles) == 0 {
			return ErrNotMember
		}
		if !s.mayWork(info, m.Roles) {
			return ErrClinicClosed
		}
		if err := tx.ChooseClinic(ctx, p.SessionID, clinic); err != nil {
			return err
		}
		actx := principal.With(tenant.With(ctx, clinic), principal.Principal{Kind: principal.Staff, ID: p.ID, Clinic: clinic, SessionID: p.SessionID})
		return s.Audit.Record(actx, tx.DB(), ports.FactStaffLoginSucceeded, ports.Subject{Kind: "session", ID: p.SessionID}, "")
	})
}

// SignOut ends the session and returns where to send the browser to end the Keycloak session too.
func (s *Staff) SignOut(ctx context.Context, postLogout string) (string, error) {
	p, ok := principal.From(ctx)
	if !ok || p.Kind != principal.Staff || p.SessionID.IsZero() {
		return "", ErrNotStaff
	}
	err := s.Store.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
		_, err := tx.EndSession(ctx, p.SessionID, s.Clock.Now(), domain.StaffSignedOut)
		return err
	})
	return s.OIDC.EndSessionURL(postLogout), err
}

// --- The team --------------------------------------------------------------------------------

// actor returns the signed-in staff actor of this request.
func actor(ctx context.Context) (authz.Actor, error) {
	a, ok := authz.From(ctx)
	if !ok || a.Kind != principal.Staff || a.Clinic.IsZero() {
		return authz.Actor{}, ErrNotStaff
	}
	return a, nil
}

// InviteStaff is a request to invite someone to the clinic.
type InviteStaff struct {
	Email string
	Role  domain.Role
}

// Invited is what an invitation made.
type Invited struct {
	Invitation ids.ID
	ExpiresAt  time.Time
}

// Invite invites someone to the signed-in actor's clinic in a role. The actor needs staff.manage for
// that role (an admin may invite doctors, nurses and reception, not owners or admins) and a recent
// second-factor sign-in.
func (s *Staff) Invite(ctx context.Context, in InviteStaff) (Invited, error) {
	a, err := actor(ctx)
	if err != nil {
		return Invited{}, err
	}
	if !in.Role.Valid() {
		return Invited{}, domain.ErrBadRoles
	}
	if err := s.Authz.Can(ctx, s.Manage, authz.Resource{Kind: authz.KindUser, Clinic: a.Clinic, TargetRole: in.Role}); err != nil {
		return Invited{}, err
	}
	email, err := domain.NormalizeEmail(in.Email)
	if err != nil {
		return Invited{}, err
	}
	return s.invite(ctx, a.Clinic, email, in.Role, a.ID, true)
}

// invite makes the invitation, records it (when withAudit) and sends it.
func (s *Staff) invite(ctx context.Context, clinic ids.ID, email string, role domain.Role, by ids.ID, withAudit bool) (Invited, error) {
	info, err := s.Clinics.StaffClinic(ctx, clinic)
	if err != nil {
		return Invited{}, err
	}
	if !info.Open || info.Slug == "" {
		return Invited{}, ErrClinicClosed
	}
	if info.Locked {
		return Invited{}, ErrClinicLocked
	}
	emailHash, err := s.Secrets.HashEmail(email)
	if err != nil {
		return Invited{}, err
	}
	sealed, err := s.Sealer.Seal(ctx, clinic, []byte(email))
	if err != nil {
		return Invited{}, err
	}
	token, err := s.Secrets.NewToken()
	if err != nil {
		return Invited{}, err
	}
	inv := domain.NewInvitation(ids.New(), clinic, emailHash, role, s.Secrets.HashInvitationToken(token), by, s.Clock.Now())
	err = s.Store.InTx(ctx, clinic, func(tx ports.StaffTx) error {
		if err := tx.InsertInvitation(ctx, inv, sealed); err != nil {
			return err
		}
		if !withAudit {
			return nil
		}
		return s.Audit.Record(ctx, tx.DB(), ports.FactStaffInvited, ports.Subject{Kind: "invitation", ID: inv.ID}, "")
	})
	if err != nil {
		return Invited{}, err
	}
	link := fmt.Sprintf("%s/c/%s/staff/accept?token=%s", s.WebBase, url.PathEscape(info.Slug), url.QueryEscape(token))
	if err := s.Mailer.SendInvitation(ctx, ports.InvitationMessage{Clinic: clinic, Invitation: inv.ID, To: email, Role: role, ClinicName: info.Name, Link: link}); err != nil {
		return Invited{}, fmt.Errorf("identity: the invitation could not be sent: %w", err)
	}
	return Invited{Invitation: inv.ID, ExpiresAt: inv.ExpiresAt}, nil
}

// A TeamMember is a person on the clinic's team page.
type TeamMember struct {
	User               ids.ID
	Name               string
	Email              string
	Roles              []domain.Role
	ClinicalAccess     bool
	ClinicWideClinical bool
}

// Team lists the people who hold a role at the actor's clinic. It needs staff.manage like the changes
// it leads to, which asks for a recent second-factor sign-in.
func (s *Staff) Team(ctx context.Context) ([]TeamMember, error) {
	a, err := actor(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.Authz.Can(ctx, s.Manage, authz.Resource{Kind: authz.KindUser, Clinic: a.Clinic, TargetRole: domain.Reception}); err != nil {
		return nil, err
	}
	var rows []ports.MemberRow
	if err := s.Store.InTx(ctx, a.Clinic, func(tx ports.StaffTx) error {
		var err error
		rows, err = tx.Members(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	out := make([]TeamMember, 0, len(rows))
	for _, r := range rows {
		email, err := s.People.Open(ctx, r.EmailSealed)
		if err != nil {
			return nil, err
		}
		out = append(out, TeamMember{User: r.User.ID, Name: r.User.DisplayName, Email: string(email), Roles: r.Membership.Roles,
			ClinicalAccess: r.Membership.ClinicalAccess, ClinicWideClinical: r.Membership.ClinicWideClinical})
	}
	return out, nil
}

// SetRoles makes a member's roles and switches exactly change. An empty set removes them from the
// clinic. The actor needs staff.manage for every role the change adds or takes away, so an admin
// cannot make or unmake an owner or an admin, and the clinic always keeps an active owner. The
// person's sessions at the clinic end, so the change applies at once.
func (s *Staff) SetRoles(ctx context.Context, user ids.ID, change domain.RoleChange) error {
	a, err := actor(ctx)
	if err != nil {
		return err
	}
	if err := change.Validate(); err != nil {
		return err
	}
	removed := len(change.Roles) == 0
	if !removed { // taking access away is protective and stays allowed; giving it is not
		info, err := s.Clinics.StaffClinic(ctx, a.Clinic)
		if err != nil {
			return err
		}
		if info.Locked {
			return ErrClinicLocked
		}
	}
	now := s.Clock.Now()
	err = s.Store.InTx(ctx, a.Clinic, func(tx ports.StaffTx) error {
		// Lock the owners first: two changes that would each leave one owner must not both pass.
		owners, err := tx.ActiveOwners(ctx)
		if err != nil {
			return err
		}
		cur, found, err := tx.MembershipOf(ctx, user)
		if err != nil {
			return err
		}
		if !found || len(cur.Roles) == 0 {
			return ErrNotMember
		}
		touched := map[domain.Role]bool{}
		for _, r := range cur.Roles {
			if !slices.Contains(change.Roles, r) {
				touched[r] = true
			}
		}
		for _, r := range change.Roles {
			if !cur.Has(r) {
				touched[r] = true
			}
		}
		if cur.ClinicalAccess != change.ClinicalAccess {
			touched[domain.Nurse] = true
		}
		if cur.ClinicWideClinical != change.ClinicWideClinical {
			touched[domain.Doctor] = true
		}
		for _, r := range domain.Roles {
			if !touched[r] {
				continue
			}
			if err := s.Authz.Can(ctx, s.Manage, authz.Resource{Kind: authz.KindUser, ID: user, Clinic: a.Clinic, TargetRole: r}); err != nil {
				return err
			}
		}
		if !domain.OwnerSurvives(owners, user, change.Roles) {
			return domain.ErrLastOwner
		}
		m := domain.Membership{User: user, Roles: change.Roles, ClinicalAccess: change.ClinicalAccess, ClinicWideClinical: change.ClinicWideClinical}
		if err := tx.PutMembership(ctx, m, a.ID, now); err != nil {
			return err
		}
		fact, reason := ports.FactStaffRemoved, ""
		why := domain.StaffRemoved
		if !removed {
			top, _ := domain.Highest(change.Roles)
			fact, reason, why = ports.FactStaffRolesChanged, strings.ToUpper(string(top)), domain.StaffRoleChanged
		}
		if err := s.Audit.Record(ctx, tx.DB(), fact, ports.Subject{Kind: "user", ID: user}, reason); err != nil {
			return err
		}
		n, err := tx.EndUserSessions(ctx, user, a.Clinic, now, why)
		if err != nil || n == 0 {
			return err
		}
		return s.Audit.Record(ctx, tx.DB(), ports.FactStaffSessionRevoked, ports.Subject{Kind: "user", ID: user}, string(why))
	})
	if err != nil {
		return err
	}
	if removed {
		s.deactivateIfNoClinics(ctx, user, now)
	}
	return nil
}

// deactivateIfNoClinics turns off a person who no longer works anywhere: their account here, their
// sessions, and their Keycloak account. The database is the authority; a Keycloak that cannot be
// reached is logged, and the person can still do nothing here because they have no membership.
func (s *Staff) deactivateIfNoClinics(ctx context.Context, user ids.ID, now time.Time) {
	var subject string
	err := s.Store.InTx(ctx, ids.ID{}, func(tx ports.StaffTx) error {
		clinics, err := tx.ClinicsOf(ctx, user)
		if err != nil || len(clinics) > 0 {
			return err
		}
		u, ok, err := tx.UserByID(ctx, user)
		if err != nil || !ok {
			return err
		}
		subject = u.Subject
		u.Status = domain.StaffDeactivate
		if err := tx.SaveUser(ctx, u, nil, nil); err != nil {
			return err
		}
		_, err = tx.EndUserSessions(ctx, user, ids.ID{}, now, domain.StaffDeactivated)
		return err
	})
	if err != nil {
		s.Log.Error("identity: could not deactivate a person who left their last clinic", "error", err.Error())
		return
	}
	if subject != "" {
		if err := s.Directory.SetEnabled(ctx, subject, false); err != nil {
			s.Log.Error("identity: could not disable the Keycloak account", "error", err.Error())
		}
	}
}

// RevokeSessions ends all of a member's sessions at the actor's clinic.
func (s *Staff) RevokeSessions(ctx context.Context, user ids.ID) error {
	a, err := actor(ctx)
	if err != nil {
		return err
	}
	now := s.Clock.Now()
	return s.Store.InTx(ctx, a.Clinic, func(tx ports.StaffTx) error {
		m, found, err := tx.MembershipOf(ctx, user)
		if err != nil {
			return err
		}
		if !found || len(m.Roles) == 0 {
			return ErrNotMember
		}
		for _, r := range m.Roles {
			if err := s.Authz.Can(ctx, s.Manage, authz.Resource{Kind: authz.KindUser, ID: user, Clinic: a.Clinic, TargetRole: r}); err != nil {
				return err
			}
		}
		if _, err := tx.EndUserSessions(ctx, user, a.Clinic, now, domain.StaffRevokedByAdmin); err != nil {
			return err
		}
		return s.Audit.Record(ctx, tx.DB(), ports.FactStaffSessionRevoked, ports.Subject{Kind: "user", ID: user}, string(domain.StaffRevokedByAdmin))
	})
}

// --- Tenancy's call --------------------------------------------------------------------------

// ProvisionRequest is what Tenancy gives when it creates a clinic.
type ProvisionRequest struct {
	Clinic      ids.ID
	Slug        string
	DisplayName string
	OwnerEmail  string
}

// ProvisionClinic sets a clinic up on the Identity side: its organisation in Keycloak and the owner's
// invitation. Only the platform operator may call it. Calling it again for a clinic whose owner has
// already joined does nothing; calling it again before that sends a fresh invitation (the earlier
// link keeps working until it expires or is used), because a link cannot be recovered to be sent
// again.
func (s *Staff) ProvisionClinic(ctx context.Context, r ProvisionRequest) error {
	p, ok := principal.From(ctx)
	if !ok || p.Kind != principal.Platform || p.ID.IsZero() {
		return ErrNotPlatform
	}
	email, err := domain.NormalizeEmail(r.OwnerEmail)
	if err != nil {
		return err
	}
	if err := s.Directory.EnsureOrganisation(ctx, r.Clinic, r.Slug, r.DisplayName); err != nil {
		return fmt.Errorf("identity: the Keycloak organisation could not be made: %w", err)
	}
	var joined bool
	if err := s.Store.InTx(ctx, r.Clinic, func(tx ports.StaffTx) error {
		owners, err := tx.ActiveOwners(ctx)
		joined = len(owners) > 0
		return err
	}); err != nil {
		return err
	}
	if joined {
		return nil
	}
	// The platform operator invites the first owner. The trail's write path for the console is
	// Tenancy S2's, so no audit entry is written here (ADR 0009).
	_, err = s.invite(ctx, r.Clinic, email, domain.Owner, p.ID, false)
	return err
}
