package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// Message is an event as the relay hands it to a Publisher.
type Message struct {
	ID         ids.ID
	ClinicID   ids.ID
	Type       string
	Payload    []byte // JSON
	OccurredAt time.Time
}

// Publisher sends a message to the broker. Publish returns nil only after the broker has
// confirmed it has the message. Return an error that wraps ErrUnavailable when the broker cannot
// be reached; return any other error when this particular message was refused.
type Publisher interface {
	Publish(ctx context.Context, m Message) error
}

// ErrUnavailable means the broker could not be reached. The relay stops its pass and does not
// count the attempt against the event, so a long outage never parks events.
var ErrUnavailable = errors.New("outbox: broker unavailable")

// Relay publishes the events written to the outboxes of one or more modules.
//
// Delivery is at least once: if the process stops after the broker confirmed a message but before
// the relay recorded it, the event is published again after a restart. Consumers deduplicate on
// the event id (package inbox). Several relays can run at once; each event is claimed with a row
// lock, so they do not publish the same event together.
type Relay struct {
	Pool      db.Beginner // a *pgxpool.Pool
	Schemas   []string    // the modules' schemas, each with an outbox table
	Publisher Publisher
	Clock     clock.Clock

	BatchSize   int // events per transaction (default 100)
	MaxAttempts int // failures before an event is parked in dead_at (default 8)
	// Backoff is how long to wait after the nth failure (default 1 second doubling, up to 10
	// minutes, with some jitter).
	Backoff func(failures int) time.Duration
	Logger  *slog.Logger
}

func (r *Relay) batchSize() int {
	if r.BatchSize > 0 {
		return r.BatchSize
	}
	return 100
}

func (r *Relay) maxAttempts() int {
	if r.MaxAttempts > 0 {
		return r.MaxAttempts
	}
	return 8
}

func (r *Relay) backoff(failures int) time.Duration {
	if r.Backoff != nil {
		return r.Backoff(failures)
	}
	d := time.Second << min(failures-1, 9)
	d = min(d, 10*time.Minute)
	return d - d/5 + time.Duration(rand.Int64N(int64(d)*2/5+1)) // plus or minus 20 percent
}

// RunOnce publishes everything that is waiting and returns how many events were published. If
// the broker is unavailable it returns what it managed along with an error wrapping ErrUnavailable.
func (r *Relay) RunOnce(ctx context.Context) (int, error) {
	total := 0
	for _, schema := range r.Schemas {
		table, err := db.Ident(schema)
		if err != nil {
			return total, fmt.Errorf("outbox: %w", err)
		}
		for {
			n, more, err := r.publishBatch(ctx, table+".outbox")
			total += n
			if err != nil {
				return total, err
			}
			if !more {
				break
			}
		}
	}
	return total, nil
}

// Run calls RunOnce every interval until ctx is cancelled. Errors are logged, not fatal.
func (r *Relay) Run(ctx context.Context, every time.Duration) {
	log := r.Logger
	if log == nil {
		log = slog.Default()
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if _, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			log.Error("outbox: pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

type pending struct {
	Message
	attempts int
}

// publishBatch claims up to BatchSize due events from one table, publishes them in order, and
// records the result of each, all in one transaction. more is true when the batch was full.
func (r *Relay) publishBatch(ctx context.Context, table string) (published int, more bool, err error) {
	now := r.Clock.Now().UTC()
	var unavailable error
	err = db.InTx(ctx, r.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, clinic_id, type, payload, occurred_at, attempts FROM `+table+`
WHERE published_at IS NULL AND dead_at IS NULL AND next_attempt_at <= $1
ORDER BY occurred_at, id
LIMIT $2
FOR UPDATE SKIP LOCKED`, now, r.batchSize())
		if err != nil {
			return fmt.Errorf("outbox: claim: %w", err)
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pending, error) {
			var p pending
			err := row.Scan(&p.ID, &p.ClinicID, &p.Type, &p.Payload, &p.OccurredAt, &p.attempts)
			return p, err
		})
		if err != nil {
			return fmt.Errorf("outbox: read batch: %w", err)
		}
		more = len(batch) == r.batchSize()

		for _, p := range batch {
			perr := r.Publisher.Publish(ctx, p.Message)
			switch {
			case perr == nil:
				if _, err := tx.Exec(ctx, `UPDATE `+table+` SET published_at = $2 WHERE id = $1`, p.ID, now); err != nil {
					return err
				}
				published++
			case errors.Is(perr, ErrUnavailable) || ctx.Err() != nil:
				// Not this event's fault: leave it and everything after it for the next pass.
				unavailable = perr
				more = false
				return nil
			default:
				failures := p.attempts + 1
				if failures >= r.maxAttempts() {
					_, err = tx.Exec(ctx, `UPDATE `+table+` SET attempts = $2, last_error = $3, dead_at = $4 WHERE id = $1`,
						p.ID, failures, perr.Error(), now)
				} else {
					_, err = tx.Exec(ctx, `UPDATE `+table+` SET attempts = $2, last_error = $3, next_attempt_at = $4 WHERE id = $1`,
						p.ID, failures, perr.Error(), now.Add(r.backoff(failures)))
				}
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil && unavailable != nil {
		err = unavailable
	}
	return published, more, err
}
