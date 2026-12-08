package timers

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

// DDL returns the SQL that creates a module's timer table inside its schema. Paste it into the
// module's first migration that needs timers; the library's tests run this same SQL.
//
// The table holds ids, kinds and times only, never personal data, so it is on the reviewed list
// of tables exempt from row-level security (the workers read across clinics).
func DDL(schema string) (string, error) {
	s, err := db.Ident(schema)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`CREATE TABLE %[1]s.timer (
    id          uuid PRIMARY KEY,
    clinic_id   uuid NOT NULL,
    subject_id  uuid NOT NULL,          -- what the timer is about, for example the consult
    kind        text NOT NULL,          -- the module's own names, for example REVIEW_DUE
    due_at      timestamptz NOT NULL,
    status      text NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'FIRED', 'CANCELLED')),
    attempts    int NOT NULL DEFAULT 0,
    retry_at    timestamptz,           -- after a failed attempt, not before this time
    fired_at    timestamptz,
    last_error  text
);
-- One pending timer per subject and kind; setting it again moves it.
CREATE UNIQUE INDEX timer_one_pending ON %[1]s.timer (subject_id, kind) WHERE status = 'PENDING';
CREATE INDEX timer_due ON %[1]s.timer (due_at) WHERE status = 'PENDING';
`, s), nil
}

// Store creates and cancels one module's timers. It does not run them; see Runner.
type Store struct{ table string }

// New returns the store for the timer table in a module's schema.
func New(schema string) (*Store, error) {
	s, err := db.Ident(schema)
	if err != nil {
		return nil, err
	}
	return &Store{table: s + ".timer"}, nil
}

// NewTimer describes a timer to create.
type NewTimer struct {
	ClinicID  ids.ID
	SubjectID ids.ID
	Kind      string
	DueAt     time.Time
}

// Set creates a timer, or moves the pending one with the same subject and kind to the new due
// time (and clears its failures). Call it with the transaction of the change that needs the
// timer, so the state change and its clock commit together or not at all.
func (s *Store) Set(ctx context.Context, q db.DBTX, t NewTimer) error {
	if t.ClinicID.IsZero() || t.SubjectID.IsZero() || t.Kind == "" || t.DueAt.IsZero() {
		return errors.New("timers: a timer needs a clinic, a subject, a kind and a due time")
	}
	_, err := q.Exec(ctx, `INSERT INTO `+s.table+` (id, clinic_id, subject_id, kind, due_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (subject_id, kind) WHERE status = 'PENDING'
DO UPDATE SET due_at = EXCLUDED.due_at, attempts = 0, retry_at = NULL, last_error = NULL`,
		ids.New(), t.ClinicID, t.SubjectID, t.Kind, t.DueAt.UTC())
	if err != nil {
		return fmt.Errorf("timers: set %s: %w", t.Kind, err)
	}
	return nil
}

// Cancel cancels the pending timers of a subject, only those of the given kinds, or all of them
// when no kind is given. It returns how many were cancelled.
func (s *Store) Cancel(ctx context.Context, q db.DBTX, subject ids.ID, kinds ...string) (int, error) {
	tag, err := q.Exec(ctx, `UPDATE `+s.table+` SET status = 'CANCELLED'
WHERE subject_id = $1 AND status = 'PENDING' AND (coalesce(cardinality($2::text[]), 0) = 0 OR kind = ANY($2))`,
		subject, kinds)
	if err != nil {
		return 0, fmt.Errorf("timers: cancel: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// Lag is how long the oldest pending timer has been overdue, or zero if none is. Alert when it
// grows: a late clock is a late reminder.
func (s *Store) Lag(ctx context.Context, q db.DBTX, now time.Time) (time.Duration, error) {
	var oldest *time.Time
	err := q.QueryRow(ctx, `SELECT min(due_at) FROM `+s.table+` WHERE status = 'PENDING' AND due_at <= $1`, now.UTC()).Scan(&oldest)
	if err != nil {
		return 0, fmt.Errorf("timers: lag: %w", err)
	}
	if oldest == nil {
		return 0, nil
	}
	return now.Sub(*oldest), nil
}

// Stuck counts pending timers that have failed maxAttempts times and are no longer retried.
// Alert when it is above zero.
func (s *Store) Stuck(ctx context.Context, q db.DBTX, maxAttempts int) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM `+s.table+` WHERE status = 'PENDING' AND attempts >= $1`, maxAttempts).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("timers: stuck: %w", err)
	}
	return n, nil
}

// Timer is a timer that has come due.
type Timer struct {
	ID        ids.ID
	ClinicID  ids.ID
	SubjectID ids.ID
	Kind      string
	DueAt     time.Time
	Attempts  int // failed attempts so far
}

// Handler does what a timer is for. It runs inside the timer's transaction: its writes and the
// timer being marked FIRED commit together. It must check the current state first (a late fire
// must be harmless) and return an error rather than panic. On an error everything the handler
// wrote is undone and the timer is retried later.
type Handler func(ctx context.Context, tx pgx.Tx, t Timer) error

// Runner fires due timers. Run as many runners as you like, in any number of processes: each
// timer is claimed with a row lock (SKIP LOCKED), so it fires once.
type Runner struct {
	Store    *Store
	Pool     db.Beginner // a *pgxpool.Pool
	Clock    clock.Clock
	Handlers map[string]Handler // by kind; a due timer with no handler counts as a failure

	// MaxAttempts is how many failures a timer gets before it is parked (default 5). Parked
	// timers stay PENDING and show up in Store.Stuck.
	MaxAttempts int
	// Backoff is how long to wait after the nth failure (default 5 seconds doubling, up to 10
	// minutes, with some jitter).
	Backoff func(failures int) time.Duration
	// PassLimit stops one RunOnce after this many timers so one pass cannot run forever (default 1000).
	PassLimit int
	Logger    *slog.Logger
}

func (r *Runner) maxAttempts() int {
	if r.MaxAttempts > 0 {
		return r.MaxAttempts
	}
	return 5
}

func (r *Runner) backoff(failures int) time.Duration {
	if r.Backoff != nil {
		return r.Backoff(failures)
	}
	d := 5 * time.Second << min(failures-1, 7)
	d = min(d, 10*time.Minute)
	return d - d/5 + time.Duration(rand.Int64N(int64(d)*2/5+1)) // plus or minus 20 percent
}

// RunOnce fires everything that is due, oldest first, and returns how many timers fired. After
// a restart it simply finds everything that came due while the server was down and fires it in order.
func (r *Runner) RunOnce(ctx context.Context) (int, error) {
	limit := r.PassLimit
	if limit <= 0 {
		limit = 1000
	}
	fired := 0
	for fired < limit {
		if err := ctx.Err(); err != nil {
			return fired, err
		}
		found, ok, err := r.fireOne(ctx)
		if err != nil {
			return fired, err
		}
		if !found {
			break
		}
		if ok {
			fired++
		}
	}
	return fired, nil
}

// Run calls RunOnce every interval until ctx is cancelled. Errors are logged, not fatal: a
// database that is briefly away must not stop the clock for good.
func (r *Runner) Run(ctx context.Context, every time.Duration) {
	log := r.Logger
	if log == nil {
		log = slog.Default()
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if _, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			log.Error("timers: pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// fireOne claims the oldest due timer and runs its handler. found says whether there was one to
// claim; fired says whether it fired (false when the handler failed and the failure was recorded).
func (r *Runner) fireOne(ctx context.Context) (found, fired bool, err error) {
	now := r.Clock.Now().UTC()
	err = db.InTx(ctx, r.Pool, func(tx pgx.Tx) error {
		var t Timer
		row := tx.QueryRow(ctx, `SELECT id, clinic_id, subject_id, kind, due_at, attempts FROM `+r.Store.table+`
WHERE status = 'PENDING' AND due_at <= $1 AND attempts < $2 AND (retry_at IS NULL OR retry_at <= $1)
ORDER BY due_at, id
LIMIT 1
FOR UPDATE SKIP LOCKED`, now, r.maxAttempts())
		if err := row.Scan(&t.ID, &t.ClinicID, &t.SubjectID, &t.Kind, &t.DueAt, &t.Attempts); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("timers: claim: %w", err)
		}
		found = true

		// The handler runs in a savepoint, so a failure undoes only its own writes and the
		// failure is recorded in this same transaction, still holding the row lock.
		if herr := r.handle(ctx, tx, t); herr != nil {
			failures := t.Attempts + 1
			_, err := tx.Exec(ctx, `UPDATE `+r.Store.table+` SET attempts = $2, last_error = $3, retry_at = $4 WHERE id = $1`,
				t.ID, failures, herr.Error(), now.Add(r.backoff(failures)))
			return err
		}
		fired = true
		_, err := tx.Exec(ctx, `UPDATE `+r.Store.table+` SET status = 'FIRED', fired_at = $2 WHERE id = $1`, t.ID, now)
		return err
	})
	return found, fired, err
}

func (r *Runner) handle(ctx context.Context, tx pgx.Tx, t Timer) error {
	h := r.Handlers[t.Kind]
	if h == nil {
		return fmt.Errorf("no handler for timer kind %q", t.Kind)
	}
	sp, err := tx.Begin(ctx) // a savepoint
	if err != nil {
		return err
	}
	if err := h(ctx, sp, t); err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	return sp.Commit(ctx)
}
