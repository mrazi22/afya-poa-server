// Package fake holds in-memory versions of the tenancy ports for tests of the use cases and of the
// things that use the module. The contract tests in adapters/postgres run the same expectations
// against this store and the real one, so a fake that disagrees with the database fails there.
package fake

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// DefaultReserved is the fake's list of reserved addresses; the real one is the table
// tenancy.slug_reserved, seeded by the migration.
var DefaultReserved = []string{"admin", "api", "console", "platform", "www"}

// A HistoryRow is one line of a clinic's status history.
type HistoryRow struct {
	Clinic ids.ID
	From   domain.Status
	To     domain.Status
	Actor  string
	// Reason is why, where the change said (the billing clock does).
	Reason string
	// Note is what the operator wrote with a suspension or a reinstatement.
	Note string
}

// An Event is one row of the fake outbox.
type Event struct {
	ID      ids.ID
	Type    string
	Payload domain.ClinicCreated
}

// Store is an in-memory Reader and Console. Every method is atomic, like a transaction.
type Store struct {
	mu       sync.Mutex
	clinics  map[ids.ID]domain.Clinic
	slugs    map[domain.Slug]ids.ID
	reserved map[string]bool
	steps    map[ids.ID]map[domain.Step]domain.StepState
	keys     map[ids.ID][]ports.KeyRecord
	history  []HistoryRow
	events   []Event
	failures map[string]error
	now      func() time.Time

	// Going live (golive.go).
	manual      map[ids.ID]map[string]domain.ManualCheck
	manualLog   []domain.ManualCheck
	gate        domain.Gate
	gateLog     []GateChange
	activated   []domain.ClinicActivated
	activatedAt map[ids.ID]time.Time

	// Billing (billing.go).
	bill billing
}

var (
	_ ports.Reader      = (*Store)(nil)
	_ ports.Console     = (*Store)(nil)
	_ ports.GoLiveStore = (*Store)(nil)
)

// NewStore returns an empty store whose steps are stamped with now.
func NewStore(now func() time.Time) *Store {
	s := &Store{
		clinics: map[ids.ID]domain.Clinic{}, slugs: map[domain.Slug]ids.ID{}, reserved: map[string]bool{},
		steps: map[ids.ID]map[domain.Step]domain.StepState{}, keys: map[ids.ID][]ports.KeyRecord{},
		failures: map[string]error{}, now: now, manual: map[ids.ID]map[string]domain.ManualCheck{}, activatedAt: map[ids.ID]time.Time{}, bill: newBilling(),
	}
	for _, w := range DefaultReserved {
		s.reserved[w] = true
	}
	return s
}

// Break makes the named method return err until it is called again with nil. The method is refused
// before it changes anything, as a database error at the start of a transaction would.
func (s *Store) Break(method string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.failures, method)
		return
	}
	s.failures[method] = err
}

func (s *Store) failed(method string) error { return s.failures[method] }

func (s *Store) broken(method string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed(method)
}

// History returns the status history rows, oldest first.
func (s *Store) History() []HistoryRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.history)
}

// Events returns what was added to the outbox, oldest first.
func (s *Store) Events() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events)
}

// SetStatus changes a clinic's status and reason directly, for tests of what a status means.
func (s *Store) SetStatus(clinic ids.ID, status domain.Status, reason domain.Reason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.clinics[clinic]
	c.Status, c.Reason = status, reason
	s.clinics[clinic] = c
}

// Resolve implements ports.Reader.
func (s *Store) Resolve(_ context.Context, slug domain.Slug) (ports.Resolved, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Resolve"); err != nil {
		return ports.Resolved{}, false, err
	}
	id, ok := s.slugs[slug]
	if !ok {
		return ports.Resolved{}, false, nil
	}
	c := s.clinics[id]
	return ports.Resolved{ID: id, Kind: c.Kind, Status: c.Status, DisplayName: c.DisplayName, PublicPhone: c.PublicPhone}, true, nil
}

// Clinic implements ports.Reader: the clinic's row without the owner's address, as the API's role reads it.
func (s *Store) Clinic(ctx context.Context, id ids.ID) (domain.Clinic, bool, error) {
	if err := s.broken("Clinic"); err != nil {
		return domain.Clinic{}, false, err
	}
	c, ok, err := s.Find(ctx, id)
	c.OwnerEmail = ""
	return c, ok, err
}

// Find implements ports.Console: the whole row.
func (s *Store) Find(_ context.Context, id ids.ID) (domain.Clinic, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Find"); err != nil {
		return domain.Clinic{}, false, err
	}
	c, ok := s.clinics[id]
	return c, ok, nil
}

// Keys implements ports.Reader.
func (s *Store) Keys(_ context.Context, id ids.ID) ([]ports.KeyRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Keys"); err != nil {
		return nil, err
	}
	out := slices.Clone(s.keys[id])
	slices.SortFunc(out, func(a, b ports.KeyRecord) int { return b.Version - a.Version })
	return out, nil
}

// SetKeyStatus changes the status of a key version, for tests of rotation and destruction.
func (s *Store) SetKeyStatus(id ids.ID, version int, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, k := range s.keys[id] {
		if k.Version == version {
			s.keys[id][i].Status = status
		}
	}
}

// AddKey adds a key version, for tests of rotation.
func (s *Store) AddKey(id ids.ID, version int, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[id] = append(s.keys[id], ports.KeyRecord{Version: version, Status: status})
}

// Create implements ports.Console.
func (s *Store) Create(_ context.Context, c domain.Clinic, actor string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Create"); err != nil {
		return false, err
	}
	if have, ok := s.clinics[c.ID]; ok {
		if have.Slug != c.Slug || have.Kind != c.Kind || have.LegalName != c.LegalName || have.DisplayName != c.DisplayName {
			return false, ports.ErrIdempotencyMismatch
		}
		return false, nil
	}
	if s.reserved[c.Slug.String()] {
		return false, domain.ErrSlugReserved
	}
	if _, taken := s.slugs[c.Slug]; taken {
		return false, domain.ErrSlugTaken
	}
	s.clinics[c.ID] = c
	s.slugs[c.Slug] = c.ID
	s.history = append(s.history, HistoryRow{Clinic: c.ID, To: c.Status, Actor: actor})
	s.steps[c.ID] = map[domain.Step]domain.StepState{}
	for _, step := range domain.Steps {
		st := domain.StepPending
		if step == domain.StepRegistry {
			st = domain.StepDone
		}
		s.steps[c.ID][step] = domain.StepState{Step: step, Status: st, UpdatedAt: s.now()}
	}
	return true, nil
}

// Steps implements ports.Console.
func (s *Store) Steps(_ context.Context, id ids.ID) ([]domain.StepState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Steps"); err != nil {
		return nil, err
	}
	var out []domain.StepState
	for _, step := range domain.Steps {
		if st, ok := s.steps[id][step]; ok {
			out = append(out, st)
		}
	}
	// A step this code does not know, written by newer code, comes last and is not hidden.
	var unknown []domain.StepState
	for step, st := range s.steps[id] {
		if !slices.Contains(domain.Steps, step) {
			unknown = append(unknown, st)
		}
	}
	slices.SortFunc(unknown, func(a, b domain.StepState) int { return strings.Compare(string(a.Step), string(b.Step)) })
	return append(out, unknown...), nil
}

// EnsureSteps implements ports.Console.
func (s *Store) EnsureSteps(_ context.Context, id ids.ID, steps []domain.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("EnsureSteps"); err != nil {
		return err
	}
	if _, ok := s.clinics[id]; !ok {
		return ports.ErrIdempotencyMismatch // the real store's foreign key refuses a clinic that does not exist
	}
	if s.steps[id] == nil {
		s.steps[id] = map[domain.Step]domain.StepState{}
	}
	for _, step := range steps {
		if _, ok := s.steps[id][step]; !ok {
			s.steps[id][step] = domain.StepState{Step: step, Status: domain.StepPending, UpdatedAt: s.now()}
		}
	}
	return nil
}

func (s *Store) done(id ids.ID, step domain.Step) (wasDone bool) {
	st := s.steps[id][step]
	wasDone = st.Status == domain.StepDone
	st.Step, st.Status, st.LastError, st.UpdatedAt = step, domain.StepDone, "", s.now()
	st.Attempts++
	s.steps[id][step] = st
	return wasDone
}

// Finish implements ports.Console.
func (s *Store) Finish(_ context.Context, id ids.ID, step domain.Step) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Finish"); err != nil {
		return err
	}
	s.done(id, step)
	return nil
}

// FinishKey implements ports.Console.
func (s *Store) FinishKey(_ context.Context, id ids.ID, version int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("FinishKey"); err != nil {
		return err
	}
	if !slices.ContainsFunc(s.keys[id], func(k ports.KeyRecord) bool { return k.Version == version }) {
		s.keys[id] = append(s.keys[id], ports.KeyRecord{Version: version, Status: "ACTIVE"})
	}
	s.done(id, domain.StepKey)
	return nil
}

// FinishIdentity implements ports.Console.
func (s *Store) FinishIdentity(_ context.Context, id ids.ID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("FinishIdentity"); err != nil {
		return err
	}
	c := s.clinics[id]
	c.OwnerEmail = ""
	s.clinics[id] = c
	s.done(id, domain.StepIdentity)
	return nil
}

// FinishAnnounce implements ports.Console.
func (s *Store) FinishAnnounce(_ context.Context, id ids.ID, ev domain.ClinicCreated) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("FinishAnnounce"); err != nil {
		return err
	}
	if !s.done(id, domain.StepAnnounce) {
		s.events = append(s.events, Event{ID: ids.New(), Type: domain.EventClinicCreated, Payload: ev})
	}
	return nil
}

// Fail implements ports.Console.
func (s *Store) Fail(_ context.Context, id ids.ID, step domain.Step, what string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failed("Fail"); err != nil {
		return err
	}
	st := s.steps[id][step]
	if st.Status == domain.StepDone {
		return nil // a step that was finished meanwhile stays finished
	}
	st.Step, st.Status, st.LastError, st.UpdatedAt = step, domain.StepFailed, domain.ShortError(what), s.now()
	st.Attempts++
	s.steps[id][step] = st
	return nil
}
