package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Errors of going live.
var (
	// ErrUnknownItem: the manual item is not one of the platform's.
	ErrUnknownItem = errors.New("tenancy: no such manual item")
	// ErrUnknownSetting: the platform setting does not exist.
	ErrUnknownSetting = errors.New("tenancy: no such platform setting")
)

// NotReady is why a clinic cannot go live: every blocker at once, so the operator fixes them together.
type NotReady struct{ Blockers []domain.Blocker }

func (e *NotReady) Error() string {
	return fmt.Sprintf("tenancy: the clinic is not ready to go live (%d blocker(s))", len(e.Blockers))
}

// GoLive is Tenancy S3: the checklist of what a clinic needs, the operator's manual items, the
// real-data gate and the opening itself. Everything it does is for the platform operator.
type GoLive struct {
	// Clinics reads the clinic's row and its creation steps.
	Clinics ports.Console
	Store   ports.GoLiveStore
	// Sources are the modules' readiness, asked in parallel. Tenancy's own check (the creation steps)
	// needs no source.
	Sources []ports.ReadinessSource
	// CheckTimeout bounds each module's answer: a module that is slow or stuck is UNKNOWN, and that
	// blocks. Zero means five seconds.
	CheckTimeout time.Duration
	Clock        clock.Clock
	Log          *slog.Logger
}

// tenancyModule is the name Tenancy's own checks go under; a source may not use it.
const tenancyModule = "tenancy"

// maxChecksPerModule bounds what one module may add to a page.
const maxChecksPerModule = 50

// NewGoLive checks the dependencies and the sources.
func NewGoLive(g *GoLive) (*GoLive, error) {
	if g.Clinics == nil || g.Store == nil {
		return nil, errors.New("tenancy: GoLive needs the clinic store and the go-live store")
	}
	seen := map[string]bool{tenancyModule: true}
	for _, s := range g.Sources {
		if s.Module == "" || s.Readiness == nil || seen[s.Module] {
			return nil, fmt.Errorf("tenancy: a readiness source needs its own module name and a readiness (got %q)", s.Module)
		}
		seen[s.Module] = true
	}
	if g.CheckTimeout <= 0 {
		g.CheckTimeout = 5 * time.Second
	}
	if g.Clock == nil {
		g.Clock = clock.System{}
	}
	if g.Log == nil {
		g.Log = slog.Default()
	}
	return g, nil
}

// operatorID is the signed-in operator's id, or ErrNotAllowed: the default-deny at the door.
func operatorID(ctx context.Context) (ids.ID, error) {
	p, ok := principal.From(ctx)
	if !ok || p.Kind != principal.Platform || p.ID.IsZero() {
		return ids.ID{}, ErrNotAllowed
	}
	return p.ID, nil
}

// A ManualRow is one manual item as the console shows it for one clinic.
type ManualRow struct {
	Item domain.ManualItem
	// Required is whether this clinic's kind needs it.
	Required bool
	// Record is the latest record, or nil when none was made.
	Record *domain.ManualCheck
}

// Done reports whether the item is recorded as done.
func (r ManualRow) Done() bool { return r.Record != nil && r.Record.Done }

// A Checklist is what a clinic needs before it opens, computed now: nothing here is stored as a pass.
type Checklist struct {
	Clinic ids.ID
	Slug   string
	Kind   domain.Kind
	Status domain.Status
	// Checks are Tenancy's own and then each module's, in the modules' order.
	Checks []domain.Check
	Manual []ManualRow
	// GateRequired is true for a REAL clinic; GateOpen is the real-data gate.
	GateRequired bool
	GateOpen     bool
	// Total and Passed count the required checks and the manual items that apply: "5 of 9".
	Total, Passed int
	// Blockers are every reason the clinic cannot go live now, gate and state included.
	Blockers []domain.Blocker
}

// CanGoLive reports whether pressing Go live would succeed, as far as the checks can tell.
func (c Checklist) CanGoLive() bool { return len(c.Blockers) == 0 }

// Checklist computes what the clinic needs.
func (g *GoLive) Checklist(ctx context.Context, clinic ids.ID) (Checklist, error) {
	if _, err := operatorID(ctx); err != nil {
		return Checklist{}, err
	}
	c, err := g.find(ctx, clinic)
	if err != nil {
		return Checklist{}, err
	}
	return g.checklist(ctx, c)
}

func (g *GoLive) find(ctx context.Context, clinic ids.ID) (domain.Clinic, error) {
	c, ok, err := g.Clinics.Find(ctx, clinic)
	if err != nil {
		return domain.Clinic{}, fmt.Errorf("tenancy: read the clinic: %w", err)
	}
	if !ok {
		return domain.Clinic{}, ErrNotFound
	}
	return c, nil
}

func (g *GoLive) checklist(ctx context.Context, c domain.Clinic) (Checklist, error) {
	steps, err := g.Clinics.Steps(ctx, c.ID)
	if err != nil {
		return Checklist{}, fmt.Errorf("tenancy: read the clinic's steps: %w", err)
	}
	records, err := g.Store.ManualChecks(ctx, c.ID)
	if err != nil {
		return Checklist{}, err
	}
	gate, err := g.Store.Gate(ctx)
	if err != nil {
		return Checklist{}, err
	}

	out := Checklist{Clinic: c.ID, Slug: c.Slug.String(), Kind: c.Kind, Status: c.Status, GateRequired: c.Kind == domain.Real, GateOpen: gate.Open}
	blocked := func(b domain.Blocker) { out.Blockers = append(out.Blockers, b) }

	if c.Status != domain.PendingSetup {
		blocked(domain.Blocker{Source: domain.BlockState, Key: "status", Title: "The clinic is in setup",
			Reason: "It is " + string(c.Status) + ", and only a clinic in setup can go live."})
	}

	out.Checks = append(out.Checks, tenancySetupCheck(steps))
	out.Checks = append(out.Checks, g.collect(ctx, c.ID)...)
	for _, ck := range out.Checks {
		if !ck.Required {
			continue
		}
		out.Total++
		if ck.Status == domain.CheckPass {
			out.Passed++
		}
		if ck.Blocks() {
			reason := ck.Detail
			if reason == "" {
				reason = "It is " + strings.ToLower(string(ck.Status)) + "."
			}
			blocked(domain.Blocker{Source: sourceOf(ck), Module: ck.Module, Key: ck.Key, Title: ck.Title, Reason: reason})
		}
	}

	byKey := map[string]*domain.ManualCheck{}
	for i := range records {
		byKey[records[i].Key] = &records[i]
	}
	for _, item := range domain.ManualItems {
		row := ManualRow{Item: item, Required: item.Applies(c.Kind), Record: byKey[item.Key]}
		out.Manual = append(out.Manual, row)
		if !row.Required {
			continue
		}
		out.Total++
		if row.Done() {
			out.Passed++
			continue
		}
		reason := "Not recorded yet."
		if row.Record != nil {
			reason = "Taken back: " + row.Record.Note
		}
		blocked(domain.Blocker{Source: domain.BlockManual, Key: item.Key, Title: item.Title, Reason: reason})
	}

	if out.GateRequired && !gate.Open {
		blocked(gateBlocker())
	}
	return out, nil
}

func gateBlocker() domain.Blocker {
	return domain.Blocker{Source: domain.BlockGate, Key: domain.SettingRealDataAllowed, Title: "The real-data gate is open",
		Reason: "The gate is closed, so no real clinic can go live."}
}

func sourceOf(c domain.Check) domain.BlockerSource {
	if c.Module == tenancyModule {
		return domain.BlockSetup
	}
	return domain.BlockCheck
}

// tenancySetupCheck is Tenancy's own check: the creation steps are all done.
func tenancySetupCheck(steps []domain.StepState) domain.Check {
	ck := domain.Check{Module: tenancyModule, Key: "setup_complete", Title: "The clinic's creation steps are done", Required: true, Status: domain.CheckPass}
	if domain.Provisioned(steps) {
		return ck
	}
	ck.Status = domain.CheckFail
	ck.Detail = "Run the clinic's setup again."
	done := map[domain.Step]bool{}
	for _, s := range steps {
		done[s.Step] = s.Status == domain.StepDone
	}
	for _, s := range domain.Steps {
		if !done[s] {
			ck.Detail = "The step \"" + string(s) + "\" is not done. Run the clinic's setup again."
			break
		}
	}
	return ck
}

// collect asks every module in parallel. A module that errors, panics, is too slow or answers
// nonsense is UNKNOWN and required, so it blocks: an error is never read as ready.
func (g *GoLive) collect(ctx context.Context, clinic ids.ID) []domain.Check {
	results := make([][]domain.Check, len(g.Sources))
	var wg sync.WaitGroup
	for i, src := range g.Sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = g.ask(ctx, src, clinic)
		}()
	}
	wg.Wait()
	var out []domain.Check
	for _, r := range results {
		out = append(out, r...)
	}
	return out
}

func (g *GoLive) ask(ctx context.Context, src ports.ReadinessSource, clinic ids.ID) []domain.Check {
	unknown := func(why string) []domain.Check {
		g.Log.Warn("tenancy: a module's readiness could not be read", "module", src.Module, "clinic", clinic.String(), "why", domain.ShortError(why))
		return []domain.Check{{Module: src.Module, Key: "readiness", Title: "The module's checks could not be read", Detail: "Try again; if it keeps failing the module is down.",
			Required: true, Status: domain.CheckUnknown}}
	}
	ctx, cancel := context.WithTimeout(ctx, g.CheckTimeout)
	defer cancel()

	type answer struct {
		checks []domain.Check
		err    error
	}
	got := make(chan answer, 1) // buffered, so a module that answers late does not leak its goroutine
	go func() {
		defer func() {
			if r := recover(); r != nil {
				got <- answer{err: fmt.Errorf("panic: %v", r)}
			}
		}()
		checks, err := src.Readiness.Checks(ctx, clinic)
		got <- answer{checks, err}
	}()
	select {
	case a := <-got:
		if a.err != nil {
			return unknown(a.err.Error())
		}
		out := make([]domain.Check, 0, len(a.checks))
		for _, ck := range a.checks {
			if len(out) == maxChecksPerModule {
				return append(out, unknown("more than "+fmt.Sprint(maxChecksPerModule)+" checks")...)
			}
			out = append(out, domain.CleanCheck(src.Module, ck))
		}
		return out
	case <-ctx.Done():
		return unknown("no answer in time")
	}
}

// RecordManual keeps the operator's record of one manual item of one clinic. record writes the audit
// entry in the same transaction.
func (g *GoLive) RecordManual(ctx context.Context, clinic ids.ID, key string, in domain.ManualInput,
	record func(ctx context.Context, tx db.DBTX) error) (domain.ManualCheck, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return domain.ManualCheck{}, err
	}
	item, ok := domain.ManualItemByKey(key)
	if !ok {
		return domain.ManualCheck{}, ErrUnknownItem
	}
	clean, err := in.Clean()
	if err != nil {
		return domain.ManualCheck{}, err
	}
	c, err := g.find(ctx, clinic)
	if err != nil {
		return domain.ManualCheck{}, err
	}
	if c.Status == domain.Archived || c.Status == domain.Deleted {
		return domain.ManualCheck{}, ErrWrongState
	}
	if !item.Applies(c.Kind) {
		return domain.ManualCheck{}, &domain.ValidationError{Fields: []domain.FieldError{{Field: "key", Reason: "does not apply to a demo clinic"}}}
	}
	m := domain.ManualCheck{Clinic: clinic, Key: key, Done: clean.Done, Note: clean.Note, Evidence: clean.Evidence, By: by, At: g.Clock.Now().UTC()}
	if err := g.Store.RecordManualCheck(ctx, m, record); err != nil {
		if errors.Is(err, ports.ErrNoClinic) {
			return domain.ManualCheck{}, ErrNotFound
		}
		return domain.ManualCheck{}, err
	}
	return m, nil
}

// GoLive opens a clinic that is in setup. The typed address must be the clinic's own, every required
// check and manual item must pass, and a REAL clinic needs the real-data gate open; nothing is changed
// otherwise. record writes the audit entry in the same transaction as the status change. The gate is
// read again inside that transaction, so one closed after the checks still stops the opening.
func (g *GoLive) GoLive(ctx context.Context, clinic ids.ID, typedSlug string, record func(ctx context.Context, tx db.DBTX) error) error {
	who, err := actor(ctx)
	if err != nil {
		return err
	}
	c, err := g.find(ctx, clinic)
	if err != nil {
		return err
	}
	if c.Status != domain.PendingSetup {
		return ErrWrongState
	}
	if strings.TrimSpace(typedSlug) != c.Slug.String() {
		return domain.ErrConfirmation
	}
	list, err := g.checklist(ctx, c)
	if err != nil {
		return err
	}
	if !list.CanGoLive() {
		return &NotReady{Blockers: list.Blockers}
	}
	switch err := g.Store.Activate(ctx, clinic, who, g.Clock.Now().UTC(), record); {
	case errors.Is(err, ports.ErrNoClinic):
		return ErrNotFound
	case errors.Is(err, ports.ErrNotPending):
		return ErrWrongState
	case errors.Is(err, ports.ErrGateClosed):
		return &NotReady{Blockers: []domain.Blocker{gateBlocker()}}
	default:
		return err
	}
}

// A GateView is the real-data gate as the console shows it, with what opening it would affect and the
// words that confirm it.
type GateView struct {
	Setting string
	Gate    domain.Gate
	// Affected are the REAL clinics waiting to go live: opening the gate lets them.
	Affected []domain.ClinicRef
	// Phrase is what the operator types to open the gate for exactly these clinics.
	Phrase string
}

// A GateRequest is a request to open or close the gate.
type GateRequest struct {
	Setting string
	Open    bool
	// Confirm is the typed phrase, needed to open.
	Confirm string
	// Hosting and Consent are the lawyer's sign-offs on where the data is hosted and on the consent
	// text, both needed to open.
	Hosting, Consent domain.SignoffInput
}

// Gate returns the real-data gate.
func (g *GoLive) Gate(ctx context.Context, setting string) (GateView, error) {
	if _, err := operatorID(ctx); err != nil {
		return GateView{}, err
	}
	if setting != domain.SettingRealDataAllowed {
		return GateView{}, ErrUnknownSetting
	}
	gate, err := g.Store.Gate(ctx)
	if err != nil {
		return GateView{}, err
	}
	pending, err := g.Store.PendingRealClinics(ctx)
	if err != nil {
		return GateView{}, err
	}
	return GateView{Setting: setting, Gate: gate, Affected: pending, Phrase: domain.OpenPhrase(len(pending))}, nil
}

// SetGate opens or closes the real-data gate. Opening needs both sign-offs and the typed phrase for
// the clinics waiting now; closing needs nothing more, since it suspends no one and only blocks new
// go-lives. Asking for the state the gate is already in changes nothing and writes no entry. record
// writes the entry in the same transaction as the change.
func (g *GoLive) SetGate(ctx context.Context, req GateRequest, record func(ctx context.Context, tx db.DBTX) error) (GateView, error) {
	by, err := operatorID(ctx)
	if err != nil {
		return GateView{}, err
	}
	view, err := g.Gate(ctx, req.Setting)
	if err != nil {
		return GateView{}, err
	}
	if view.Gate.Open == req.Open {
		return view, nil
	}
	var hosting, consent domain.Signoff
	if req.Open {
		var problems []domain.FieldError
		bad := func(field, reason string) {
			problems = append(problems, domain.FieldError{Field: field, Reason: reason})
		}
		now := g.Clock.Now()
		hosting = req.Hosting.Clean("hosting_signoff", now, bad)
		consent = req.Consent.Clean("consent_signoff", now, bad)
		if len(problems) > 0 {
			return GateView{}, &domain.ValidationError{Fields: problems}
		}
		if strings.TrimSpace(req.Confirm) != view.Phrase {
			return GateView{}, domain.ErrConfirmation
		}
	}
	gate, err := g.Store.SetGate(ctx, req.Open, hosting, consent, by, len(view.Affected), g.Clock.Now().UTC(), record)
	if err != nil {
		return GateView{}, err
	}
	view.Gate = gate
	return view, nil
}
