package http

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// ExitService is what the exit's routes need from the use cases. *app.Console is one.
type ExitService interface {
	ExitOverview(ctx context.Context, clinic ids.ID) (app.ExitView, error)
	PrepareExport(ctx context.Context, clinic ids.ID) (domain.ExportBundle, error)
	ArchiveClinic(ctx context.Context, clinic ids.ID, note string) (domain.Transition, error)
	ReopenClinic(ctx context.Context, clinic ids.ID, note string) (domain.Transition, error)
	EraseClinic(ctx context.Context, clinic ids.ID, typedName string) error
	ResetDemo(ctx context.Context, clinic ids.ID) error
}

var _ ExitService = (*app.Console)(nil)

func iso(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

type bundleOut struct {
	ID          string      `json:"id"`
	Status      string      `json:"status"`
	RequestedBy string      `json:"requested_by"`
	RequestedAt string      `json:"requested_at"`
	ReadyAt     string      `json:"ready_at,omitempty"`
	ExpiresAt   string      `json:"expires_at,omitempty"`
	ConfirmedBy string      `json:"confirmed_by,omitempty"`
	ConfirmedAt string      `json:"confirmed_at,omitempty"`
	Modules     []moduleOut `json:"modules"`
}

type moduleOut struct {
	Module    string `json:"module"`
	Done      bool   `json:"done"`
	Files     int    `json:"files"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error,omitempty"`
}

func bundleJSON(b domain.ExportBundle) bundleOut {
	out := bundleOut{ID: b.ID.String(), Status: string(b.Status), RequestedBy: b.RequestedBy, RequestedAt: iso(b.RequestedAt), ReadyAt: iso(b.ReadyAt),
		ExpiresAt: iso(b.ExpiresAt), ConfirmedBy: b.ConfirmedBy, ConfirmedAt: iso(b.ConfirmedAt), Modules: []moduleOut{}}
	for _, p := range b.Progress {
		out.Modules = append(out.Modules, moduleOut{Module: p.Module, Done: p.Done, Files: len(p.Files), Attempts: p.Attempts, LastError: p.LastError})
	}
	return out
}

func (h *console) exitID(w http.ResponseWriter, r *http.Request) (ids.ID, bool) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return ids.ID{}, false
	}
	return id, true
}

// exit shows a clinic's bundles and erasure.
func (h *console) exit(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, ok := h.exitID(w, r)
	if !ok {
		return
	}
	v, err := h.svc.ExitOverview(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := map[string]any{"status": string(v.Status), "can_erase": v.CanErase, "missing_modules": append([]string{}, v.Missing...), "bundles": []bundleOut{}}
	bs := []bundleOut{}
	for _, b := range v.Bundles {
		bs = append(bs, bundleJSON(b))
	}
	out["bundles"] = bs
	if e := v.Erasure; e != nil {
		out["erasure"] = map[string]any{
			"status": string(e.Status), "confirmed_at": iso(e.ConfirmedAt), "cooling_until": iso(e.CoolingUntil),
			"started_at": iso(e.StartedAt), "steps_done": append([]string{}, e.StepsDone...), "finished_at": iso(e.FinishedAt),
		}
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, out)
}

// prepareExport builds the clinic's export bundle. It answers 201 with the bundle when it is READY, and 202
// with the bundle and which modules failed when a part could not be written (the call can be repeated).
func (h *console) prepareExport(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, ok := h.exitID(w, r)
	if !ok {
		return
	}
	b, err := h.svc.PrepareExport(r.Context(), id)
	if errors.Is(err, domain.ErrExportIncomplete) {
		noStore(w)
		httpx.JSON(w, http.StatusAccepted, bundleJSON(b))
		return
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, bundleJSON(b))
}

func (h *console) archive(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, ok := h.exitID(w, r)
	if !ok {
		return
	}
	var b lifecycleBody
	if !decode(w, r, &b) {
		return
	}
	t, err := h.svc.ArchiveClinic(r.Context(), id, b.Note)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.lifecycleAnswer(w, t)
}

func (h *console) reopen(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, ok := h.exitID(w, r)
	if !ok {
		return
	}
	var b lifecycleBody
	if !decode(w, r, &b) {
		return
	}
	t, err := h.svc.ReopenClinic(r.Context(), id, b.Note)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.lifecycleAnswer(w, t)
}

type eraseBody struct {
	Name string `json:"name"`
}

// erase erases a clinic: the operator types its name. It answers 502 erase_incomplete when it stopped half-way; pressing it again resumes.
func (h *console) erase(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, ok := h.exitID(w, r)
	if !ok {
		return
	}
	var b eraseBody
	if !decode(w, r, &b) {
		return
	}
	if err := h.svc.EraseClinic(r.Context(), id, b.Name); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"status": string(domain.Deleted)})
}

func (h *console) resetDemo(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, ok := h.exitID(w, r)
	if !ok {
		return
	}
	if err := h.svc.ResetDemo(r.Context(), id); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"reset": true})
}
