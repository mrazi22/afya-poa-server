package app_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func (r *rig) signoffInput(kind, ref, content, role string) domain.ContentSignoffInput {
	return domain.ContentSignoffInput{
		Kind: kind, ContentRef: ref, ContentHash: domain.HashOf([]byte(content)).String(),
		Signer: "Dr Wanjiru", Role: role, SignedOn: "2026-12-08", Evidence: "signed email, saved as " + ref + ".pdf",
	}
}

func (r *rig) sign(t *testing.T, kind, ref, content, role string) domain.ContentSignoff {
	t.Helper()
	s, err := r.ct.RecordSignoff(r.operator(), ids.New(), r.signoffInput(kind, ref, content, role), noEntry)
	if err != nil {
		t.Fatalf("sign %s: %v", ref, err)
	}
	return s
}

func release(kind, ref, content string) domain.ReleaseInput {
	return domain.ReleaseInput{Kind: kind, ContentRef: ref, ContentHash: domain.HashOf([]byte(content)).String()}
}

func TestGovernanceIsForTheOperatorAlone(t *testing.T) {
	r := newRig(t)
	staff := principal.With(context.Background(), principal.Principal{Kind: principal.Staff, ID: ids.New()})
	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "staff": staff} {
		for call, run := range map[string]func() error{
			"RecordSignoff": func() error {
				_, err := r.ct.RecordSignoff(ctx, ids.New(), r.signoffInput("BASE_FORM", "v1", "a", "PHYSICIAN_ADVISER"), noEntry)
				return err
			},
			"Release": func() error {
				_, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "v1", "a"), noEntry)
				return err
			},
			"SetCountry": func() error { _, _, err := r.ct.SetCountry(ctx, "KE", false, ids.ID{}, noEntry); return err },
			"SetSetting": func() error {
				_, _, err := r.ct.SetSetting(ctx, "invoice_due_days", "9", ids.ID{}, noEntry)
				return err
			},
			"Gates":    func() error { _, err := r.ct.Gates(ctx); return err },
			"Signoffs": func() error { _, err := r.ct.Signoffs(ctx, domain.SignoffBaseForm); return err },
		} {
			if err := run(); !errors.Is(err, app.ErrNotAllowed) {
				t.Errorf("%s as %s: %v", call, name, err)
			}
		}
	}
	if n := len(r.content.Events()); n != 0 {
		t.Errorf("%d events from refused calls", n)
	}
}

func TestASignoffIsRecordedOnceWithItsEventAndNeverWithoutItsEntry(t *testing.T) {
	r := newRig(t)
	in := r.signoffInput("BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")
	entries := 0
	count := func(context.Context, db.DBTX) error { entries++; return nil }
	s, err := r.ct.RecordSignoff(r.operator(), ids.New(), in, count)
	if err != nil || entries != 1 || s.RecordedBy != r.op.ID || !s.RecordedAt.Equal(r.clock.Now()) {
		t.Fatalf("%+v, %d entries, %v", s, entries, err)
	}
	if ev := r.content.Events(); len(ev) != 1 || ev[0].Type != "signoff.recorded" {
		t.Errorf("events %+v", ev)
	}
	// The same person, the same content, recorded twice: refused, whatever the case of the name.
	in.Signer = "DR WANJIRU"
	if _, err := r.ct.RecordSignoff(r.operator(), ids.New(), in, count); !errors.Is(err, app.ErrAlreadySignedOff) || entries != 1 {
		t.Errorf("twice: %v, %d entries", err, entries)
	}
	// A second signer of the same content is another sign-off.
	in.Signer = "Dr Otieno"
	if _, err := r.ct.RecordSignoff(r.operator(), ids.New(), in, count); err != nil {
		t.Errorf("a second signer: %v", err)
	}
	// Nothing is recorded when the form is wrong or the entry cannot be written.
	bad := in
	bad.Role = "LAWYER"
	if _, err := r.ct.RecordSignoff(r.operator(), ids.New(), bad, count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a lawyer approving a form: %v", err)
	}
	before := len(r.content.Events())
	boom := errors.New("the trail is down")
	other := r.signoffInput("EMERGENCY_NUMBERS", "numbers v2", "999", "PHYSICIAN_ADVISER")
	if _, err := r.ct.RecordSignoff(r.operator(), ids.New(), other, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
		t.Errorf("a failing entry: %v", err)
	}
	if got, _ := r.content.Signoffs(r.operator(), domain.SignoffEmergencyNumbers, 10); len(got) != 0 || len(r.content.Events()) != before {
		t.Errorf("a sign-off exists without its entry: %+v", got)
	}
}

func TestContentIsReleasedOnlyOnASignoffForExactlyThatVersion(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	entries := 0
	count := func(context.Context, db.DBTX) error { entries++; return nil }

	// Nothing is signed yet.
	if _, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "base_form v8", "form v8"), count); !errors.Is(err, app.ErrNotSignedOff) {
		t.Fatalf("an unsigned release: %v", err)
	}
	signed := r.sign(t, "BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")
	// The content changed after it was signed: the hash differs, so the release stops.
	if _, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "base_form v8", "form v8, one word changed"), count); !errors.Is(err, app.ErrNotSignedOff) {
		t.Errorf("changed content: %v", err)
	}
	// The same bytes under another kind are not signed either.
	if _, err := r.ct.Release(ctx, ids.New(), release("EMERGENCY_NUMBERS", "numbers", "form v8"), count); !errors.Is(err, app.ErrNotSignedOff) {
		t.Errorf("the same content as another kind: %v", err)
	}
	if entries != 0 || len(r.content.Events()) != 1 { // the sign-off's own event
		t.Fatalf("refused releases left %d entries and %d events", entries, len(r.content.Events()))
	}

	id := ids.New()
	rel, err := r.ct.Release(ctx, id, release("BASE_FORM", "base_form v8", "form v8"), count)
	if err != nil || rel.ID != id || rel.SignoffID != signed.ID || rel.ReleasedBy != r.op.ID || entries != 1 {
		t.Fatalf("release: %+v, %d entries, %v", rel, entries, err)
	}
	ev := r.content.Events()
	if len(ev) != 2 || ev[1].Type != "content.released" {
		t.Fatalf("events %+v", ev)
	}
	if p := ev[1].Payload.(domain.ContentReleasedEvent); p.ReleaseID != id || p.SignoffID != signed.ID || p.Hash != domain.HashOf([]byte("form v8")).String() || p.Kind != domain.SignoffBaseForm {
		t.Errorf("payload %+v", p)
	}
	// A version goes once.
	if _, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "base_form v8", "form v8"), count); !errors.Is(err, app.ErrAlreadyReleased) || entries != 1 {
		t.Errorf("again: %v, %d entries", err, entries)
	}
	// A decision is approved, never released.
	r.sign(t, "COUNTRY", "country:KE", "KE", "LAWYER")
	if _, err := r.ct.Release(ctx, ids.New(), release("COUNTRY", "country:KE", "KE"), count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("releasing a country: %v", err)
	}
	// A failing entry undoes the release, and the version can still go afterwards.
	r.sign(t, "BASE_FORM", "base_form v9", "form v9", "PHYSICIAN_ADVISER")
	boom := errors.New("the trail is down")
	if _, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "base_form v9", "form v9"), func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("a failing entry: %v", err)
	}
	if got, _ := r.content.Releases(ctx, domain.SignoffBaseForm, 10); len(got) != 1 {
		t.Errorf("%d releases after a failed one", len(got))
	}
	if _, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "base_form v9", "form v9"), count); err != nil {
		t.Errorf("the retry: %v", err)
	}
}

func TestACountryOpensOnlyOnTheLawyersSignoffForThatCountry(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	entries := 0
	count := func(context.Context, db.DBTX) error { entries++; return nil }

	if _, _, err := r.ct.SetCountry(ctx, "KE", true, ids.ID{}, count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("no sign-off: %v", err)
	}
	if _, _, err := r.ct.SetCountry(ctx, "KENYA", true, ids.New(), count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a long code: %v", err)
	}
	ke := r.sign(t, "COUNTRY", "country:KE", "KE", "LAWYER")
	// The Kenyan sign-off does not open Uganda; a sign-off nobody recorded opens nothing; a sign-off of
	// another kind opens nothing.
	other := r.sign(t, "REVIEWS_CLEARANCE", "reviews_allowed", "reviews", "LAWYER")
	for name, id := range map[string]ids.ID{"another country's": ke.ID, "unknown": ids.New(), "another kind's": other.ID} {
		if _, _, err := r.ct.SetCountry(ctx, "UG", true, id, count); !errors.Is(err, app.ErrNotSignedOff) {
			t.Errorf("%s sign-off: %v", name, err)
		}
	}
	if got, _ := r.content.OpenCountries(ctx); len(got) != 0 || entries != 0 {
		t.Fatalf("open %v after refusals, %d entries", got, entries)
	}

	p, changed, err := r.ct.SetCountry(ctx, " ke ", true, ke.ID, count)
	if err != nil || !changed || p.Country != "KE" || !p.Allowed || p.SignoffID != ke.ID || p.Version != 1 || entries != 1 {
		t.Fatalf("open: %+v %v %v, %d entries", p, changed, err, entries)
	}
	// The same state again writes nothing.
	if _, changed, err := r.ct.SetCountry(ctx, "KE", true, ke.ID, count); err != nil || changed || entries != 1 {
		t.Errorf("again: %v %v, %d entries", changed, err, entries)
	}
	if got, _ := r.content.OpenCountries(ctx); !slices.Equal(got, []string{"KE"}) {
		t.Errorf("open %v", got)
	}
	// Closing needs no sign-off; a country nobody opened closes quietly.
	if p, changed, err := r.ct.SetCountry(ctx, "KE", false, ke.ID, count); err != nil || !changed || p.Allowed || !p.SignoffID.IsZero() || p.Version != 2 || entries != 2 {
		t.Errorf("close: %+v %v %v, %d entries", p, changed, err, entries)
	}
	if _, changed, err := r.ct.SetCountry(ctx, "TZ", false, ids.ID{}, count); err != nil || changed || entries != 2 {
		t.Errorf("closing a country nobody opened: %v %v", changed, err)
	}
	if got, _ := r.content.OpenCountries(ctx); len(got) != 0 {
		t.Errorf("open %v", got)
	}
	var types []string
	for _, e := range r.content.Events() {
		if strings.HasPrefix(e.Type, "country.") {
			types = append(types, e.Type)
		}
	}
	if !slices.Equal(types, []string{"country.enabled", "country.disabled"}) {
		t.Errorf("events %v", types)
	}
	if log := r.content.CountryLog(); len(log) != 2 || log[0].SignoffID != ke.ID || !log[1].SignoffID.IsZero() {
		t.Errorf("history %+v", log)
	}
}

func TestSettingsChangeOnTheirOwnTermsAndTheGateIsNotAmongThem(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	entries := 0
	count := func(context.Context, db.DBTX) error { entries++; return nil }

	// The gate has its own page.
	if _, _, err := r.ct.SetSetting(ctx, "real_data_allowed", "true", ids.ID{}, count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("the gate: %v", err)
	}
	if _, _, err := r.ct.SetSetting(ctx, "no_such_setting", "1", ids.ID{}, count); !errors.Is(err, app.ErrUnknownSetting) {
		t.Errorf("an unknown key: %v", err)
	}
	if _, _, err := r.ct.SetSetting(ctx, "invoice_due_days", "90", ids.ID{}, count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("a due date three months away: %v", err)
	}
	// Opening reviews needs the lawyer's clearance, for exactly that switch.
	if _, _, err := r.ct.SetSetting(ctx, "reviews_allowed", "true", ids.ID{}, count); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("opening reviews with no sign-off: %v", err)
	}
	country := r.sign(t, "COUNTRY", "country:KE", "KE", "LAWYER")
	wrongRef := r.sign(t, "REVIEWS_CLEARANCE", "something_else", "x", "LAWYER")
	for name, id := range map[string]ids.ID{"a country's": country.ID, "a clearance of something else": wrongRef.ID, "an unknown one": ids.New()} {
		if _, _, err := r.ct.SetSetting(ctx, "reviews_allowed", "true", id, count); !errors.Is(err, app.ErrNotSignedOff) {
			t.Errorf("%s sign-off: %v", name, err)
		}
	}
	if entries != 0 {
		t.Fatalf("%d entries after refusals", entries)
	}
	clearance := r.sign(t, "REVIEWS_CLEARANCE", "reviews_allowed", "reviews", "LAWYER")
	v, changed, err := r.ct.SetSetting(ctx, "reviews_allowed", "true", clearance.ID, count)
	if err != nil || !changed || v.Value != "true" || v.Version != 1 || !v.Set || entries != 1 {
		t.Fatalf("open reviews: %+v %v %v", v, changed, err)
	}
	if log := r.content.SettingLog(); len(log) != 1 || log[0].SignoffID != clearance.ID {
		t.Errorf("history %+v", log)
	}
	// Closing it needs nothing, and the same value twice writes nothing.
	if v, changed, err := r.ct.SetSetting(ctx, "reviews_allowed", "false", ids.ID{}, count); err != nil || !changed || v.Value != "false" || v.Version != 2 {
		t.Errorf("close reviews: %+v %v %v", v, changed, err)
	}
	if _, changed, err := r.ct.SetSetting(ctx, "reviews_allowed", "false", ids.ID{}, count); err != nil || changed || entries != 2 {
		t.Errorf("closing twice: %v %v, %d entries", changed, err, entries)
	}
	// The others need no sign-off.
	if v, changed, err := r.ct.SetSetting(ctx, "maintenance_banner", " Back at 6 pm ", ids.ID{}, count); err != nil || !changed || v.Value != "Back at 6 pm" {
		t.Errorf("a notice: %+v %v %v", v, changed, err)
	}
	// A default is a default: setting the default value the first time still saves it (a version 1 nobody
	// had before), unless it equals what is already in force.
	if _, changed, _ := r.ct.SetSetting(ctx, "invoice_due_days", "7", ids.ID{}, count); changed {
		t.Error("saving the default changed nothing, but was recorded")
	}
	// A failing entry undoes the change.
	boom := errors.New("the trail is down")
	if _, _, err := r.ct.SetSetting(ctx, "invoice_due_days", "10", ids.ID{}, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("a failing entry: %v", err)
	}
	if v, _ := r.content.Setting(ctx, "invoice_due_days"); v.Value != "7" || v.Set {
		t.Errorf("the setting changed without its entry: %+v", v)
	}
}

func TestInvoicesFallDueWhenTheSettingSaysAndAfterAWeekWhenItCannotBeRead(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	issue := func(slug string) domain.Invoice {
		t.Helper()
		_, d := r.billed(t, slug)
		return r.issue(t, d.ID)[0]
	}
	if got := issue("alpha"); got.DueDate == nil || !got.DueDate.Equal(got.IssueDate.AddDate(0, 0, 7)) {
		t.Errorf("by default: %v after %v", got.DueDate, got.IssueDate)
	}
	if _, _, err := r.ct.SetSetting(ctx, "invoice_due_days", "14", ids.ID{}, noEntry); err != nil {
		t.Fatal(err)
	}
	if got := issue("bravo"); !got.DueDate.Equal(got.IssueDate.AddDate(0, 0, 14)) {
		t.Errorf("after the setting: %v after %v", got.DueDate, got.IssueDate)
	}
	// A setting that cannot be read does not stop an invoice; it gets the default.
	r.content.Fail("Setting", errors.New("the database is down"))
	if got := issue("charlie"); !got.DueDate.Equal(got.IssueDate.AddDate(0, 0, 7)) {
		t.Errorf("with the setting unreadable: %v after %v", got.DueDate, got.IssueDate)
	}
}

func TestTheGatesPageShowsWhatIsSignedWhatIsReleasedAndWhatWaits(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	r.sign(t, "BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")
	r.sign(t, "BASE_FORM", "base_form v9", "form v9", "PHYSICIAN_ADVISER")
	if _, err := r.ct.Release(ctx, ids.New(), release("BASE_FORM", "base_form v8", "form v8"), noEntry); err != nil {
		t.Fatal(err)
	}
	g, err := r.ct.Gates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Kinds) != 10 || len(g.Settings) != 3 {
		t.Fatalf("%d kinds, %d settings", len(g.Kinds), len(g.Settings))
	}
	form := g.Kinds[0]
	if form.Kind != domain.SignoffBaseForm || !form.Releasable || len(form.Signoffs) != 2 || len(form.Releases) != 1 ||
		len(form.Pending) != 1 || form.Pending[0].Ref != "base_form v9" {
		t.Errorf("the base form: %+v", form)
	}
	for _, k := range g.Kinds[len(g.Kinds)-2:] {
		if k.Releasable || len(k.Pending) != 0 {
			t.Errorf("%s is a decision: %+v", k.Kind, k)
		}
	}
	// Two sign-offs of one version show it once.
	in := r.signoffInput("BASE_FORM", "base_form v9", "form v9", "PHYSICIAN_ADVISER")
	in.Signer = "Dr Otieno"
	if _, err := r.ct.RecordSignoff(ctx, ids.New(), in, noEntry); err != nil {
		t.Fatal(err)
	}
	if g, _ = r.ct.Gates(ctx); len(g.Kinds[0].Pending) != 1 {
		t.Errorf("%d pending versions", len(g.Kinds[0].Pending))
	}
	// A part that cannot be read fails the page: it would otherwise look like a closed gate.
	for _, part := range []string{"Settings", "Countries", "Signoffs", "Releases"} {
		r.content.Fail(part, errors.New("down"))
		if _, err := r.ct.Gates(ctx); err == nil {
			t.Errorf("the page shows with %s unreadable", part)
		}
		r.content.Fail(part, nil)
	}
	if _, err := r.ct.Signoffs(ctx, "MENU"); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("an unknown kind: %v", err)
	}
}

func TestOtherModulesAskTheRegistryAndAnythingUncertainIsNo(t *testing.T) {
	r := newRig(t)
	ctx := r.operator()
	bg := context.Background()

	// Settings: the default until saved, then the saved value; the gate is closed unless it says true.
	if v, err := r.reg.Setting(bg, "invoice_due_days"); err != nil || v != "7" {
		t.Errorf("the default: %q %v", v, err)
	}
	if v, err := r.reg.Setting(bg, "real_data_allowed"); err != nil || v != "false" {
		t.Errorf("the gate: %q %v", v, err)
	}
	// The gate is open only for exactly "true": a row someone edited by hand to anything else is closed.
	for stored, want := range map[string]string{"true": "true", "yes": "false", "TRUE": "false", "1": "false", "": "false"} {
		r.content.Put("real_data_allowed", stored)
		if v, _ := r.reg.Setting(bg, "real_data_allowed"); v != want {
			t.Errorf("a gate row of %q reads %q, want %q", stored, v, want)
		}
	}
	r.content.Put("real_data_allowed", "false")
	if _, err := r.reg.Setting(bg, "nope"); !errors.Is(err, app.ErrUnknownSetting) {
		t.Errorf("an unknown key: %v", err)
	}
	if _, _, err := r.ct.SetSetting(ctx, "invoice_due_days", "21", ids.ID{}, noEntry); err != nil {
		t.Fatal(err)
	}
	if v, _ := r.reg.Setting(bg, "invoice_due_days"); v != "21" {
		t.Errorf("saved: %q", v)
	}
	r.content.Fail("PlatformSetting", errors.New("down"))
	if _, err := r.reg.Setting(bg, "invoice_due_days"); err == nil {
		t.Error("an unreadable setting answered")
	}
	r.content.Fail("PlatformSetting", nil)

	// Countries.
	if got, err := r.reg.OpenCountries(bg); err != nil || len(got) != 0 {
		t.Errorf("none open: %v %v", got, err)
	}
	ke := r.sign(t, "COUNTRY", "country:KE", "KE", "LAWYER")
	if _, _, err := r.ct.SetCountry(ctx, "KE", true, ke.ID, noEntry); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.reg.OpenCountries(bg); !slices.Equal(got, []string{"KE"}) {
		t.Errorf("open: %v", got)
	}
	r.content.Fail("OpenCountries", errors.New("down"))
	if got, err := r.reg.OpenCountries(bg); err == nil {
		t.Errorf("an unreadable list answered %v", got)
	}
	r.content.Fail("OpenCountries", nil)

	// RequireSignoff: nil only for exactly that kind and content.
	r.sign(t, "BASE_FORM", "base_form v8", "form v8", "PHYSICIAN_ADVISER")
	h := domain.HashOf([]byte("form v8"))
	if err := r.reg.RequireSignoff(bg, domain.SignoffBaseForm, h[:]); err != nil {
		t.Errorf("signed: %v", err)
	}
	other := domain.HashOf([]byte("form v8 changed"))
	for name, call := range map[string]func() error{
		"changed content": func() error { return r.reg.RequireSignoff(bg, domain.SignoffBaseForm, other[:]) },
		"another kind":    func() error { return r.reg.RequireSignoff(bg, domain.SignoffEmergencyNumbers, h[:]) },
		"an unknown kind": func() error { return r.reg.RequireSignoff(bg, "MENU", h[:]) },
		"a short hash":    func() error { return r.reg.RequireSignoff(bg, domain.SignoffBaseForm, h[:16]) },
		"no hash":         func() error { return r.reg.RequireSignoff(bg, domain.SignoffBaseForm, nil) },
	} {
		if err := call(); !errors.Is(err, app.ErrNotSignedOff) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r.content.Fail("SignedOff", errors.New("down"))
	if err := r.reg.RequireSignoff(bg, domain.SignoffBaseForm, h[:]); err == nil || errors.Is(err, app.ErrNotSignedOff) {
		t.Errorf("an unreadable register: %v", err) // an error that is not a plain no: the caller logs it, and still publishes nothing
	}
}

func TestARegistryWithoutPlatformAnswersNothing(t *testing.T) {
	r := newRig(t)
	reg, err := app.NewRegistry(&app.Registry{Reader: r.store, Vault: r.vault, Clock: r.clock, BaseURL: "https://afyapoa.example"})
	if err != nil {
		t.Fatal(err)
	}
	h := domain.HashOf([]byte("x"))
	if _, err := reg.Setting(context.Background(), "invoice_due_days"); err == nil {
		t.Error("Setting answered")
	}
	if _, err := reg.OpenCountries(context.Background()); err == nil {
		t.Error("OpenCountries answered")
	}
	if err := reg.RequireSignoff(context.Background(), domain.SignoffBaseForm, h[:]); err == nil {
		t.Error("RequireSignoff said yes")
	}
}
