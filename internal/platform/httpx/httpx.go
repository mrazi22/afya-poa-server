package httpx

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// A Route is one endpoint of a module: a ServeMux pattern such as "GET /v1/public/clinics/{slug}/entry"
// and the handler for it.
type Route struct {
	Pattern string
	Handler http.Handler
}

// Handler mounts the routes on a new ServeMux and wraps every one in the shared middleware: a request
// id first, then recovery from a panic. Anything the mux itself answers (an unknown path, a wrong
// method) is wrapped too.
func Handler(log *slog.Logger, extra http.Handler, routes ...Route) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	mux := http.NewServeMux()
	if extra != nil {
		mux.Handle("/", extra)
	}
	for _, r := range routes {
		mux.Handle(r.Pattern, r.Handler)
	}
	return RequestID(Recover(log)(mux))
}

// RequestHeader is the response header that carries the request id.
const RequestHeader = "X-Request-Id"

// RequestID gives the request an id of the server's own making (never one the client sent, which
// could be used to forge a trail), puts it in the context for the audit trail and the logs, and
// returns it in the response header.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := ids.New()
		w.Header().Set(RequestHeader, id.String())
		next.ServeHTTP(w, r.WithContext(principal.WithRequest(r.Context(), principal.Request{ID: id})))
	})
}

// RequestIDOf returns the id RequestID gave the request, or the empty string outside one.
func RequestIDOf(r *http.Request) string {
	if id := principal.RequestFrom(r.Context()).ID; !id.IsZero() {
		return id.String()
	}
	return ""
}

// Recover turns a panic in a handler into a 500 that says nothing about it, and logs it with the
// request id. The panic value and stack go to the log, never to the client.
func Recover(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if v := recover(); v != nil {
					if v == http.ErrAbortHandler { //nolint:errorlint // the sentinel is compared by identity on purpose
						panic(v)
					}
					log.Error("a handler panicked", "request_id", RequestIDOf(r), "panic", v, "stack", string(debug.Stack()))
					Error(w, r, http.StatusInternalServerError, "internal")
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// JSON writes v as the response. Nothing the API answers is cached or sniffed: a closed clinic must
// show as closed the moment it is, and a response is never treated as anything but JSON.
func JSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(append(body, '\n'))
}

// Error writes an error response: {"error":{"code":"...","request_id":"..."}}. The code is one short
// word from the API's list (internal, try_again, ...), never the text of a Go error.
func Error(w http.ResponseWriter, r *http.Request, status int, code string) {
	type problem struct {
		Code      string `json:"code"`
		RequestID string `json:"request_id,omitempty"`
	}
	JSON(w, status, struct {
		Error problem `json:"error"`
	}{problem{Code: code, RequestID: RequestIDOf(r)}})
}
