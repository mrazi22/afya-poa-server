package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// The console's cookies. The names carry __Host-, so a browser refuses to set them from another host
// or without Secure. Lax lets the cookie arrive on the redirect back from Keycloak and keeps it off
// cross-site POSTs; every request that changes something also has its Origin checked.
const (
	ConsoleSessionCookie = "__Host-afya_console"
	ConsoleStateCookie   = "__Host-afya_console_state"
)

// ConsoleService is what the console's endpoints need. *app.Console is one.
type ConsoleService interface {
	BeginLogin(ctx context.Context) (app.Redirect, error)
	FinishLogin(ctx context.Context, in app.Callback) (app.SignedIn, error)
	Authenticate(ctx context.Context, token string, activity app.Activity) (context.Context, app.OperatorView, error)
	SignOut(ctx context.Context, postLogout string) (string, error)
	CreateClinic(ctx context.Context, in domain.NewClinic) (app.Provisioning, error)
	Provision(ctx context.Context, clinic ids.ID) (app.Provisioning, error)
	List(ctx context.Context, f domain.ListFilter) ([]domain.ClinicSummary, error)
	Clinic(ctx context.Context, clinic ids.ID) (domain.ClinicDetail, error)
	Health(ctx context.Context) (domain.Health, error)
	Alerts(ctx context.Context) (app.AlertReport, error)
	ReissueOwnerInvitation(ctx context.Context, clinic ids.ID) (ports.OwnerInvitation, error)
	OwnerState(ctx context.Context, clinic ids.ID) (ports.OwnerState, error)
	Checklist(ctx context.Context, clinic ids.ID) (app.Checklist, error)
	RecordManualCheck(ctx context.Context, clinic ids.ID, key string, in domain.ManualInput) (domain.ManualCheck, error)
	GoLive(ctx context.Context, clinic ids.ID, typedSlug string) error
	Gate(ctx context.Context, setting string) (app.GateView, error)
	SetGate(ctx context.Context, req app.GateRequest) (app.GateView, error)
	BillingService
	ContentService
	ExitService
}

var _ ConsoleService = (*app.Console)(nil)

// ConsoleConfig is how the console's endpoints reach the browser.
type ConsoleConfig struct {
	// WebBase is the console web app's address with no path: where the browser goes after sign-in and
	// the only Origin that may change anything. The web app's server forwards /auth and /v1/platform to
	// this process, so the cookie is first-party.
	WebBase string
	Log     *slog.Logger
}

type console struct {
	svc    ConsoleService
	web    string
	origin string
	log    *slog.Logger
}

// ConsoleRoutes returns the console's routes.
func ConsoleRoutes(svc ConsoleService, cfg ConsoleConfig) ([]httpx.Route, error) {
	u, err := url.Parse(cfg.WebBase)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || (u.Scheme != "https" && u.Hostname() != "localhost") {
		return nil, errors.New("tenancy: the console's web address must be https (or localhost) with a host and no path")
	}
	h := &console{svc: svc, web: strings.TrimRight(cfg.WebBase, "/"), origin: u.Scheme + "://" + u.Host, log: cfg.Log}
	if h.log == nil {
		h.log = slog.Default()
	}
	r := func(pattern string, fn http.HandlerFunc) httpx.Route {
		return httpx.Route{Pattern: pattern, Handler: fn}
	}
	return []httpx.Route{
		r("GET /auth/login", h.login),
		r("GET /auth/callback", h.callback),
		r("POST /auth/logout", h.signed(h.logout)),
		r("GET /v1/platform/me", h.signed(h.me)),
		r("GET /v1/platform/clinics", h.signed(h.list)),
		r("POST /v1/platform/clinics", h.signed(h.create)),
		r("GET /v1/platform/clinics/{id}", h.signed(h.clinic)),
		r("POST /v1/platform/clinics/{id}/setup", h.signed(h.setup)),
		r("GET /v1/platform/clinics/{id}/owner", h.signed(h.owner)),
		r("POST /v1/platform/clinics/{id}/owner-invitation", h.signed(h.reissue)),
		r("GET /v1/platform/clinics/{id}/checklist", h.signed(h.checklist)),
		r("PUT /v1/platform/clinics/{id}/manual-checks/{key}", h.signed(h.manualCheck)),
		r("POST /v1/platform/clinics/{id}/go-live", h.signed(h.goLive)),
		r("POST /v1/platform/clinics/{id}/suspend", h.signed(h.suspend)),
		r("POST /v1/platform/clinics/{id}/reinstate", h.signed(h.reinstate)),
		r("GET /v1/platform/clinics/{id}/exit", h.signed(h.exit)),
		r("POST /v1/platform/clinics/{id}/exports", h.signed(h.prepareExport)),
		r("POST /v1/platform/clinics/{id}/archive", h.signed(h.archive)),
		r("POST /v1/platform/clinics/{id}/reopen", h.signed(h.reopen)),
		r("POST /v1/platform/clinics/{id}/erase", h.signed(h.erase)),
		r("POST /v1/platform/clinics/{id}/reset", h.signed(h.resetDemo)),
		r("GET /v1/platform/settings/{key}", h.signed(h.setting)),
		r("PUT /v1/platform/settings/{key}", h.signed(h.setSetting)),
		r("GET /v1/platform/plans", h.signed(h.plans)),
		r("PUT /v1/platform/plans/{id}", h.signed(h.savePlan)),
		r("GET /v1/platform/clinics/{id}/billing", h.signed(h.clinicBilling)),
		r("PUT /v1/platform/clinics/{id}/billing-day", h.signed(h.setBillingDay)),
		r("PUT /v1/platform/clinics/{id}/subscription/{item}", h.signed(h.saveItem)),
		r("GET /v1/platform/invoices", h.signed(h.invoices)),
		r("GET /v1/platform/invoices/next-number", h.signed(h.nextNumber)),
		r("POST /v1/platform/invoices/generate", h.signed(h.generate)),
		r("POST /v1/platform/invoices/issue", h.signed(h.issue)),
		r("GET /v1/platform/invoices/{id}", h.signed(h.invoice)),
		r("PUT /v1/platform/invoices/{id}/lines", h.signed(h.editDraft)),
		r("POST /v1/platform/invoices/{id}/void", h.signed(h.voidDraft)),
		r("POST /v1/platform/invoices/{id}/payments", h.signed(h.payment)),
		r("POST /v1/platform/invoices/{id}/credit-note", h.signed(h.creditNote)),
		r("GET /v1/platform/gates", h.signed(h.gates)),
		r("GET /v1/platform/signoffs", h.signed(h.signoffs)),
		r("POST /v1/platform/signoffs", h.signed(h.recordSignoff)),
		r("POST /v1/platform/releases/{kind}", h.signed(h.release)),
		r("PUT /v1/platform/countries/{cc}", h.signed(h.setCountry)),
		r("GET /v1/platform/health", h.signed(h.health)),
		r("GET /v1/platform/alerts", h.signed(h.alerts)),
	}, nil
}

func (h *console) login(w http.ResponseWriter, r *http.Request) {
	red, err := h.svc.BeginLogin(r.Context())
	if err != nil {
		h.log.Error("tenancy: console sign-in could not begin", "request_id", httpx.RequestIDOf(r), "error", err)
		h.back(w, r, "try_again")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: ConsoleStateCookie, Value: red.StateCookie, Path: "/", Expires: red.Expires, MaxAge: int(domain.ConsoleLoginLifetime / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	noStore(w)
	http.Redirect(w, r, red.URL, http.StatusFound)
}

func (h *console) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var cookie string
	if c, err := r.Cookie(ConsoleStateCookie); err == nil {
		cookie = c.Value
	}
	h.clear(w, ConsoleStateCookie)
	if q.Get("error") != "" {
		h.back(w, r, "failed")
		return
	}
	in, err := h.svc.FinishLogin(withClient(r), app.Callback{Code: q.Get("code"), State: q.Get("state"), StateCookie: cookie})
	switch {
	case errors.Is(err, app.ErrLoginRefused):
		h.back(w, r, "failed")
		return
	case err != nil:
		h.log.Error("tenancy: console sign-in could not finish", "request_id", httpx.RequestIDOf(r), "error", err)
		h.back(w, r, "try_again")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: ConsoleSessionCookie, Value: in.Cookie, Path: "/", Expires: in.ExpiresAt,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	noStore(w)
	http.Redirect(w, r, h.web+"/", http.StatusFound)
}

// back sends the browser to the console's sign-in page with one fixed word saying what happened.
func (h *console) back(w http.ResponseWriter, r *http.Request, problem string) {
	noStore(w)
	http.Redirect(w, r, h.web+"/sign-in?problem="+url.QueryEscape(problem), http.StatusFound)
}

func (h *console) clear(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func noStore(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }

type signedHandler func(w http.ResponseWriter, r *http.Request, v app.OperatorView)

// signed wraps an endpoint that needs a signed-in operator. It checks the Origin of anything that
// changes something, finds the session from the cookie and answers 401 when there is none. A request
// with X-Afya-Background counts as the page polling on its own, which does not keep a session alive.
func (h *console) signed(fn signedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != h.origin {
			httpx.Error(w, r, http.StatusForbidden, "bad_origin")
			return
		}
		c, err := r.Cookie(ConsoleSessionCookie)
		if err != nil {
			httpx.Error(w, r, http.StatusUnauthorized, "sign_in")
			return
		}
		activity := app.UserAction
		if r.Header.Get("X-Afya-Background") == "1" {
			activity = app.Background
		}
		ctx := withClient(r)
		ctx, view, err := h.svc.Authenticate(ctx, c.Value, activity)
		if errors.Is(err, app.ErrNoConsoleSession) {
			h.clear(w, ConsoleSessionCookie)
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

// withClient adds the caller's address and device to the request the audit trail will describe. The
// trail keeps only keyed hashes of them. The address is the connection's: behind a proxy the process
// must be given the real one by the proxy layer, never by a header the client can write.
func withClient(r *http.Request) context.Context {
	req := principal.RequestFrom(r.Context())
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		req.IP = host
	}
	req.UserAgent = r.UserAgent()
	return principal.WithRequest(r.Context(), req)
}

// fail answers an error from a use case with a status and one word, never the error's text.
func (h *console) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, app.ErrStepUp):
		httpx.Error(w, r, http.StatusForbidden, "step_up")
	case errors.Is(err, app.ErrNoConsoleSession):
		httpx.Error(w, r, http.StatusUnauthorized, "sign_in")
	case errors.Is(err, app.ErrNotFound):
		httpx.Error(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, domain.ErrSlugTaken):
		httpx.Error(w, r, http.StatusConflict, "slug_taken")
	case errors.Is(err, ports.ErrNoOwnerInvitation):
		httpx.Error(w, r, http.StatusConflict, "no_invitation")
	case errors.Is(err, app.ErrWrongState):
		httpx.Error(w, r, http.StatusConflict, "wrong_state")
	case errors.Is(err, app.ErrUnknownItem), errors.Is(err, app.ErrUnknownSetting):
		httpx.Error(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, domain.ErrNotSignedOff):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "not_signed_off")
	case errors.Is(err, domain.ErrAlreadySignedOff):
		httpx.Error(w, r, http.StatusConflict, "already_recorded")
	case errors.Is(err, domain.ErrAlreadyReleased):
		httpx.Error(w, r, http.StatusConflict, "already_released")
	case errors.Is(err, domain.ErrNameMismatch):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "name_mismatch")
	case errors.Is(err, domain.ErrNotReadyToErase):
		httpx.Error(w, r, http.StatusConflict, "not_ready_to_erase")
	case errors.Is(err, domain.ErrErasureStarted):
		httpx.Error(w, r, http.StatusConflict, "erasure_started")
	case errors.Is(err, domain.ErrRealClinic):
		httpx.Error(w, r, http.StatusConflict, "real_clinic")
	case errors.Is(err, domain.ErrParticipantMissing):
		httpx.Error(w, r, http.StatusConflict, "modules_missing")
	case errors.Is(err, domain.ErrNoBundleStore):
		httpx.Error(w, r, http.StatusServiceUnavailable, "no_bundle_store")
	case errors.Is(err, app.ErrEraseIncomplete):
		httpx.Error(w, r, http.StatusBadGateway, "erase_incomplete")
	case errors.Is(err, domain.ErrConfirmation):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "confirmation")
	case errors.Is(err, ports.ErrGateStale):
		httpx.Error(w, r, http.StatusConflict, "stale")
	case errors.Is(err, app.ErrDuplicateReference):
		httpx.Error(w, r, http.StatusConflict, "duplicate_reference")
	case errors.Is(err, app.ErrNumberStale):
		httpx.Error(w, r, http.StatusConflict, "stale")
	case errors.Is(err, app.ErrOverBalance):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "over_balance")
	case errors.Is(err, app.ErrCreditTooLarge):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "credit_too_large")
	case errors.Is(err, domain.ErrNothingToBill):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "nothing_to_bill")
	case errors.Is(err, ports.ErrIdempotencyMismatch):
		httpx.Error(w, r, http.StatusConflict, "id_in_use")
	case errors.Is(err, domain.ErrInvalid):
		h.invalid(w, r, err)
	default:
		var nr *app.NotReady
		if errors.As(err, &nr) {
			h.notReady(w, r, nr)
			return
		}
		h.log.Error("tenancy: a console request failed", "request_id", httpx.RequestIDOf(r), "error", err)
		httpx.Error(w, r, http.StatusInternalServerError, "internal")
	}
}

// invalid answers a form's problems: the code, and which fields are wrong and why, in words the
// operator can act on (they are the platform's own words, never an echo of what was typed).
func (h *console) invalid(w http.ResponseWriter, r *http.Request, err error) {
	type field struct {
		Field  string `json:"field"`
		Reason string `json:"reason"`
	}
	out := struct {
		Error struct {
			Code      string  `json:"code"`
			RequestID string  `json:"request_id,omitempty"`
			Fields    []field `json:"fields,omitempty"`
		} `json:"error"`
	}{}
	out.Error.Code, out.Error.RequestID = "invalid", httpx.RequestIDOf(r)
	var v *domain.ValidationError
	if errors.As(err, &v) {
		for _, f := range v.Fields {
			out.Error.Fields = append(out.Error.Fields, field{f.Field, f.Reason})
		}
	}
	httpx.JSON(w, http.StatusUnprocessableEntity, out)
}

func (h *console) logout(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	to, err := h.svc.SignOut(r.Context(), h.web+"/sign-in")
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.clear(w, ConsoleSessionCookie)
	httpx.JSON(w, http.StatusOK, map[string]string{"redirect": to})
}

func (h *console) me(w http.ResponseWriter, _ *http.Request, v app.OperatorView) {
	httpx.JSON(w, http.StatusOK, map[string]any{
		"name": v.Name, "fresh": v.Fresh, "auth_time": v.AuthTime.UTC().Format(time.RFC3339), "expires_at": v.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// --- Clinics ----------------------------------------------------------------------------------

type clinicJSON struct {
	ID          string `json:"id"`
	Slug        string `json:"slug"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	LegalName   string `json:"legal_name"`
	DisplayName string `json:"display_name"`
	Country     string `json:"country"`
	CreatedAt   string `json:"created_at"`
	SetupFailed bool   `json:"setup_failed"`
}

func summary(s domain.ClinicSummary) clinicJSON {
	return clinicJSON{ID: s.ID.String(), Slug: s.Slug.String(), Kind: string(s.Kind), Status: string(s.Status), Reason: string(s.Reason),
		LegalName: s.LegalName, DisplayName: s.DisplayName, Country: s.Country, CreatedAt: s.CreatedAt.UTC().Format(time.RFC3339Nano), SetupFailed: s.SetupFailed}
}

func (h *console) list(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	q := r.URL.Query()
	f := domain.ListFilter{Status: domain.Status(q.Get("status")), Kind: domain.Kind(q.Get("kind"))}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
			return
		}
		f.Limit = n
	}
	if v := q.Get("after"); v != "" {
		c, ok := parseCursor(v)
		if !ok {
			httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
			return
		}
		f.After = c
	}
	asked := f.Limit
	if asked == 0 {
		asked = 50
	}
	clinics, err := h.svc.List(r.Context(), f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]clinicJSON, 0, len(clinics))
	for _, c := range clinics {
		out = append(out, summary(c))
	}
	body := map[string]any{"clinics": out, "next": nil}
	if n := len(clinics); n > 0 && n >= min(asked, 200) {
		body["next"] = formatCursor(clinics[n-1])
	}
	httpx.JSON(w, http.StatusOK, body)
}

// A cursor is the last clinic's creation time and id, joined with an underscore.
func formatCursor(c domain.ClinicSummary) string {
	return c.CreatedAt.UTC().Format(time.RFC3339Nano) + "_" + c.ID.String()
}

func parseCursor(s string) (domain.Cursor, bool) {
	at, id, ok := strings.Cut(s, "_")
	if !ok {
		return domain.Cursor{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return domain.Cursor{}, false
	}
	cid, err := ids.Parse(id)
	if err != nil {
		return domain.Cursor{}, false
	}
	return domain.Cursor{CreatedAt: t, ID: cid}, true
}

func (h *console) clinic(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	d, err := h.svc.Clinic(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	type step struct {
		Step      string `json:"step"`
		Status    string `json:"status"`
		Attempts  int    `json:"attempts"`
		LastError string `json:"last_error,omitempty"`
		UpdatedAt string `json:"updated_at"`
	}
	type change struct {
		From   string `json:"from,omitempty"`
		To     string `json:"to"`
		Reason string `json:"reason,omitempty"`
		Note   string `json:"note,omitempty"`
		Actor  string `json:"actor"`
		At     string `json:"at"`
	}
	out := struct {
		clinicJSON
		Timezone     string   `json:"timezone"`
		PublicPhone  string   `json:"public_phone,omitempty"`
		ContactEmail string   `json:"contact_email,omitempty"`
		Address      string   `json:"address,omitempty"`
		FacilityReg  string   `json:"facility_reg_no,omitempty"`
		TaxPIN       string   `json:"tax_pin,omitempty"`
		KeyVersion   int      `json:"key_version"`
		Steps        []step   `json:"steps"`
		History      []change `json:"history"`
	}{clinicJSON: summary(d.ClinicSummary), Timezone: d.Timezone, PublicPhone: d.PublicPhone, ContactEmail: d.ContactEmail,
		Address: d.Address, FacilityReg: d.FacilityReg, TaxPIN: d.TaxPIN, KeyVersion: d.KeyVersion, Steps: []step{}, History: []change{}}
	for _, s := range d.Steps {
		out.Steps = append(out.Steps, step{string(s.Step), string(s.Status), s.Attempts, s.LastError, s.UpdatedAt.UTC().Format(time.RFC3339)})
	}
	for _, c := range d.History {
		out.History = append(out.History, change{string(c.From), string(c.To), c.Reason, c.Note, c.Actor, c.At.UTC().Format(time.RFC3339)})
	}
	httpx.JSON(w, http.StatusOK, out)
}

type provisioningJSON struct {
	Clinic  string `json:"clinic"`
	Slug    string `json:"slug"`
	Created bool   `json:"created"`
	Done    bool   `json:"done"`
	Failed  *struct {
		Step    string `json:"step"`
		Message string `json:"message"`
	} `json:"failed,omitempty"`
	// OwnerInvitation is the link for the clinic's first owner, shown here once: it is not stored.
	OwnerInvitation *invitationJSON `json:"owner_invitation,omitempty"`
}

type invitationJSON struct {
	Link      string `json:"link"`
	ExpiresAt string `json:"expires_at"`
}

func invitation(i ports.OwnerInvitation) *invitationJSON {
	if i.Link == "" {
		return nil
	}
	return &invitationJSON{Link: i.Link, ExpiresAt: i.ExpiresAt.UTC().Format(time.RFC3339)}
}

func provisioning(p app.Provisioning) provisioningJSON {
	out := provisioningJSON{Clinic: p.Clinic.String(), Slug: p.Slug, Created: p.Created, Done: p.Done}
	if p.Failed != nil {
		out.Failed = &struct {
			Step    string `json:"step"`
			Message string `json:"message"`
		}{string(p.Failed.Step), p.Failed.Message}
	}
	if p.OwnerInvitation != nil {
		out.OwnerInvitation = invitation(*p.OwnerInvitation)
	}
	return out
}

// newClinic is the form. Unknown fields are refused, so a misspelt field is an error, not silence.
type newClinic struct {
	ID           string `json:"id"`
	Slug         string `json:"slug"`
	Kind         string `json:"kind"`
	LegalName    string `json:"legal_name"`
	DisplayName  string `json:"display_name"`
	Country      string `json:"country"`
	Timezone     string `json:"timezone"`
	PublicPhone  string `json:"public_phone"`
	ContactEmail string `json:"contact_email"`
	OwnerEmail   string `json:"owner_email"`
	Address      string `json:"address"`
	FacilityReg  string `json:"facility_reg_no"`
	TaxPIN       string `json:"tax_pin"`
}

func (h *console) create(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var f newClinic
	if !decode(w, r, &f) {
		return
	}
	id, err := ids.Parse(f.ID)
	if err != nil {
		id = ids.ID{} // the form's own validation says so with every other problem
	}
	res, err := h.svc.CreateClinic(r.Context(), domain.NewClinic{
		ID: id, Slug: f.Slug, Kind: domain.Kind(f.Kind), LegalName: f.LegalName, DisplayName: f.DisplayName, Country: f.Country,
		Timezone: f.Timezone, PublicPhone: f.PublicPhone, ContactEmail: f.ContactEmail, OwnerEmail: f.OwnerEmail,
		Address: f.Address, FacilityReg: f.FacilityReg, TaxPIN: f.TaxPIN,
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	noStore(w) // the answer may carry the owner's link
	httpx.JSON(w, status, provisioning(res))
}

func (h *console) setup(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	res, err := h.svc.Provision(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w) // the answer may carry the owner's link
	httpx.JSON(w, http.StatusOK, provisioning(res))
}

// owner says whether the clinic's first owner has joined. It carries no address and no link.
func (h *console) owner(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	st, err := h.svc.OwnerState(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := map[string]string{"status": string(st.Status)}
	if !st.At.IsZero() {
		out["at"] = st.At.UTC().Format(time.RFC3339)
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, out)
}

// reissue makes a fresh link for the clinic's first owner and shows it once.
func (h *console) reissue(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	inv, err := h.svc.ReissueOwnerInvitation(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	if inv.Link == "" { // the owner has joined: nothing was written
		httpx.JSON(w, http.StatusOK, map[string]any{"joined": true})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"joined": false, "owner_invitation": invitation(inv)})
}

func (h *console) health(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	hl, err := h.svc.Health(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	byStatus := map[string]int{}
	for _, s := range []domain.Status{domain.PendingSetup, domain.Active, domain.PastDue, domain.Suspended, domain.Archived, domain.Deleted} {
		byStatus[string(s)] = hl.ByStatus[s]
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"at": hl.At.UTC().Format(time.RFC3339), "clinics_by_status": byStatus, "demo_clinics": hl.DemoClinics,
		"pending_over_30_days": hl.PendingOverLimit, "failed_steps": hl.FailedSteps, "stuck_setups": hl.StuckSetups,
		"operators": hl.Operators, "live_sessions": hl.LiveSessions,
	})
}

// alerts lists the alerts that are firing: key, severity, a fixed sentence, a count, the first clinics' ids and the
// runbook to follow. Never a name, a contact or a module's own words.
func (h *console) alerts(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	rep, err := h.svc.Alerts(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(rep.Alerts))
	for _, a := range rep.Alerts {
		clinics := make([]string, len(a.Clinics))
		for i, c := range a.Clinics {
			clinics[i] = c.String()
		}
		out = append(out, map[string]any{"key": string(a.Key), "severity": string(a.Severity), "summary": a.Summary, "count": a.Count, "clinics": clinics, "runbook": "docs/runbooks/" + a.Runbook})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"at": rep.At.UTC().Format(time.RFC3339), "alerts": out})
}

// decode reads a small JSON body and refuses anything it does not know.
func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		httpx.Error(w, r, http.StatusUnsupportedMediaType, "invalid")
		return false
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		httpx.Error(w, r, http.StatusBadRequest, "invalid")
		return false
	}
	return true
}

// --- Going live -------------------------------------------------------------------------------

type blockerJSON struct {
	Source string `json:"source"`
	Module string `json:"module,omitempty"`
	Key    string `json:"key"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

func blockers(bs []domain.Blocker) []blockerJSON {
	out := make([]blockerJSON, 0, len(bs))
	for _, b := range bs {
		out = append(out, blockerJSON{string(b.Source), b.Module, b.Key, b.Title, b.Reason})
	}
	return out
}

// notReady answers a go-live that was refused: every blocker at once.
func (h *console) notReady(w http.ResponseWriter, r *http.Request, nr *app.NotReady) {
	httpx.JSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
		"code": "not_ready", "request_id": httpx.RequestIDOf(r), "blockers": blockers(nr.Blockers),
	}})
}

type checkJSON struct {
	Module   string `json:"module"`
	Key      string `json:"key"`
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"`
	FixLink  string `json:"fix_link,omitempty"`
	Required bool   `json:"required"`
	Status   string `json:"status"`
}

type manualJSON struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Required   bool   `json:"required"`
	Done       bool   `json:"done"`
	Recorded   bool   `json:"recorded"`
	Note       string `json:"note,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
	RecordedBy string `json:"recorded_by,omitempty"`
	RecordedAt string `json:"recorded_at,omitempty"`
}

func manualRow(item domain.ManualItem, required bool, m *domain.ManualCheck) manualJSON {
	out := manualJSON{Key: item.Key, Title: item.Title, Required: required}
	if m != nil {
		out.Recorded, out.Done, out.Note, out.Evidence = true, m.Done, m.Note, m.Evidence
		out.RecordedBy, out.RecordedAt = m.ByName, m.At.UTC().Format(time.RFC3339)
	}
	return out
}

// checklist shows what the clinic needs before it opens. Nothing here is a stored pass: the modules are
// asked when this is called.
func (h *console) checklist(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	c, err := h.svc.Checklist(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	checks := make([]checkJSON, 0, len(c.Checks))
	for _, ck := range c.Checks {
		checks = append(checks, checkJSON{ck.Module, ck.Key, ck.Title, ck.Detail, ck.FixLink, ck.Required, string(ck.Status)})
	}
	manual := make([]manualJSON, 0, len(c.Manual))
	for _, m := range c.Manual {
		manual = append(manual, manualRow(m.Item, m.Required, m.Record))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"clinic":      map[string]string{"id": c.Clinic.String(), "slug": c.Slug, "kind": string(c.Kind), "status": string(c.Status)},
		"can_go_live": c.CanGoLive(), "passed": c.Passed, "total": c.Total,
		"checks": checks, "manual": manual,
		"gate":     map[string]bool{"required": c.GateRequired, "open": c.GateOpen},
		"blockers": blockers(c.Blockers),
	})
}

type manualBody struct {
	Done     bool   `json:"done"`
	Note     string `json:"note"`
	Evidence string `json:"evidence"`
}

func (h *console) manualCheck(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b manualBody
	if !decode(w, r, &b) {
		return
	}
	key := r.PathValue("key")
	m, err := h.svc.RecordManualCheck(r.Context(), id, key, domain.ManualInput{Done: b.Done, Note: b.Note, Evidence: b.Evidence})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	item, _ := domain.ManualItemByKey(key)
	httpx.JSON(w, http.StatusOK, manualRow(item, true, &m))
}

type goLiveBody struct {
	Slug string `json:"slug"`
}

// goLive opens the clinic. The operator types its address; a wrong one is refused before anything is read.
func (h *console) goLive(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b goLiveBody
	if !decode(w, r, &b) {
		return
	}
	if err := h.svc.GoLive(r.Context(), id, b.Slug); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": string(domain.Active)})
}

type signoffBody struct {
	Signer    string `json:"signer"`
	Role      string `json:"role"`
	Reference string `json:"reference"`
	SignedOn  string `json:"signed_on"`
}

func (s signoffBody) input() domain.SignoffInput {
	return domain.SignoffInput{Signer: s.Signer, Role: s.Role, Reference: s.Reference, SignedOn: s.SignedOn}
}

type settingBody struct {
	Value   string `json:"value"`
	Confirm string `json:"confirm"`
	// SignoffID is the sign-off a setting other than the real-data gate rests on (reviews_allowed).
	SignoffID string      `json:"signoff_id"`
	Hosting   signoffBody `json:"hosting_signoff"`
	Consent   signoffBody `json:"consent_signoff"`
}

func gateJSON(v app.GateView) map[string]any {
	affected := make([]map[string]string, 0, len(v.Affected))
	for _, c := range v.Affected {
		affected = append(affected, map[string]string{"id": c.ID.String(), "slug": c.Slug.String(), "display_name": c.DisplayName})
	}
	out := map[string]any{
		"key": v.Setting, "value": strconv.FormatBool(v.Gate.Open), "version": v.Gate.Version,
		"affected_clinics": affected, "confirm_phrase": v.Phrase,
	}
	if v.Gate.Version > 0 {
		out["changed_at"] = v.Gate.ChangedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (h *console) setting(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	if r.PathValue("key") != domain.SettingRealDataAllowed {
		h.genericSetting(w, r)
		return
	}
	v, err := h.svc.Gate(r.Context(), r.PathValue("key"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, gateJSON(v))
}

// setSetting changes a platform setting: today the real-data gate. Opening it needs the two sign-offs
// and the typed phrase; closing needs only the value.
func (h *console) setSetting(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var b settingBody
	if !decode(w, r, &b) {
		return
	}
	if r.PathValue("key") != domain.SettingRealDataAllowed {
		h.setGenericSetting(w, r, b)
		return
	}
	if b.Value != "true" && b.Value != "false" {
		h.invalid(w, r, &domain.ValidationError{Fields: []domain.FieldError{{Field: "value", Reason: "must be true or false"}}})
		return
	}
	v, err := h.svc.SetGate(r.Context(), app.GateRequest{
		Setting: r.PathValue("key"), Open: b.Value == "true", Confirm: b.Confirm, Hosting: b.Hosting.input(), Consent: b.Consent.input(),
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, gateJSON(v))
}
