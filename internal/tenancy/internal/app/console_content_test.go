package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

func TestEveryGovernanceChangeNeedsASessionAndAFreshSecondFactorAndIsOnTheTrail(t *testing.T) {
	r := newConsoleRig(t)
	cookie := r.signIn(t)
	signoff := r.signoffInput("BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")
	rel := release("BASE_FORM", "base_form v8", "form v8")

	changes := map[string]func(ctx context.Context) error{
		"RecordSignoff":  func(ctx context.Context) error { _, err := r.c.RecordSignoff(ctx, signoff); return err },
		"ReleaseContent": func(ctx context.Context) error { _, err := r.c.ReleaseContent(ctx, rel); return err },
		"SetCountry":     func(ctx context.Context) error { _, _, err := r.c.SetCountry(ctx, "KE", false, ids.ID{}); return err },
		"SetSetting": func(ctx context.Context) error {
			_, _, err := r.c.SetSetting(ctx, "maintenance_banner", "Back soon", ids.ID{})
			return err
		},
	}
	for name, call := range changes {
		if err := call(context.Background()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s with no session: %v", name, err)
		}
	}
	reads := map[string]func(ctx context.Context) error{
		"Gates":    func(ctx context.Context) error { _, err := r.c.Gates(ctx); return err },
		"Signoffs": func(ctx context.Context) error { _, err := r.c.Signoffs(ctx, domain.SignoffBaseForm); return err },
		"Setting":  func(ctx context.Context) error { _, err := r.c.Setting(ctx, "invoice_due_days"); return err },
	}
	for name, call := range reads {
		if err := call(context.Background()); !errors.Is(err, app.ErrNoConsoleSession) {
			t.Errorf("%s with no session: %v", name, err)
		}
	}

	r.clock.Advance(domain.StepUpWindow + time.Minute)
	stale := r.session(t, cookie)
	for name, call := range changes {
		if err := call(stale); !errors.Is(err, app.ErrStepUp) {
			t.Errorf("%s with a stale factor: %v", name, err)
		}
	}
	// A stale factor still reads: looking at a gate opens nothing.
	for name, call := range reads {
		if err := call(stale); err != nil {
			t.Errorf("%s with a stale factor: %v", name, err)
		}
	}
	if len(r.facts.Recorded()) != 1 || len(r.content.Events()) != 0 { // the sign-in only
		t.Fatalf("refused calls left %d facts and %d events", len(r.facts.Recorded()), len(r.content.Events()))
	}

	cookie = r.signIn(t)
	ctx := r.session(t, cookie)
	before := len(r.facts.Recorded())
	s, err := r.c.RecordSignoff(ctx, signoff)
	if err != nil {
		t.Fatal(err)
	}
	released, err := r.c.ReleaseContent(ctx, rel)
	if err != nil || released.SignoffID != s.ID {
		t.Fatal(released, err)
	}
	ke := r.signoffInput("COUNTRY", "country:KE", "KE", "LAWYER")
	ke.Signer = "Ms Achieng"
	kes, err := r.c.RecordSignoff(ctx, ke)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.c.SetCountry(ctx, "KE", true, kes.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.c.SetCountry(ctx, "KE", false, ids.ID{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.c.SetSetting(ctx, "maintenance_banner", "Back soon", ids.ID{}); err != nil {
		t.Fatal(err)
	}
	// Asking for what already is writes no entry.
	if _, changed, err := r.c.SetSetting(ctx, "maintenance_banner", "Back soon", ids.ID{}); err != nil || changed {
		t.Fatal(changed, err)
	}
	want := []struct {
		fact    ports.Fact
		kind    string
		subject ids.ID
	}{
		{ports.FactSignoffRecorded, "signoff", s.ID},
		{ports.FactContentReleased, "release", released.ID},
		{ports.FactSignoffRecorded, "signoff", kes.ID},
		{ports.FactCountryEnabled, "", ids.ID{}},
		{ports.FactCountryDisabled, "", ids.ID{}},
		{ports.FactSettingChanged, "", ids.ID{}},
	}
	rec := r.facts.Recorded()[before:]
	if len(rec) != len(want) {
		t.Fatalf("the trail has %d entries, want %d: %+v", len(rec), len(want), rec)
	}
	for i, w := range want {
		if rec[i].Fact != w.fact || rec[i].Subject.Kind != w.kind || rec[i].Subject.ID != w.subject || rec[i].Principal.ID != r.op.ID {
			t.Errorf("entry %d: %+v, want %+v", i, rec[i], w)
		}
	}

	// With the trail down, nothing changes.
	r.facts.Err = errors.New("audit is down")
	if _, err := r.c.RecordSignoff(ctx, r.signoffInput("EMERGENCY_NUMBERS", "numbers", "999", "PHYSICIAN_ADVISER")); err == nil {
		t.Error("a sign-off was recorded with the trail down")
	}
	if _, _, err := r.c.SetSetting(ctx, "invoice_due_days", "30", ids.ID{}); err == nil {
		t.Error("a setting changed with the trail down")
	}
	r.facts.Err = nil
	if got, _ := r.content.Signoffs(ctx, domain.SignoffEmergencyNumbers, 5); len(got) != 0 {
		t.Errorf("%d sign-offs without an entry", len(got))
	}
	if v, _ := r.c.Setting(ctx, "invoice_due_days"); v.Set {
		t.Errorf("the setting changed without an entry: %+v", v)
	}
	// The gate is not read here, and an unknown key is not a setting.
	for _, key := range []string{"real_data_allowed", "nothing"} {
		if _, err := r.c.Setting(ctx, key); !errors.Is(err, app.ErrUnknownSetting) {
			t.Errorf("Setting(%s): %v", key, err)
		}
	}
}
