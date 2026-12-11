// Package http serves the tenancy module's endpoints. Today that is the public entry page of a
// clinic; the admin and console endpoints come with the steps that build them.
package http

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// Entries is what the entry page needs from the use cases.
type Entries interface {
	Entry(ctx context.Context, rawSlug string) (app.EntryPage, error)
}

// Routes returns the module's public routes.
func Routes(e Entries, log *slog.Logger) []httpx.Route {
	if log == nil {
		log = slog.Default()
	}
	h := entry{entries: e, log: log}
	return []httpx.Route{{Pattern: "GET /v1/public/clinics/{slug}/entry", Handler: http.HandlerFunc(h.serve)}}
}

type entry struct {
	entries Entries
	log     *slog.Logger
}

// unavailable is what every address that is not a clinic a visitor may see answers, byte for byte:
// no name, no phone, no hint whether the address ever belonged to anyone.
type unavailable struct {
	State domain.Entry `json:"state"`
}

// page is the answer for a clinic that is open, not open yet, or not taking new consultations.
type page struct {
	State domain.Entry `json:"state"`
	Name  string       `json:"name"`
	Phone string       `json:"phone,omitempty"`
	Demo  bool         `json:"demo"`
}

// serve answers GET /v1/public/clinics/{slug}/entry for the web page at /c/{slug}. The status is
// 200 for every state, because the state is the answer: the page decides what it shows and with
// what status. Only a registry that cannot be read is an error, and then the page must say "try
// again", not "this page is not available".
func (h entry) serve(w http.ResponseWriter, r *http.Request) {
	got, err := h.entries.Entry(r.Context(), r.PathValue("slug"))
	if err != nil {
		h.log.Error("tenancy: the entry page could not be read", "request_id", httpx.RequestIDOf(r), "error", err)
		httpx.Error(w, r, http.StatusServiceUnavailable, "try_again")
		return
	}
	if got.State == domain.EntryUnavailable {
		httpx.JSON(w, http.StatusOK, unavailable{State: domain.EntryUnavailable})
		return
	}
	httpx.JSON(w, http.StatusOK, page{State: got.State, Name: got.Name, Phone: got.Phone, Demo: got.Demo})
}
