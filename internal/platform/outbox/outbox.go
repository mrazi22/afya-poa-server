package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// DDL returns the SQL that creates a module's outbox table inside its schema. Paste it into the
// module's first migration; the library's tests run this same SQL.
//
// The table holds ids, event types and times, so it is on the reviewed list of tables exempt
// from row-level security (the relay reads across clinics). For that reason an event payload
// must carry ids and times only, never names, phone numbers or clinical text.
func DDL(schema string) (string, error) {
	s, err := db.Ident(schema)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`CREATE TABLE %[1]s.outbox (
    id              uuid PRIMARY KEY,     -- the event id; consumers deduplicate on it
    clinic_id       uuid NOT NULL,
    type            text NOT NULL,        -- for example payment.confirmed; also the routing key
    payload         jsonb NOT NULL,
    occurred_at     timestamptz NOT NULL,
    published_at    timestamptz,          -- set once the broker has confirmed it
    attempts        int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL, -- after a failed publish, not before this time
    last_error      text,
    dead_at         timestamptz           -- parked after too many failures; needs a person
);
CREATE INDEX outbox_pending ON %[1]s.outbox (next_attempt_at, occurred_at)
    WHERE published_at IS NULL AND dead_at IS NULL;
`, s), nil
}

// Event is something that happened, to be announced to the other modules.
type Event struct {
	ID       ids.ID // optional; a new id is made when it is zero
	ClinicID ids.ID // every event belongs to a clinic, unless it is the platform's
	// Platform marks an event of the platform itself (a content release, a setting): it has no clinic,
	// is stored with the nil id, and a consumer must not treat that id as a tenant. An event is either
	// a clinic's or the platform's, never both.
	Platform bool
	// Type is the event name: lower-case words joined by dots, for example "payment.confirmed".
	// It is also the routing key other modules subscribe to.
	Type string
	// Payload is encoded as JSON. Ids and times only, never personal data, and small.
	Payload any
}

// MaxPayloadBytes is the largest JSON payload accepted. Events say what happened and point at it
// by id; they do not carry documents.
const MaxPayloadBytes = 16 << 10

var typePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

// Writer adds events to one module's outbox.
type Writer struct {
	table string
	clock clock.Clock
}

// NewWriter returns the writer for the outbox table in a module's schema.
func NewWriter(schema string, c clock.Clock) (*Writer, error) {
	s, err := db.Ident(schema)
	if err != nil {
		return nil, err
	}
	return &Writer{table: s + ".outbox", clock: c}, nil
}

// Add records the event. Call it with the transaction of the change being announced: the event
// then exists if and only if the change committed. It returns the event id.
func (w *Writer) Add(ctx context.Context, q db.DBTX, e Event) (ids.ID, error) {
	switch {
	case e.Platform && !e.ClinicID.IsZero():
		return ids.ID{}, errors.New("outbox: a platform event has no clinic id")
	case !e.Platform && e.ClinicID.IsZero():
		return ids.ID{}, errors.New("outbox: an event needs a clinic id")
	}
	if !typePattern.MatchString(e.Type) {
		return ids.ID{}, fmt.Errorf("outbox: %q is not a valid event type (use words joined by dots, like payment.confirmed)", e.Type)
	}
	payload := []byte(`{}`)
	if e.Payload != nil {
		var err error
		if payload, err = json.Marshal(e.Payload); err != nil {
			return ids.ID{}, fmt.Errorf("outbox: encode payload of %s: %w", e.Type, err)
		}
	}
	if len(payload) > MaxPayloadBytes {
		return ids.ID{}, fmt.Errorf("outbox: payload of %s is %d bytes; the limit is %d (send ids, not documents)", e.Type, len(payload), MaxPayloadBytes)
	}
	id := e.ID
	if id.IsZero() {
		id = ids.New()
	}
	now := w.clock.Now().UTC()
	_, err := q.Exec(ctx, `INSERT INTO `+w.table+` (id, clinic_id, type, payload, occurred_at, next_attempt_at)
VALUES ($1, $2, $3, $4, $5, $5)`, id, e.ClinicID, e.Type, payload, now)
	if err != nil {
		return ids.ID{}, fmt.Errorf("outbox: add %s: %w", e.Type, err)
	}
	return id, nil
}

// Stats is what the alerts need: events waiting, how long the oldest has waited, and events parked.
type Stats struct {
	Pending          int
	OldestPendingAge time.Duration
	Dead             int
}

// Stats reads the numbers for this module's outbox. Alert when the oldest pending event is old
// (the relay is stuck) or Dead is above zero.
func (w *Writer) Stats(ctx context.Context, q db.DBTX) (Stats, error) {
	var s Stats
	var oldest *time.Time
	err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE dead_at IS NULL), min(occurred_at) FILTER (WHERE dead_at IS NULL), count(*) FILTER (WHERE dead_at IS NOT NULL)
FROM `+w.table+` WHERE published_at IS NULL`).Scan(&s.Pending, &oldest, &s.Dead)
	if err != nil {
		return Stats{}, fmt.Errorf("outbox: stats: %w", err)
	}
	if oldest != nil {
		s.OldestPendingAge = w.clock.Now().Sub(*oldest)
	}
	return s, nil
}
