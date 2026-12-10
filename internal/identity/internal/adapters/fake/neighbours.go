package fake

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// Errors the fakes return, and that tests match.
var (
	ErrNoClinic    = errors.New("fake: a transaction needs a clinic")
	ErrWrongClinic = errors.New("fake: a row for another clinic than the transaction's")
	ErrDuplicate   = errors.New("fake: a row with that id or token exists already")
	ErrNotFound    = errors.New("fake: no such row")
	ErrUnavailable = errors.New("fake: unavailable")
)

// Messenger is a fake Messaging. It keeps the codes it was asked to send, which is how a test
// reads the code a patient would have received.
type Messenger struct {
	mu       sync.Mutex
	sent     []ports.CodeMessage
	links    []ids.ID
	FailSend error // returned by SendCode while set
	FailLink error // returned by LinkUsed while set
}

var _ ports.Messenger = (*Messenger)(nil)

// SendCode implements ports.Messenger.
func (m *Messenger) SendCode(_ context.Context, msg ports.CodeMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailSend != nil {
		return m.FailSend
	}
	m.sent = append(m.sent, msg)
	return nil
}

// LinkUsed implements ports.Messenger.
func (m *Messenger) LinkUsed(_ context.Context, _, link ids.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailLink != nil {
		return m.FailLink
	}
	m.links = append(m.links, link)
	return nil
}

// Sent returns the codes sent so far, oldest first.
func (m *Messenger) Sent() []ports.CodeMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ports.CodeMessage(nil), m.sent...)
}

// Last returns the code most recently sent, and false when none was.
func (m *Messenger) Last() (ports.CodeMessage, bool) {
	s := m.Sent()
	if len(s) == 0 {
		return ports.CodeMessage{}, false
	}
	return s[len(s)-1], true
}

// LinksUsed returns the links reported as used.
func (m *Messenger) LinksUsed() []ids.ID {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]ids.ID(nil), m.links...)
}

// Sealer encrypts with AES-GCM under a random key per clinic, held in memory, and binds each value
// to its clinic, so a value sealed for one clinic does not open for another, as with real clinic
// keys.
type Sealer struct {
	mu   sync.Mutex
	keys map[ids.ID][]byte
}

var _ ports.Sealer = (*Sealer)(nil)

func (s *Sealer) aead(clinic ids.ID) (cipher.AEAD, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys == nil {
		s.keys = map[ids.ID][]byte{}
	}
	key, ok := s.keys[clinic]
	if !ok {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		s.keys[clinic] = key
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal implements ports.Sealer.
func (s *Sealer) Seal(_ context.Context, clinic ids.ID, plain []byte) ([]byte, error) {
	a, err := s.aead(clinic)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, plain, []byte(clinic.String())), nil
}

// Open implements ports.Sealer.
func (s *Sealer) Open(_ context.Context, clinic ids.ID, sealed []byte) ([]byte, error) {
	a, err := s.aead(clinic)
	if err != nil {
		return nil, err
	}
	if len(sealed) < a.NonceSize() {
		return nil, errors.New("fake: not a sealed value")
	}
	return a.Open(nil, sealed[:a.NonceSize()], sealed[a.NonceSize():], []byte(clinic.String()))
}

// Clinics is a fake Tenancy: the clinics it was told about are open, with the budget they were
// given; every other clinic is closed.
type Clinics struct {
	mu   sync.Mutex
	open map[ids.ID]ports.ClinicPolicy
	Fail error
}

var _ ports.Clinics = (*Clinics)(nil)

// Open makes a clinic open for patient sign-in with the given budget (the zero budget means the
// default).
func (c *Clinics) Open(clinic ids.ID, budget domain.CodeBudget) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		c.open = map[ids.ID]ports.ClinicPolicy{}
	}
	c.open[clinic] = ports.ClinicPolicy{SignInOpen: true, Budget: budget}
}

// Close makes a clinic closed again.
func (c *Clinics) Close(clinic ids.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.open, clinic)
}

// SignInPolicy implements ports.Clinics.
func (c *Clinics) SignInPolicy(_ context.Context, clinic ids.ID) (ports.ClinicPolicy, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Fail != nil {
		return ports.ClinicPolicy{}, c.Fail
	}
	return c.open[clinic], nil
}

// Bookings is a fake of the question "does this phone have a booking": it knows the phones it was
// told about.
type Bookings struct {
	mu   sync.Mutex
	set  map[ids.ID]map[domain.Phone]bool
	Fail error
}

var _ ports.Bookings = (*Bookings)(nil)

// Add says that a phone has a booking at a clinic.
func (b *Bookings) Add(clinic ids.ID, phone domain.Phone) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.set == nil {
		b.set = map[ids.ID]map[domain.Phone]bool{}
	}
	if b.set[clinic] == nil {
		b.set[clinic] = map[domain.Phone]bool{}
	}
	b.set[clinic][phone] = true
}

// HasBooking implements ports.Bookings.
func (b *Bookings) HasBooking(_ context.Context, clinic ids.ID, phone domain.Phone) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Fail != nil {
		return false, b.Fail
	}
	return b.set[clinic][phone], nil
}

// A Recorded is one audit fact the fake saw, with who it was recorded as.
type Recorded struct {
	Fact      ports.Fact
	Subject   ports.Subject
	Reason    string
	ActorKind principal.Kind
	ActorID   ids.ID
	Clinic    ids.ID
	Session   ids.ID
}

// Audit is a fake audit trail for Identity's own tests. It records what it was given and who the
// principal in the context was, and applies no catalogue (internal/wiring tests the real one).
type Audit struct {
	mu   sync.Mutex
	rows []Recorded
	Fail error
}

var _ ports.Audit = (*Audit)(nil)

// Record implements ports.Audit.
func (a *Audit) Record(ctx context.Context, _ db.DBTX, f ports.Fact, s ports.Subject, reason string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Fail != nil {
		return a.Fail
	}
	p, _ := principal.From(ctx)
	a.rows = append(a.rows, Recorded{Fact: f, Subject: s, Reason: reason, ActorKind: p.Kind, ActorID: p.ID, Clinic: p.Clinic, Session: p.SessionID})
	return nil
}

// Rows returns what was recorded, oldest first.
func (a *Audit) Rows() []Recorded {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Recorded(nil), a.rows...)
}

// Count returns how many times the fact was recorded.
func (a *Audit) Count(f ports.Fact) int {
	n := 0
	for _, r := range a.Rows() {
		if r.Fact == f {
			n++
		}
	}
	return n
}

// Events is a fake outbox.
type Events struct {
	mu     sync.Mutex
	events []ports.Event
	Fail   error
}

var _ ports.Events = (*Events)(nil)

// Raise implements ports.Events.
func (e *Events) Raise(_ context.Context, _ db.DBTX, ev ports.Event) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Fail != nil {
		return e.Fail
	}
	e.events = append(e.events, ev)
	return nil
}

// All returns the events raised, oldest first.
func (e *Events) All() []ports.Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]ports.Event(nil), e.events...)
}

// OfType returns the events of one type.
func (e *Events) OfType(t string) []ports.Event {
	var out []ports.Event
	for _, ev := range e.All() {
		if ev.Type == t {
			out = append(out, ev)
		}
	}
	return out
}
