package http

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// OwnerService is what the owner's routes need from the use cases. *app.Owner is one.
type OwnerService interface {
	View(ctx context.Context) (app.OwnerView, error)
	RequestClosure(ctx context.Context) (domain.Transition, error)
	StartExport(ctx context.Context) (domain.ExportBundle, error)
	Bundle(ctx context.Context, bundle ids.ID) (domain.ExportBundle, error)
	ConfirmExport(ctx context.Context, bundle ids.ID, typedName string) (domain.Erasure, error)
	Download(ctx context.Context, bundle ids.ID, w io.Writer) error
}

var _ OwnerService = (*app.Owner)(nil)

type owner struct {
	svc OwnerService
	log *slog.Logger
}

// OwnerRoutes returns the clinic owner's routes for the way out (design 4.4: request closure, build and confirm
// the export, download it). Every route is wrapped in guard, which answers for sign-in, the chosen clinic and the
// Origin of a change; the use cases ask whether the person is the clinic's owner, with a fresh second factor for
// anything that changes something or downloads. The clinic is always the signed-in person's, never a parameter.
func OwnerRoutes(svc OwnerService, guard func(http.Handler) http.Handler, log *slog.Logger) []httpx.Route {
	if log == nil {
		log = slog.Default()
	}
	h := &owner{svc: svc, log: log}
	r := func(pattern string, fn http.HandlerFunc) httpx.Route {
		return httpx.Route{Pattern: pattern, Handler: guard(fn)}
	}
	return []httpx.Route{
		r("GET /v1/admin/clinic/exit", h.view),
		r("POST /v1/admin/clinic/closure-request", h.closure),
		r("POST /v1/admin/clinic/exports", h.start),
		r("GET /v1/admin/clinic/exports/{id}", h.bundle),
		r("POST /v1/admin/clinic/exports/{id}/confirm", h.confirm),
		r("GET /v1/admin/clinic/exports/{id}/download", h.download),
	}
}

// fail answers an error from a use case with a status and one word, never the error's text.
func (h *owner) fail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ports.ErrUnauthenticated):
		httpx.Error(w, r, http.StatusUnauthorized, "sign_in")
	case errors.Is(err, ports.ErrStepUp):
		httpx.Error(w, r, http.StatusForbidden, "step_up")
	case errors.Is(err, ports.ErrForbidden):
		httpx.Error(w, r, http.StatusForbidden, "forbidden")
	case errors.Is(err, app.ErrNotFound):
		httpx.Error(w, r, http.StatusNotFound, "not_found")
	case errors.Is(err, app.ErrWrongState):
		httpx.Error(w, r, http.StatusConflict, "wrong_state")
	case errors.Is(err, domain.ErrNameMismatch):
		httpx.Error(w, r, http.StatusUnprocessableEntity, "name_mismatch")
	case errors.Is(err, domain.ErrBundleNotReady):
		httpx.Error(w, r, http.StatusConflict, "bundle_not_ready")
	case errors.Is(err, domain.ErrParticipantMissing):
		httpx.Error(w, r, http.StatusConflict, "modules_missing")
	case errors.Is(err, domain.ErrNoBundleStore):
		httpx.Error(w, r, http.StatusServiceUnavailable, "no_bundle_store")
	case errors.Is(err, domain.ErrTampered):
		h.log.Error("tenancy: an export bundle did not match its checksums", "request_id", httpx.RequestIDOf(r))
		httpx.Error(w, r, http.StatusBadGateway, "bundle_damaged")
	default:
		h.log.Error("tenancy: an owner's request failed", "request_id", httpx.RequestIDOf(r), "error", err)
		httpx.Error(w, r, http.StatusInternalServerError, "internal")
	}
}

type ownerFileOut struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

type ownerModuleOut struct {
	Module string         `json:"module"`
	Done   bool           `json:"done"`
	Files  []ownerFileOut `json:"files"`
}

type ownerBundleOut struct {
	ID          string           `json:"id"`
	Status      string           `json:"status"`
	RequestedAt string           `json:"requested_at"`
	ReadyAt     string           `json:"ready_at,omitempty"`
	ExpiresAt   string           `json:"expires_at,omitempty"`
	ConfirmedAt string           `json:"confirmed_at,omitempty"`
	Modules     []ownerModuleOut `json:"modules"`
}

// ownerBundle is a bundle as the owner sees it: what is in it and how far it got, never who asked for it, where
// the objects are or why a part failed.
func ownerBundle(b domain.ExportBundle) ownerBundleOut {
	out := ownerBundleOut{ID: b.ID.String(), Status: string(b.Status), RequestedAt: iso(b.RequestedAt), ReadyAt: iso(b.ReadyAt),
		ExpiresAt: iso(b.ExpiresAt), ConfirmedAt: iso(b.ConfirmedAt), Modules: []ownerModuleOut{}}
	for _, p := range b.Progress {
		m := ownerModuleOut{Module: p.Module, Done: p.Done, Files: []ownerFileOut{}}
		for _, f := range p.Files {
			m.Files = append(m.Files, ownerFileOut{Name: f.Name, Bytes: f.Bytes})
		}
		out.Modules = append(out.Modules, m)
	}
	return out
}

func ownerErasure(e domain.Erasure) map[string]any {
	return map[string]any{"status": string(e.Status), "confirmed_at": iso(e.ConfirmedAt), "cooling_until": iso(e.CoolingUntil), "finished_at": iso(e.FinishedAt)}
}

func (h *owner) view(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.View(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	bundles := []ownerBundleOut{}
	for _, b := range v.Bundles {
		bundles = append(bundles, ownerBundle(b))
	}
	out := map[string]any{"status": string(v.Status), "mode": string(v.Mode), "can_close": v.CanClose, "export_available": v.Ready, "bundles": bundles}
	if v.Erasure != nil {
		out["erasure"] = ownerErasure(*v.Erasure)
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, out)
}

func (h *owner) closure(w http.ResponseWriter, r *http.Request) {
	t, err := h.svc.RequestClosure(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"status": string(t.To), "mode": string(t.Mode)})
}

// start builds the export. It answers 201 with the bundle when it is READY, and 202 with the bundle and which
// modules are done when a part could not be written; asking again retries only that part.
func (h *owner) start(w http.ResponseWriter, r *http.Request) {
	b, err := h.svc.StartExport(r.Context())
	if errors.Is(err, domain.ErrExportIncomplete) {
		noStore(w)
		httpx.JSON(w, http.StatusAccepted, ownerBundle(b))
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, ownerBundle(b))
}

func (h *owner) bundleID(w http.ResponseWriter, r *http.Request) (ids.ID, bool) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return ids.ID{}, false
	}
	return id, true
}

func (h *owner) bundle(w http.ResponseWriter, r *http.Request) {
	id, ok := h.bundleID(w, r)
	if !ok {
		return
	}
	b, err := h.svc.Bundle(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, ownerBundle(b))
}

func (h *owner) confirm(w http.ResponseWriter, r *http.Request) {
	id, ok := h.bundleID(w, r)
	if !ok {
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &in) {
		return
	}
	e, err := h.svc.ConfirmExport(r.Context(), id, in.Name)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, ownerErasure(e))
}

// zipWriter sets the download's headers when the first byte is written, so an error found before anything is
// written (a part that does not match its checksum) is still an ordinary error answer.
type zipWriter struct {
	w       http.ResponseWriter
	name    string
	started bool
}

func (z *zipWriter) Write(p []byte) (int, error) {
	if !z.started {
		z.started = true
		z.w.Header().Set("Content-Type", "application/zip")
		z.w.Header().Set("Content-Disposition", `attachment; filename="`+z.name+`"`)
		z.w.Header().Set("Cache-Control", "no-store")
		z.w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	return z.w.Write(p)
}

func (h *owner) download(w http.ResponseWriter, r *http.Request) {
	id, ok := h.bundleID(w, r)
	if !ok {
		return
	}
	z := &zipWriter{w: w, name: "afya-poa-export-" + id.String() + ".zip"}
	if err := h.svc.Download(r.Context(), id, z); err != nil {
		if z.started {
			// Part of the zip is on its way: the answer cannot change now. The browser sees a broken file.
			h.log.Error("tenancy: a download stopped part-way", "request_id", httpx.RequestIDOf(r), "error", err)
			return
		}
		h.fail(w, r, err)
	}
}
