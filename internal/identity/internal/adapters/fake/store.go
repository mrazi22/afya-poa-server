package fake

import (
	"bytes"
	"context"
	"maps"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// Store is an in-memory ports.Store. A transaction holds the store's lock, so transactions run one
// after another, as row locks would make the ones that matter do; an error undoes everything the
// transaction did, and every query is filtered to the transaction's clinic, as row-level security
// does. It has no database, so Tx.DB is nil and the fake audit and events ignore it.
type Store struct {
	mu         sync.Mutex
	challenges map[ids.ID]domain.Challenge
	sessions   map[ids.ID]domain.Session
}

var _ ports.Store = (*Store)(nil)

// NewStore returns an empty store.
func NewStore() *Store {
	return &Store{challenges: map[ids.ID]domain.Challenge{}, sessions: map[ids.ID]domain.Session{}}
}

// InTx implements ports.Store.
func (s *Store) InTx(_ context.Context, clinic ids.ID, fn func(ports.Tx) error) error {
	if clinic.IsZero() {
		return ErrNoClinic
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	was := struct {
		c map[ids.ID]domain.Challenge
		s map[ids.ID]domain.Session
	}{maps.Clone(s.challenges), maps.Clone(s.sessions)}
	if err := fn(&tx{s: s, clinic: clinic}); err != nil {
		s.challenges, s.sessions = was.c, was.s
		return err
	}
	return nil
}

// Challenges returns every challenge held, whatever the clinic: for a test to look at.
func (s *Store) Challenges() []domain.Challenge {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Challenge
	for _, c := range s.challenges {
		out = append(out, c)
	}
	return out
}

// Sessions returns every session held, whatever the clinic: for a test to look at.
func (s *Store) Sessions() []domain.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Session
	for _, v := range s.sessions {
		out = append(out, v)
	}
	return out
}

type tx struct {
	s      *Store
	clinic ids.ID
}

func (t *tx) DB() db.DBTX { return nil }

func (t *tx) InsertChallenge(_ context.Context, c domain.Challenge) error {
	if c.Clinic != t.clinic {
		return ErrWrongClinic
	}
	if _, dup := t.s.challenges[c.ID]; dup {
		return ErrDuplicate
	}
	t.s.challenges[c.ID] = c
	return nil
}

func (t *tx) LatestChallenge(_ context.Context, phoneHash []byte) (domain.Challenge, bool, error) {
	var best domain.Challenge
	found := false
	for _, c := range t.s.challenges {
		if c.Clinic != t.clinic || !bytes.Equal(c.PhoneHash, phoneHash) {
			continue
		}
		if !found || c.CreatedAt.After(best.CreatedAt) || (c.CreatedAt.Equal(best.CreatedAt) && c.ID.String() > best.ID.String()) {
			best, found = c, true
		}
	}
	return best, found, nil
}

// SaveChallenge writes the tries and the time of use, as the database does: nothing else changes.
func (t *tx) SaveChallenge(_ context.Context, c domain.Challenge) error {
	old, ok := t.s.challenges[c.ID]
	if !ok || old.Clinic != t.clinic {
		return ErrNotFound
	}
	old.Attempts, old.ConsumedAt = c.Attempts, c.ConsumedAt
	t.s.challenges[c.ID] = old
	return nil
}

func (t *tx) InsertSession(_ context.Context, s domain.Session) error {
	if s.Clinic != t.clinic {
		return ErrWrongClinic
	}
	for _, other := range t.s.sessions {
		if bytes.Equal(other.TokenHash, s.TokenHash) {
			return ErrDuplicate
		}
	}
	if _, dup := t.s.sessions[s.ID]; dup {
		return ErrDuplicate
	}
	t.s.sessions[s.ID] = s
	return nil
}

func (t *tx) SessionByToken(_ context.Context, tokenHash []byte) (domain.Session, bool, error) {
	for _, s := range t.s.sessions {
		if s.Clinic == t.clinic && bytes.Equal(s.TokenHash, tokenHash) {
			return s, true, nil
		}
	}
	return domain.Session{}, false, nil
}

func (t *tx) SessionByID(_ context.Context, id ids.ID) (domain.Session, bool, error) {
	s, ok := t.s.sessions[id]
	if !ok || s.Clinic != t.clinic {
		return domain.Session{}, false, nil
	}
	return s, true, nil
}

func (t *tx) TouchSession(_ context.Context, id ids.ID, at time.Time) error {
	s, ok := t.s.sessions[id]
	if !ok || s.Clinic != t.clinic || s.State == domain.Ended {
		return nil
	}
	if at.After(s.LastSeenAt) { // forward only, as the database does
		s.LastSeenAt = at
	}
	t.s.sessions[id] = s
	return nil
}

func (t *tx) EndSession(_ context.Context, id ids.ID, at time.Time, why domain.EndReason) (bool, error) {
	s, ok := t.s.sessions[id]
	if !ok || s.Clinic != t.clinic || s.State == domain.Ended {
		return false, nil
	}
	s.State, s.EndedAt, s.EndReason = domain.Ended, at, why
	t.s.sessions[id] = s
	return true, nil
}

func (t *tx) BindSession(_ context.Context, id, patient ids.ID) (bool, error) {
	s, ok := t.s.sessions[id]
	if !ok || s.Clinic != t.clinic || s.State == domain.Ended {
		return false, nil
	}
	if !s.Patient.IsZero() && s.Patient != patient {
		return false, nil
	}
	s.State, s.Patient = domain.Bound, patient
	t.s.sessions[id] = s
	return true, nil
}

func (t *tx) EndPatientSessions(_ context.Context, patient ids.ID, at time.Time, why domain.EndReason) ([]ids.ID, error) {
	var ended []ids.ID
	for id, s := range t.s.sessions {
		if s.Clinic != t.clinic || s.Patient != patient || s.State == domain.Ended {
			continue
		}
		s.State, s.EndedAt, s.EndReason = domain.Ended, at, why
		t.s.sessions[id] = s
		ended = append(ended, id)
	}
	return ended, nil
}
