package fake

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ConsoleStore is an in-memory ports.ConsoleStore. Like the real one, StartSession writes the
// operator, the session and the audit entry together or not at all.
type ConsoleStore struct {
	mu        sync.Mutex
	logins    map[string]domain.ConsoleLogin
	sessions  map[ids.ID]domain.ConsoleSession
	operators map[string]domain.Operator
	err       error
}

var _ ports.ConsoleStore = (*ConsoleStore)(nil)

// NewConsoleStore returns an empty store.
func NewConsoleStore() *ConsoleStore {
	return &ConsoleStore{logins: map[string]domain.ConsoleLogin{}, sessions: map[ids.ID]domain.ConsoleSession{}, operators: map[string]domain.Operator{}}
}

// FailWith makes every later call return err until it is called with nil.
func (s *ConsoleStore) FailWith(err error) { s.mu.Lock(); s.err = err; s.mu.Unlock() }

// Logins is how many visits to Keycloak are waiting.
func (s *ConsoleStore) Logins() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.logins) }

// Sessions returns every session, in no particular order.
func (s *ConsoleStore) Sessions() []domain.ConsoleSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.ConsoleSession, 0, len(s.sessions))
	for _, v := range s.sessions {
		out = append(out, v)
	}
	return out
}

// InsertLogin implements ports.ConsoleStore.
func (s *ConsoleStore) InsertLogin(_ context.Context, l domain.ConsoleLogin) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.logins[string(l.StateHash)] = l
	return nil
}

// TakeLogin implements ports.ConsoleStore.
func (s *ConsoleStore) TakeLogin(_ context.Context, h []byte, now time.Time) (domain.ConsoleLogin, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return domain.ConsoleLogin{}, false, s.err
	}
	l, ok := s.logins[string(h)]
	delete(s.logins, string(h))
	if !ok || !now.Before(l.ExpiresAt) {
		return domain.ConsoleLogin{}, false, nil
	}
	return l, true, nil
}

// StartSession implements ports.ConsoleStore.
func (s *ConsoleStore) StartSession(ctx context.Context, subject, name string, sess domain.ConsoleSession, now time.Time,
	record func(ctx context.Context, tx db.DBTX, op domain.Operator) error) (domain.Operator, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return domain.Operator{}, false, s.err
	}
	op, ok := s.operators[subject]
	if !ok || op.Status != domain.OperatorActive {
		return domain.Operator{}, false, nil
	}
	if err := record(ctx, nil, op); err != nil {
		return domain.Operator{}, false, err // nothing is kept: the entry and the session go together
	}
	op.DisplayName, op.LastLoginAt = name, now
	s.operators[subject] = op
	sess.OperatorID = op.ID
	s.sessions[sess.ID] = sess
	return op, true, nil
}

// Session implements ports.ConsoleStore.
func (s *ConsoleStore) Session(_ context.Context, h []byte) (domain.ConsoleSession, domain.Operator, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return domain.ConsoleSession{}, domain.Operator{}, false, s.err
	}
	for _, sess := range s.sessions {
		if bytes.Equal(sess.TokenHash, h) {
			for _, op := range s.operators {
				if op.ID == sess.OperatorID {
					return sess, op, true, nil
				}
			}
		}
	}
	return domain.ConsoleSession{}, domain.Operator{}, false, nil
}

// Touch implements ports.ConsoleStore.
func (s *ConsoleStore) Touch(_ context.Context, id ids.ID, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if sess, ok := s.sessions[id]; ok && sess.RevokedAt.IsZero() && sess.LastSeenAt.Before(now) {
		sess.LastSeenAt = now
		s.sessions[id] = sess
	}
	return nil
}

// Revoke implements ports.ConsoleStore.
func (s *ConsoleStore) Revoke(_ context.Context, id ids.ID, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if sess, ok := s.sessions[id]; ok && sess.RevokedAt.IsZero() {
		sess.RevokedAt = now
		s.sessions[id] = sess
	}
	return nil
}

// InTx implements ports.ConsoleStore. There is no transaction: fn runs once with a nil tx.
func (s *ConsoleStore) InTx(_ context.Context, fn func(tx db.DBTX) error) error {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return fn(nil)
}

// AddOperator implements ports.ConsoleStore.
func (s *ConsoleStore) AddOperator(_ context.Context, op domain.Operator) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.operators[op.Subject]; ok {
		return errors.New("fake: operator exists")
	}
	s.operators[op.Subject] = op
	return nil
}

// SetStatusOnly changes an operator's status and leaves their sessions alone, as a database that was
// edited by hand would: the guard that reads the status on every request must still hold.
func (s *ConsoleStore) SetStatusOnly(subject string, st domain.OperatorStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := s.operators[subject]
	op.Status = st
	s.operators[subject] = op
}

// SetOperatorStatus implements ports.ConsoleStore.
func (s *ConsoleStore) SetOperatorStatus(_ context.Context, subject string, st domain.OperatorStatus, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op, ok := s.operators[subject]
	if !ok {
		return false, nil
	}
	op.Status = st
	s.operators[subject] = op
	if st == domain.OperatorDisabled {
		for id, sess := range s.sessions {
			if sess.OperatorID == op.ID && sess.RevokedAt.IsZero() {
				sess.RevokedAt = now
				s.sessions[id] = sess
			}
		}
	}
	return true, nil
}

// OIDC is a Keycloak that answers what the test says. Set Next before the callback.
type OIDC struct {
	mu     sync.Mutex
	Next   domain.Claims
	Err    error
	Asked  []Exchange
	Issuer string
}

// Exchange is one call to OIDC.Exchange.
type Exchange struct{ Code, Verifier, Nonce string }

var _ ports.OIDC = (*OIDC)(nil)

// AuthURL implements ports.OIDC.
func (o *OIDC) AuthURL(a ports.AuthRequest) string {
	return o.Issuer + "/auth?state=" + a.State + "&nonce=" + a.Nonce + "&code_challenge=" + a.Challenge
}

// Exchange implements ports.OIDC.
func (o *OIDC) Exchange(_ context.Context, code, verifier, nonce string) (domain.Claims, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Asked = append(o.Asked, Exchange{code, verifier, nonce})
	return o.Next, o.Err
}

// EndSessionURL implements ports.OIDC.
func (o *OIDC) EndSessionURL(post string) string { return o.Issuer + "/logout?back=" + post }

// Facts records what the console asked to be put on the platform's chain, and fails when told to.
type Facts struct {
	mu   sync.Mutex
	Err  error
	List []Fact
}

// Fact is one recorded entry.
type Fact struct {
	Fact      ports.Fact
	Subject   ports.Subject
	Principal principal.Principal
}

var _ ports.Facts = (*Facts)(nil)

// RecordPlatform implements ports.Facts.
func (f *Facts) RecordPlatform(ctx context.Context, _ db.DBTX, fact ports.Fact, s ports.Subject) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	p, _ := principal.From(ctx)
	f.List = append(f.List, Fact{Fact: fact, Subject: s, Principal: p})
	return nil
}

// Recorded returns the entries so far.
func (f *Facts) Recorded() []Fact {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.List)
}

// Reader answers the console's reads with what the test put in it.
type Reader struct {
	mu      sync.Mutex
	Clinics []domain.ClinicSummary
	Details map[ids.ID]domain.ClinicDetail
	Counts  domain.Health
	Sig     domain.Signals
	Err     error
	Last    domain.ListFilter
}

var _ ports.ConsoleReader = (*Reader)(nil)

// List implements ports.ConsoleReader. It does not page; it records the filter it was given.
func (r *Reader) List(_ context.Context, f domain.ListFilter) ([]domain.ClinicSummary, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Last = f
	return slices.Clone(r.Clinics), r.Err
}

// Detail implements ports.ConsoleReader.
func (r *Reader) Detail(_ context.Context, id ids.ID) (domain.ClinicDetail, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.Details[id]
	return d, ok, r.Err
}

// Signals implements ports.ConsoleReader: what a test set in Sig, stamped with now.
func (r *Reader) Signals(_ context.Context, now time.Time) (domain.Signals, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sig := r.Sig
	sig.At = now
	return sig, r.Err
}

// Health implements ports.ConsoleReader.
func (r *Reader) Health(_ context.Context, _ time.Time) (domain.Health, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Counts, r.Err
}
