package inbox

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// DDL returns the SQL that creates a module's inbox table inside its schema. Paste it into the
// module's first migration; the library's tests run this same SQL.
func DDL(schema string) (string, error) {
	s, err := db.Ident(schema)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`CREATE TABLE %[1]s.inbox (
    event_id    uuid NOT NULL,
    consumer    text NOT NULL,            -- the handler that applied it, so two handlers can both see an event
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (event_id, consumer)
);
`, s), nil
}

// Inbox remembers which events a module's handlers have already applied, so an event delivered
// twice (the broker and the relay both deliver at least once) is applied once.
type Inbox struct{ table string }

// New returns the inbox for the table in a module's schema.
func New(schema string) (*Inbox, error) {
	s, err := db.Ident(schema)
	if err != nil {
		return nil, err
	}
	return &Inbox{table: s + ".inbox"}, nil
}

// Once records that consumer has applied the event and reports whether this is the first time.
// Call it first, inside the transaction that applies the event: if the transaction rolls back,
// the record goes with it and the redelivered event gets applied then. If two deliveries race,
// the second waits for the first to finish and then sees that it is not first.
func (i *Inbox) Once(ctx context.Context, q db.DBTX, eventID ids.ID, consumer string) (bool, error) {
	tag, err := q.Exec(ctx, `INSERT INTO `+i.table+` (event_id, consumer) VALUES ($1, $2) ON CONFLICT DO NOTHING`, eventID, consumer)
	if err != nil {
		return false, fmt.Errorf("inbox: record %s: %w", eventID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// Handle is the whole pattern in one call: in one transaction, record the event and, only if it
// is new, run apply. A duplicate event returns nil without calling apply.
func (i *Inbox) Handle(ctx context.Context, pool db.Beginner, consumer string, eventID ids.ID, apply func(tx pgx.Tx) error) error {
	return db.InTx(ctx, pool, func(tx pgx.Tx) error {
		first, err := i.Once(ctx, tx, eventID, consumer)
		if err != nil || !first {
			return err
		}
		return apply(tx)
	})
}

// Purge forgets events received before the given time and returns how many rows it removed. Only
// purge older than the longest time an event can be redelivered.
func (i *Inbox) Purge(ctx context.Context, q db.DBTX, before time.Time) (int, error) {
	tag, err := q.Exec(ctx, `DELETE FROM `+i.table+` WHERE received_at < $1`, before.UTC())
	if err != nil {
		return 0, fmt.Errorf("inbox: purge: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
