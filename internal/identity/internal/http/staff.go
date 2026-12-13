// Package http serves the identity module's endpoints: the redirects of staff sign-in with Keycloak,
// the signed-in staff member's own session, and the clinic's team.
//
// The browser talks to the API under the web app's own address (the web app's server forwards /auth
// and /v1 to the API), so the session cookie is a first-party cookie with the __Host- prefix:
// Secure, no Domain, Path=/, HttpOnly, SameSite=Lax. Lax is what lets the cookie arrive on the
// redirect back from Keycloak, and what keeps it off cross-site POSTs; every request that changes
// something also has its Origin checked.
package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// The cookies. The names carry __Host-, so a browser refuses to set them from another host or without
// Secure.
const (
	SessionCookie = "__Host-afya_staff"
	StateCookie   = "__Host-afya_state"
)

// Service is what the endpoints need from the use cases. *app.Staff is one.
type Service interface {
	BeginLogin(ctx context.Context, in app.BeginLogin) (app.Redirect, error)
	FinishLogin(ctx context.Context, in app.Callback) (app.StaffSignedIn, error)
	Authenticate(ctx context.Context, token string, activity app.Activity) (context.Context, app.StaffView, error)
	ChooseClinic(ctx context.Context, clinic ids.ID) error
	SignOut(ctx context.Context, postLogout string) (string, error)
	Invite(ctx context.Context, in app.InviteStaff) (app.Invited, error)
	Team(ctx context.Context) ([]app.TeamMember, error)
	SetRoles(ctx context.Context, user ids.ID, change domain.RoleChange) error
	RevokeSessions(ctx context.Context, user ids.ID) error
}

var _ Service = (*app.Staff)(nil)

// Config is how the endpoints reach the browser.
type Config struct {
	// WebBase is the web app's address with no path: where the browser is sent after sign-in and
	// the only Origin that may change anything.
	WebBase string
	Log     *slog.Logger
	Clock   clock.Clock
}

type handler struct {
	svc    Service
	web    string
	origin string
	log    *slog.Logger
	clock  clock.Clock
}

func newHandler(svc Service, cfg Config) (*handler, error) {
	u, err := url.Parse(cfg.WebBase)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("identity: the web address must have a host and no path")
	}
	h := &handler{svc: svc, web: strings.TrimRight(cfg.WebBase, "/"), origin: u.Scheme + "://" + u.Host, log: cfg.Log, clock: cfg.Clock}
	if h.log == nil {
		h.log = slog.Default()
	}
	if h.clock == nil {
		h.clock = clock.System{}
	}
	return h, nil
}

// Routes returns the staff routes.
func Routes(svc Service, cfg Config) ([]httpx.Route, error) {
	h, err := newHandler(svc, cfg)
	if err != nil {
		return nil, err
	}
	r := func(pattern string, fn http.HandlerFunc) httpx.Route {
		return httpx.Route{Pattern: pattern, Handler: fn}
	}
	return []httpx.Route{
		r("GET /auth/login", h.login),
		r("GET /auth/callback", h.callback),
		r("POST /auth/logout", h.signed(h.logout)),
		r("GET /v1/staff/me", h.signed(h.me)),
		r("PUT /v1/staff/active-clinic", h.signed(h.chooseClinic)),
		r("GET /v1/admin/staff", h.signed(h.team)),
		r("POST /v1/admin/staff/invitations", h.signed(h.invite)),
		r("PUT /v1/admin/staff/{user}/roles", h.signed(h.setRoles)),
		r("POST /v1/admin/staff/{user}/revoke-sessions", h.signed(h.revoke)),
	}, nil
}

// Guard is the staff sign-in for another module's routes: it returns a wrapper that lets a request through only
// when it comes from a signed-in staff member working in a clinic. It does what the team's routes do: it checks
// the Origin of anything that changes something, finds the session from the cookie, answers 401 "sign_in" when
// there is none and 409 "choose_clinic" when the person has not chosen a clinic to work in, and hands the request
// on with the actor, the principal and the clinic in its context (so row-level security follows them). What the
// person may do is the module's to ask of Authz; the guard only says who they are.
func Guard(svc Service, cfg Config) (func(http.Handler) http.Handler, error) {
	h, err := newHandler(svc, cfg)
	if err != nil {
		return nil, err
	}
	return func(next http.Handler) http.Handler {
		return h.signed(func(w http.ResponseWriter, r *http.Request, v app.StaffView) {
			if v.Active.IsZero() {
				httpx.Error(w, r, http.StatusConflict, "choose_clinic")
				return
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// --- Sign-in ---------------------------------------------------------------------------------

// login starts a visit to Keycloak. A link to accept an invitation carries the clinic's address and
// the token; they are checked before the browser is sent anywhere.
func (h *handler) login(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	red, err := h.svc.BeginLogin(r.Context(), app.BeginLogin{ReturnTo: q.Get("return_to"), Slug: q.Get("slug"), InviteToken: q.Get("token")})
	switch {
	case errors.Is(err, app.ErrInvitationInvalid):
		h.back(w, r, "invitation")
		return
	case err != nil:
		h.log.Error("identity: staff sign-in could not begin", "request_id", httpx.RequestIDOf(r), "error", err)
		h.back(w, r, "try_again")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: StateCookie, Value: red.StateCookie, Path: "/", Expires: red.Expires, MaxAge: int(domain.LoginLifetime / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	noStore(w)
	http.Redirect(w, r, red.URL, http.StatusFound)
}

// callback is where Keycloak sends the browser back.
func (h *handler) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var cookie string
	if c, err := r.Cookie(StateCookie); err == nil {
		cookie = c.Value
	}
	h.clear(w, StateCookie)
	if q.Get("error") != "" { // the person cancelled, or Keycloak refused them
		h.back(w, r, "failed")
		return
	}
	in, err := h.svc.FinishLogin(r.Context(), app.Callback{Code: q.Get("code"), State: q.Get("state"), StateCookie: cookie})
	switch {
	case errors.Is(err, app.ErrInvitationInvalid):
		h.back(w, r, "invitation")
		return
	case errors.Is(err, app.ErrLoginRefused):
		h.back(w, r, "failed")
		return
	case err != nil:
		h.log.Error("identity: staff sign-in could not finish", "request_id", httpx.RequestIDOf(r), "error", err)
		h.back(w, r, "try_again")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: in.Cookie, Path: "/", Expires: in.ExpiresAt,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	to := h.web + "/staff"
	switch {
	case in.NeedsClinic:
		to = h.web + "/staff/choose-clinic"
	case in.ReturnTo != "":
		to = h.web + in.ReturnTo
	}
	noStore(w)
	http.Redirect(w, r, to, http.StatusFound)
}

// back sends the browser to the web app's sign-in page with one fixed word saying what happened.
func (h *handler) back(w http.ResponseWriter, r *http.Request, problem string) {
	noStore(w)
	http.Redirect(w, r, h.web+"/staff/sign-in?problem="+url.QueryEscape(problem), http.StatusFound)
}

func (h *handler) clear(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

// --- Signed-in endpoints ---------------------------------------------------------------------

type signedHandler func(w http.ResponseWriter, r *http.Request, v app.StaffView)

// signed wraps an endpoint that needs a signed-in staff member. It checks the Origin of anything
// that changes something, finds the session from the cookie, and answers 401 when there is none.
// Only a request that carries X-Afya-Background counts as the page polling on its own, which does not
// keep a session from going idle; any other request is the person doing something.
func (h *handler) signed(fn signedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != h.origin {
			httpx.Error(w, r, http.StatusForbidden, "bad_origin")
			return
		}
		c, err := r.Cookie(SessionCookie)
		if err != nil {
			httpx.Error(w, r, http.StatusUnauthorized, "sign_in")
			return
		}
		activity := app.UserAction
		if r.Header.Get("X-Afya-Background") == "1" {
			activity = app.Background
		}
		ctx, view, err := h.svc.Authenticate(r.Context(), c.Value, activity)
		if errors.Is(err, app.ErrNoStaffSession) {
			h.clear(w, SessionCookie)
			httpx.Error(w, r, http.StatusUnauthorized, "sign_in")
			return
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}
		fn(w, r.WithContext(ctx), view)
	}
}

// fail answers an error from a use case with a status and one word, never the error's text.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, authz.ErrStepUp):
		httpx.Error(w, r, http.StatusForbidden, "step_up")
	case errors.Is(err, authz.ErrForbidden):
		httpx.Error(w, r, http.StatusForbidden, "forbidden")
	case errors.Is(err, app.ErrNotStaff):
		httpx.Error(w, r, http.StatusConflict, "choose_clinic")
	case errors.Is(err, app.ErrClinicLocked):
		httpx.Error(w, r, http.StatusLocked, "clinic_locked")
	case errors.Is(err, app.ErrClinicClosed):
		httpx.Error(w, r, http.StatusForbidden, "clinic_closed")
	case errors.Is(err, app.ErrNotMember):
		httpx.Error(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, domain.ErrLastOwner):
		httpx.Error(w, r, http.StatusConflict, "last_owner")
	case errors.Is(err, domain.ErrBadEmail), errors.Is(err, domain.ErrBadRoles):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
	default:
		h.log.Error("identity: a staff request failed", "request_id", httpx.RequestIDOf(r), "error", err)
		httpx.Error(w, r, http.StatusInternalServerError, "internal")
	}
}

// decode reads a small JSON body and refuses anything it does not know.
func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		httpx.Error(w, r, http.StatusUnsupportedMediaType, "invalid")
		return false
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		httpx.Error(w, r, http.StatusBadRequest, "invalid")
		return false
	}
	return true
}

type clinicJSON struct {
	ID    string   `json:"id"`
	Slug  string   `json:"slug"`
	Name  string   `json:"name"`
	Roles []string `json:"roles"`
	// Banner is the notice for the top of the clinic's pages; empty for none.
	Banner string `json:"banner,omitempty"`
}

func roleNames(roles []domain.Role) []string {
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		out = append(out, string(r))
	}
	return out
}

func timeOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// me tells the page who is signed in and where they may work.
func (h *handler) me(w http.ResponseWriter, r *http.Request, v app.StaffView) {
	clinics := make([]clinicJSON, 0, len(v.Clinics))
	for _, c := range v.Clinics {
		clinics = append(clinics, clinicJSON{ID: c.Clinic.String(), Slug: c.Slug, Name: c.Name, Roles: roleNames(c.Roles), Banner: c.Banner})
	}
	var active any
	if !v.Active.IsZero() {
		active = v.Active.String()
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"user":               map[string]any{"id": v.User.String(), "name": v.Name},
		"clinics":            clinics,
		"active_clinic":      active,
		"roles":              roleNames(v.Roles),
		"needs_clinic":       v.NeedsClinic,
		"mfa_at":             timeOrNil(v.MFAAt),
		"session_expires_at": timeOrNil(v.ExpiresAt),
	})
}

func (h *handler) chooseClinic(w http.ResponseWriter, r *http.Request, _ app.StaffView) {
	var in struct {
		Clinic string `json:"clinic"`
	}
	if !decode(w, r, &in) {
		return
	}
	id, err := ids.Parse(in.Clinic)
	if err != nil {
		httpx.Error(w, r, http.StatusBadRequest, "invalid")
		return
	}
	if err := h.svc.ChooseClinic(r.Context(), id); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"active_clinic": id.String()})
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request, _ app.StaffView) {
	next, err := h.svc.SignOut(r.Context(), h.web+"/")
	h.clear(w, SessionCookie)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"next": next})
}

// --- The team --------------------------------------------------------------------------------

func (h *handler) team(w http.ResponseWriter, r *http.Request, _ app.StaffView) {
	members, err := h.svc.Team(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(members))
	for _, m := range members {
		out = append(out, map[string]any{
			"id": m.User.String(), "name": m.Name, "email": m.Email, "roles": roleNames(m.Roles),
			"clinical_access": m.ClinicalAccess, "clinic_wide_clinical": m.ClinicWideClinical,
		})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"members": out})
}

func (h *handler) invite(w http.ResponseWriter, r *http.Request, _ app.StaffView) {
	var in struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if !decode(w, r, &in) {
		return
	}
	got, err := h.svc.Invite(r.Context(), app.InviteStaff{Email: in.Email, Role: domain.Role(in.Role)})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"invitation": got.Invitation.String(), "expires_at": timeOrNil(got.ExpiresAt)})
}

func (h *handler) setRoles(w http.ResponseWriter, r *http.Request, _ app.StaffView) {
	user, err := ids.Parse(r.PathValue("user"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var in struct {
		Roles              []string `json:"roles"`
		ClinicalAccess     bool     `json:"clinical_access"`
		ClinicWideClinical bool     `json:"clinic_wide_clinical"`
	}
	if !decode(w, r, &in) {
		return
	}
	change := domain.RoleChange{ClinicalAccess: in.ClinicalAccess, ClinicWideClinical: in.ClinicWideClinical}
	for _, name := range in.Roles {
		change.Roles = append(change.Roles, domain.Role(name))
	}
	if err := h.svc.SetRoles(r.Context(), user, change); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"roles": roleNames(change.Roles)})
}

func (h *handler) revoke(w http.ResponseWriter, r *http.Request, _ app.StaffView) {
	user, err := ids.Parse(r.PathValue("user"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	if err := h.svc.RevokeSessions(r.Context(), user); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"revoked": true})
}
