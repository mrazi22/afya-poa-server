package httpx_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func serve(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestEveryResponseCarriesAFreshRequestIDTheClientCannotChoose(t *testing.T) {
	var inside string
	h := httpx.Handler(nil, nil, httpx.Route{Pattern: "GET /ping", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inside = httpx.RequestIDOf(r)
		httpx.JSON(w, 200, map[string]string{"ok": "yes"})
	})})
	req := httptest.NewRequest("GET", "/ping", nil)
	req.Header.Set("X-Request-Id", "i-chose-this")
	rec := serve(t, h, req)
	got := rec.Header().Get(httpx.RequestHeader)
	if _, err := ids.Parse(got); err != nil || got == "i-chose-this" || got != inside {
		t.Errorf("header %q, inside %q", got, inside)
	}
	if other := serve(t, h, httptest.NewRequest("GET", "/ping", nil)).Header().Get(httpx.RequestHeader); other == got {
		t.Error("two requests share an id")
	}
	// Answers of the mux itself carry one too.
	if rec := serve(t, h, httptest.NewRequest("GET", "/nowhere", nil)); rec.Code != 404 || rec.Header().Get(httpx.RequestHeader) == "" {
		t.Errorf("unknown path: %d, header %q", rec.Code, rec.Header().Get(httpx.RequestHeader))
	}
	if rec := serve(t, h, httptest.NewRequest("POST", "/ping", nil)); rec.Code != 405 {
		t.Errorf("wrong method: %d", rec.Code)
	}
}

func TestAPanicBecomesAnEmptyInternalErrorAndIsLogged(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	h := httpx.Handler(log, nil, httpx.Route{Pattern: "GET /boom", Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("secret detail: +254722000000")
	})})
	rec := serve(t, h, httptest.NewRequest("GET", "/boom", nil))
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != 500 || strings.Contains(string(body), "secret") || !strings.Contains(string(body), `"code":"internal"`) {
		t.Errorf("%d %s", rec.Code, body)
	}
	if !strings.Contains(string(body), rec.Header().Get(httpx.RequestHeader)) {
		t.Errorf("the body does not carry the request id: %s", body)
	}
	if !strings.Contains(logs.String(), "secret detail") || !strings.Contains(logs.String(), rec.Header().Get(httpx.RequestHeader)) {
		t.Errorf("the panic was not logged with its request id: %s", logs.String())
	}
}

func TestJSONIsNeverCachedOrSniffed(t *testing.T) {
	rec := httptest.NewRecorder()
	httpx.JSON(rec, 200, map[string]int{"a": 1})
	h := rec.Header()
	if h.Get("Content-Type") != "application/json; charset=utf-8" || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers = %v", h)
	}
	if rec.Body.String() != "{\"a\":1}\n" {
		t.Errorf("body = %q", rec.Body.String())
	}
}
