package fake

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// ErrStaffDown is what Break makes a StaffStore return.
var ErrStaffDown = errors.New("fake: the staff store is down")

// ErrNeedsClinic is what a clinic call returns inside a transaction that has no clinic.
var ErrNeedsClinic = errors.New("fake: this call needs a transaction with a clinic")

type userRow struct {
	user        domain.StaffUser
	emailHash   []byte
	emailSealed []byte
}

type membKey struct{ clinic, user ids.ID }

type inviteRow struct {
	inv    domain.Invitation
	sealed []byte
}

type staffState struct {
	logins   map[string]domain.StaffLogin
	users    map[ids.ID]userRow
	sessions map[ids.ID]domain.StaffSession
	ended    map[ids.ID]domain.StaffEnd
	members  map[membKey]domain.Membership
	invites  map[ids.ID]inviteRow
}

func newStaffState() staffState {
	return staffState{
		logins: map[string]domain.StaffLogin{}, users: map[ids.ID]userRow{}, sessions: map[ids.ID]domain.StaffSession{},
		ended: map[ids.ID]domain.StaffEnd{}, members: map[membKey]domain.Membership{}, invites: map[ids.ID]inviteRow{},
	}
}

func (s staffState) clone() staffState {
	c := newStaffState()
	for k, v := range s.logins {
		c.logins[k] = v
	}
	for k, v := range s.users {
		c.users[k] = v
	}
	for k, v := range s.sessions {
		c.sessions[k] = v
	}
	for k, v := range s.ended {
		c.ended[k] = v
	}
	for k, v := range s.members {
		c.members[k] = v
	}
	for k, v := range s.invites {
		c.invites[k] = v
	}
	return c
}

// StaffStore is an in-memory ports.StaffStore. A transaction that fails changes nothing, and a
// transaction for a clinic sees that clinic's memberships and invitations and no other's, as the
// database does.
type StaffStore struct {
	mu    sync.Mutex
	state staffState
	err   error
}

var _ ports.StaffStore = (*StaffStore)(nil)

// NewStaffStore returns an empty store.
func NewStaffStore() *StaffStore { return &StaffStore{state: newStaffState()} }

// Break makes every later transaction fail with err; nil mends it.
func (s *StaffStore) Break(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// InTx implements ports.StaffStore.
func (s *StaffStore) InTx(_ context.Context, clinic ids.ID, fn func(ports.StaffTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	work := s.state.clone()
	if err := fn(&staffTx{st: &work, clinic: clinic}); err != nil {
		return err
	}
	s.state = work
	return nil
}

// Ended returns why a session ended, and false while it has not.
func (s *StaffStore) Ended(session ids.ID) (domain.StaffEnd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.state.ended[session]
	return r, ok
}

// Sessions returns every session, for tests.
func (s *StaffStore) Sessions() []domain.StaffSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.StaffSession
	for _, v := range s.state.sessions {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Users returns every person, for tests.
func (s *StaffStore) Users() []domain.StaffUser {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.StaffUser
	for _, v := range s.state.users {
		out = append(out, v.user)
	}
	return out
}

// AddUser adds an active person with the given roles at a clinic, for tests that start from a team.
func (s *StaffStore) AddUser(u domain.StaffUser, email string, hash []byte, clinic ids.ID, roles ...domain.Role) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u.ID.IsZero() {
		u.ID = ids.New()
	}
	s.state.users[u.ID] = userRow{user: u, emailHash: hash, emailSealed: []byte(email)}
	if len(roles) > 0 {
		s.state.members[membKey{clinic, u.ID}] = domain.Membership{User: u.ID, Roles: roles}
	}
}

type staffTx struct {
	st     *staffState
	clinic ids.ID
}

func (t *staffTx) DB() db.DBTX { return nil }

func (t *staffTx) need() error {
	if t.clinic.IsZero() {
		return ErrNeedsClinic
	}
	return nil
}

func (t *staffTx) InsertLogin(_ context.Context, l domain.StaffLogin) error {
	t.st.logins[hex.EncodeToString(l.StateHash)] = l
	return nil
}

func (t *staffTx) TakeLogin(_ context.Context, stateHash []byte, now time.Time) (domain.StaffLogin, bool, error) {
	k := hex.EncodeToString(stateHash)
	l, ok := t.st.logins[k]
	if !ok {
		return domain.StaffLogin{}, false, nil
	}
	delete(t.st.logins, k)
	return l, l.Fresh(now), nil
}

func (t *staffTx) UserBySubject(_ context.Context, subject string) (domain.StaffUser, bool, error) {
	for _, r := range t.st.users {
		if r.user.Subject == subject {
			return r.user, true, nil
		}
	}
	return domain.StaffUser{}, false, nil
}

func (t *staffTx) UserByID(_ context.Context, id ids.ID) (domain.StaffUser, bool, error) {
	r, ok := t.st.users[id]
	return r.user, ok, nil
}

func (t *staffTx) SaveUser(_ context.Context, u domain.StaffUser, emailHash, emailSealed []byte) error {
	r := t.st.users[u.ID]
	r.user = u
	if emailHash != nil {
		r.emailHash = emailHash
	}
	if emailSealed != nil {
		r.emailSealed = emailSealed
	}
	t.st.users[u.ID] = r
	return nil
}

func (t *staffTx) InsertSession(_ context.Context, s domain.StaffSession) error {
	t.st.sessions[s.ID] = s
	return nil
}

func (t *staffTx) SessionByToken(_ context.Context, tokenHash []byte) (domain.StaffSession, bool, error) {
	for _, s := range t.st.sessions {
		if bytes.Equal(s.TokenHash, tokenHash) {
			return s, true, nil
		}
	}
	return domain.StaffSession{}, false, nil
}

func (t *staffTx) TouchSession(_ context.Context, id ids.ID, at time.Time) error {
	if s, ok := t.st.sessions[id]; ok && !s.Ended && at.After(s.LastSeenAt) {
		s.LastSeenAt = at
		t.st.sessions[id] = s
	}
	return nil
}

func (t *staffTx) ChooseClinic(_ context.Context, id, clinic ids.ID) error {
	if s, ok := t.st.sessions[id]; ok && !s.Ended {
		s.ActiveClinic = clinic
		t.st.sessions[id] = s
	}
	return nil
}

func (t *staffTx) EndSession(_ context.Context, id ids.ID, _ time.Time, why domain.StaffEnd) (bool, error) {
	s, ok := t.st.sessions[id]
	if !ok || s.Ended {
		return false, nil
	}
	s.Ended = true
	t.st.sessions[id] = s
	t.st.ended[id] = why
	return true, nil
}

func (t *staffTx) EndUserSessions(_ context.Context, user, clinic ids.ID, _ time.Time, why domain.StaffEnd) (int, error) {
	n := 0
	for id, s := range t.st.sessions {
		if s.UserID != user || s.Ended || (!clinic.IsZero() && s.ActiveClinic != clinic) {
			continue
		}
		s.Ended = true
		t.st.sessions[id] = s
		t.st.ended[id] = why
		n++
	}
	return n, nil
}

func (t *staffTx) ClinicsOf(_ context.Context, user ids.ID) ([]domain.ClinicRoles, error) {
	var out []domain.ClinicRoles
	for k, m := range t.st.members {
		if k.user == user && len(m.Roles) > 0 {
			roles := slices.Clone(m.Roles)
			slices.Sort(roles)
			out = append(out, domain.ClinicRoles{Clinic: k.clinic, Roles: roles})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Clinic.String() < out[j].Clinic.String() })
	return out, nil
}

func (t *staffTx) MembershipOf(_ context.Context, user ids.ID) (domain.Membership, bool, error) {
	if err := t.need(); err != nil {
		return domain.Membership{}, false, err
	}
	m, ok := t.st.members[membKey{t.clinic, user}]
	if !ok || len(m.Roles) == 0 {
		return domain.Membership{}, false, nil
	}
	m.Roles = slices.Clone(m.Roles)
	slices.Sort(m.Roles)
	return m, true, nil
}

func (t *staffTx) Members(_ context.Context) ([]ports.MemberRow, error) {
	if err := t.need(); err != nil {
		return nil, err
	}
	var out []ports.MemberRow
	for k, m := range t.st.members {
		if k.clinic != t.clinic || len(m.Roles) == 0 {
			continue
		}
		r := t.st.users[k.user]
		m.Roles = slices.Clone(m.Roles)
		slices.Sort(m.Roles)
		out = append(out, ports.MemberRow{User: r.user, Membership: m, EmailSealed: r.emailSealed})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].User.ID.String() < out[j].User.ID.String() })
	return out, nil
}

func (t *staffTx) ActiveOwners(_ context.Context) ([]ids.ID, error) {
	if err := t.need(); err != nil {
		return nil, err
	}
	var out []ids.ID
	for k, m := range t.st.members {
		if k.clinic == t.clinic && m.Has(domain.Owner) {
			out = append(out, k.user)
		}
	}
	return out, nil
}

func (t *staffTx) PutMembership(_ context.Context, m domain.Membership, _ ids.ID, _ time.Time) error {
	if err := t.need(); err != nil {
		return err
	}
	if err := (domain.RoleChange{Roles: m.Roles, ClinicalAccess: m.ClinicalAccess, ClinicWideClinical: m.ClinicWideClinical}).Validate(); err != nil {
		return err
	}
	if _, ok := t.st.users[m.User]; !ok {
		return errors.New("fake: a membership needs a person")
	}
	m.Roles = slices.Clone(m.Roles)
	t.st.members[membKey{t.clinic, m.User}] = m
	return nil
}

func (t *staffTx) InsertInvitation(_ context.Context, i domain.Invitation, sealed []byte) error {
	if err := t.need(); err != nil {
		return err
	}
	if i.Clinic != t.clinic {
		return errors.New("fake: an invitation of another clinic")
	}
	for _, r := range t.st.invites {
		if bytes.Equal(r.inv.TokenHash, i.TokenHash) {
			return errors.New("fake: duplicate invitation token")
		}
	}
	t.st.invites[i.ID] = inviteRow{inv: i, sealed: sealed}
	return nil
}

func (t *staffTx) InvitationByID(_ context.Context, id ids.ID) (domain.Invitation, bool, error) {
	if err := t.need(); err != nil {
		return domain.Invitation{}, false, err
	}
	r, ok := t.st.invites[id]
	if !ok || r.inv.Clinic != t.clinic {
		return domain.Invitation{}, false, nil
	}
	return r.inv, true, nil
}

func (t *staffTx) InvitationByTokenHash(_ context.Context, tokenHash []byte) (domain.Invitation, bool, error) {
	if err := t.need(); err != nil {
		return domain.Invitation{}, false, err
	}
	for _, r := range t.st.invites {
		if r.inv.Clinic == t.clinic && bytes.Equal(r.inv.TokenHash, tokenHash) {
			return r.inv, true, nil
		}
	}
	return domain.Invitation{}, false, nil
}

func (t *staffTx) OpenInvitationFor(_ context.Context, emailHash []byte, role domain.Role, now time.Time) (domain.Invitation, bool, error) {
	if err := t.need(); err != nil {
		return domain.Invitation{}, false, err
	}
	for _, r := range t.st.invites {
		if r.inv.Clinic == t.clinic && r.inv.Role == role && bytes.Equal(r.inv.EmailHash, emailHash) && r.inv.Usable(now) {
			return r.inv, true, nil
		}
	}
	return domain.Invitation{}, false, nil
}

func (t *staffTx) AcceptInvitation(_ context.Context, id ids.ID, at time.Time) (bool, error) {
	if err := t.need(); err != nil {
		return false, err
	}
	r, ok := t.st.invites[id]
	if !ok || r.inv.Clinic != t.clinic || !r.inv.Usable(at) {
		return false, nil
	}
	r.inv.AcceptedAt = at
	t.st.invites[id] = r
	return true, nil
}
