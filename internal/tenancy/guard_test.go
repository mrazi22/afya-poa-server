package tenancy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
)

// modes answers Mode from a table and nothing else: the guard calls nothing more.
type modes struct {
	tenancy.Tenancy
	by  map[ids.ID]tenancy.Mode
	err error
}

func (m modes) Mode(_ context.Context, c ids.ID) (tenancy.Mode, error) {
	if m.err != nil {
		return "", m.err
	}
	mode, ok := m.by[c]
	if !ok {
		return "", tenancy.ErrNotFound
	}
	return mode, nil
}

func serve(t *testing.T, g func(http.Handler) http.Handler, ctx context.Context) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	ran := false
	h := g(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ran = true; w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequest("POST", "/x", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w, ran
}

func TestTheGuardRunsTheHandlerOnlyForACommandTheModeAllows(t *testing.T) {
	clinic := ids.New()
	tn := modes{by: map[ids.ID]tenancy.Mode{clinic: tenancy.ModeWindDown}}
	ctx := tenant.With(context.Background(), clinic)

	for class, want := range map[tenancy.Class]int{
		tenancy.ClassRead: 204, tenancy.ClassWork: 204, tenancy.ClassBilling: 204, tenancy.ClassStart: 423,
	} {
		w, ran := serve(t, tenancy.Guard(tn, class, nil), ctx)
		if w.Code != want || ran != (want == 204) {
			t.Errorf("%s in WIND_DOWN: %d, ran %v", class, w.Code, ran)
		}
	}
	// What is refused says which mode, so the page can say the right thing, and is never cached.
	w, _ := serve(t, tenancy.Guard(tn, tenancy.ClassStart, nil), ctx)
	var body struct{ Error struct{ Code, Mode string } }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Code != "clinic_locked" || body.Error.Mode != "WIND_DOWN" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%d %s", w.Code, w.Body.String())
	}
	// A suspension holds the moment it is made: the next request sees it.
	tn.by[clinic] = tenancy.ModeReadOnly
	if w, ran := serve(t, tenancy.Guard(tn, tenancy.ClassWork, nil), ctx); w.Code != 423 || ran {
		t.Errorf("WORK in READ_ONLY: %d, ran %v", w.Code, ran)
	}
	tn.by[clinic] = tenancy.ModeSealed
	if w, ran := serve(t, tenancy.Guard(tn, tenancy.ClassRead, nil), ctx); w.Code != 423 || ran {
		t.Errorf("READ in SEALED: %d, ran %v", w.Code, ran)
	}
	if w, ran := serve(t, tenancy.Guard(tn, tenancy.ClassExport, nil), ctx); w.Code != 204 || !ran {
		t.Errorf("EXPORT in SEALED: %d, ran %v", w.Code, ran)
	}
}

func TestTheGuardFailsClosedWhenItCannotTellWhatTheClinicIs(t *testing.T) {
	clinic := ids.New()
	tn := modes{by: map[ids.ID]tenancy.Mode{clinic: tenancy.ModeNormal}}

	// No clinic in the request, and a clinic nobody knows, look the same.
	if w, ran := serve(t, tenancy.Guard(tn, tenancy.ClassRead, nil), context.Background()); w.Code != 404 || ran {
		t.Errorf("no clinic: %d, ran %v", w.Code, ran)
	}
	if w, ran := serve(t, tenancy.Guard(tn, tenancy.ClassRead, nil), tenant.With(context.Background(), ids.New())); w.Code != 404 || ran {
		t.Errorf("an unknown clinic: %d, ran %v", w.Code, ran)
	}
	// A registry that cannot be read is not "allowed", and what it said is logged, not shown.
	var logs bytes.Buffer
	down := modes{err: errors.New("connection to 10.0.0.5 refused")}
	w, ran := serve(t, tenancy.Guard(down, tenancy.ClassRead, slog.New(slog.NewTextHandler(&logs, nil))), tenant.With(context.Background(), clinic))
	if w.Code != 503 || ran || strings.Contains(w.Body.String(), "10.0.0.5") || !strings.Contains(logs.String(), "10.0.0.5") {
		t.Errorf("a registry that is down: %d, ran %v, body %s, log %s", w.Code, ran, w.Body.String(), logs.String())
	}
	// A class nobody defined is refused even in NORMAL.
	if w, ran := serve(t, tenancy.Guard(tn, tenancy.Class("MYSTERY"), nil), tenant.With(context.Background(), clinic)); w.Code != 423 || ran {
		t.Errorf("an unknown class: %d, ran %v", w.Code, ran)
	}
}
