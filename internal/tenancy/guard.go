package tenancy

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// Guard returns a middleware that refuses a command the clinic's mode does not allow, before the handler
// runs (design 6.1). The clinic is the one in the request's context (internal/platform/tenant), so it
// belongs after whatever finds the clinic from the session or the entry link. The mode is read from the
// registry on every request: a suspension holds the moment it is made.
//
// Every route that changes or shows a clinic's data wraps its handler with the class of what it does:
//
//	mux.Handle("POST /v1/admin/consults", tenancy.Guard(t, tenancy.ClassStart, log)(h))
//
// A refused command answers 423 with {"error":{"code":"clinic_locked","mode":"READ_ONLY"}}. A request with
// no clinic, or for one that does not exist, is 404 (one page for every reason). A registry that cannot
// be read is 503 and the command does not run: an error is never read as "allowed". A class nobody
// defined is refused.
func Guard(t Tenancy, class Class, log *slog.Logger) func(http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clinic, ok := tenant.From(r.Context())
			if !ok {
				httpx.Error(w, r, http.StatusNotFound, "not_found")
				return
			}
			mode, err := t.Mode(r.Context(), clinic)
			switch {
			case errors.Is(err, ErrNotFound):
				httpx.Error(w, r, http.StatusNotFound, "not_found")
				return
			case err != nil:
				log.Error("tenancy: the clinic's mode could not be read", "request_id", httpx.RequestIDOf(r), "error", err)
				httpx.Error(w, r, http.StatusServiceUnavailable, "try_again")
				return
			case !mode.Allows(class):
				w.Header().Set("Cache-Control", "no-store")
				httpx.JSON(w, http.StatusLocked, map[string]any{"error": map[string]any{
					"code": "clinic_locked", "mode": string(mode), "request_id": httpx.RequestIDOf(r),
				}})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
