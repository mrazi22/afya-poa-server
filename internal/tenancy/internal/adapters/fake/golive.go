package fake

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// A GateChange is one row of the gate's history.
type GateChange struct {
	Version int
	Open    bool
	Hosting domain.Signoff
	Consent domain.Signoff
	By      ids.ID
	At      time.Time
}

// ManualLog returns every manual record ever made, oldest first.
func (s *Store) ManualLog() []domain.ManualCheck {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.manualLog)
}

// GateLog returns every change of the gate, oldest first.
func (s *Store) GateLog() []GateChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.gateLog)
}

// Activated returns the clinic.activated events that were added to the outbox.
func (s *Store) Activated() []domain.ClinicActivated {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.activated)
}

// ActivatedAt is when the clinic was taken live, as the caller said.
func (s *Store) ActivatedAt(clinic ids.ID) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activatedAt[clinic]
}

// SetGateOpen opens or closes the gate directly, for tests that are about something else.
func (s *Store) SetGateOpen(open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate.Open = open
	s.gate.Version++
}

// ManualChecks implements ports.GoLiveStore.
func (s *Store) ManualChecks(_ context.Context, clinic ids.ID) ([]domain.ManualCheck, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("ManualChecks"); err != nil {
		return nil, err
	}
	var out []domain.ManualCheck
	for _, m := range s.manual[clinic] {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b domain.ManualCheck) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// RecordManualCheck implements ports.GoLiveStore.
func (s *Store) RecordManualCheck(ctx context.Context, m domain.ManualCheck, record func(ctx context.Context, tx db.DBTX) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("RecordManualCheck"); err != nil {
		return err
	}
	if _, ok := s.clinics[m.Clinic]; !ok {
		return ports.ErrNoClinic
	}
	if err := record(ctx, nil); err != nil {
		return err // the entry and the record go together
	}
	if s.manual[m.Clinic] == nil {
		s.manual[m.Clinic] = map[string]domain.ManualCheck{}
	}
	s.manual[m.Clinic][m.Key] = m
	s.manualLog = append(s.manualLog, m)
	return nil
}

// Gate implements ports.GoLiveStore.
func (s *Store) Gate(context.Context) (domain.Gate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Gate"); err != nil {
		return domain.Gate{}, err
	}
	return s.gate, nil
}

func (s *Store) pending() []domain.ClinicRef {
	var out []domain.ClinicRef
	for _, c := range s.clinics {
		if c.Kind == domain.Real && c.Status == domain.PendingSetup {
			out = append(out, domain.ClinicRef{ID: c.ID, Slug: c.Slug, DisplayName: c.DisplayName})
		}
	}
	slices.SortFunc(out, func(a, b domain.ClinicRef) int { return strings.Compare(a.Slug.String(), b.Slug.String()) })
	return out
}

// PendingRealClinics implements ports.GoLiveStore.
func (s *Store) PendingRealClinics(context.Context) ([]domain.ClinicRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("PendingRealClinics"); err != nil {
		return nil, err
	}
	return s.pending(), nil
}

// SetGate implements ports.GoLiveStore.
func (s *Store) SetGate(ctx context.Context, open bool, hosting, consent domain.Signoff, by ids.ID, affected int, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) (domain.Gate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("SetGate"); err != nil {
		return domain.Gate{}, err
	}
	if open && len(s.pending()) != affected {
		return domain.Gate{}, ports.ErrGateStale
	}
	if err := record(ctx, nil); err != nil {
		return domain.Gate{}, err
	}
	s.gate = domain.Gate{Open: open, Version: s.gate.Version + 1, ChangedBy: by, ChangedAt: now}
	s.gateLog = append(s.gateLog, GateChange{Version: s.gate.Version, Open: open, Hosting: hosting, Consent: consent, By: by, At: now})
	return s.gate, nil
}

// Activate implements ports.GoLiveStore.
func (s *Store) Activate(ctx context.Context, clinic ids.ID, actor string, now time.Time,
	record func(ctx context.Context, tx db.DBTX) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Activate"); err != nil {
		return err
	}
	c, ok := s.clinics[clinic]
	switch {
	case !ok:
		return ports.ErrNoClinic
	case c.Status != domain.PendingSetup:
		return ports.ErrNotPending
	case c.Kind == domain.Real && !s.gate.Open:
		return ports.ErrGateClosed
	}
	if err := record(ctx, nil); err != nil {
		return err
	}
	c.Status = domain.Active
	s.clinics[clinic] = c
	s.activatedAt[clinic] = now
	s.history = append(s.history, HistoryRow{Clinic: clinic, From: domain.PendingSetup, To: domain.Active, Actor: actor})
	s.activated = append(s.activated, domain.ClinicActivated{
		ClinicID: clinic, Slug: c.Slug.String(), Kind: c.Kind, Country: c.Country, Timezone: c.Timezone,
	})
	return nil
}

// Readiness is a module's readiness that answers what the test says.
type Readiness struct {
	mu     sync.Mutex
	answer []domain.Check
	err    error
	panics bool
	block  chan struct{}
	asked  []ids.ID
}

var _ ports.Readiness = (*Readiness)(nil)

// Answer sets what the module says from now on.
func (r *Readiness) Answer(checks ...domain.Check) {
	r.mu.Lock()
	r.answer, r.err = checks, nil
	r.mu.Unlock()
}

// Fail makes the module return err.
func (r *Readiness) Fail(err error) { r.mu.Lock(); r.err = err; r.mu.Unlock() }

// Panic makes the module panic when asked.
func (r *Readiness) Panic() { r.mu.Lock(); r.panics = true; r.mu.Unlock() }

// Hold makes the module wait until the returned function is called, ignoring the context, as a stuck
// module would.
func (r *Readiness) Hold() (release func()) {
	r.mu.Lock()
	r.block = make(chan struct{})
	ch := r.block
	r.mu.Unlock()
	return func() { close(ch) }
}

// Asked returns the clinics the module was asked about.
func (r *Readiness) Asked() []ids.ID { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.asked) }

// Checks implements ports.Readiness.
func (r *Readiness) Checks(_ context.Context, clinic ids.ID) ([]domain.Check, error) {
	r.mu.Lock()
	r.asked = append(r.asked, clinic)
	answer, err, panics, block := slices.Clone(r.answer), r.err, r.panics, r.block
	r.mu.Unlock()
	if block != nil {
		<-block
	}
	if panics {
		panic("the module broke")
	}
	return answer, err
}
