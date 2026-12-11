// Package postgres writes audit entries to the audit schema. The SQL is a plain INSERT: the
// database stamps the id, the time and the hash, and row-level security refuses a row whose clinic
// is not the one the transaction belongs to.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
)

// Store writes entries with the API's connection pool.
type Store struct {
	Pool db.Beginner
}

var _ ports.Store = (*Store)(nil)

// The columns the API role may name. id, at and row_hash are left out on purpose: the database
// fills them in, and the role has no right to set them.
const insertEntry = `
INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, actor_role, grant_id,
                         subject_kind, subject_id, request_id, session_id, ip_hash, ua_hash, reason, sections, retention)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`

// Insert implements ports.Store.
func (s *Store) Insert(ctx context.Context, q db.DBTX, r ports.Row, bestEffort bool) error {
	if !bestEffort {
		return write(ctx, q, r)
	}
	// A failed statement aborts the whole transaction in Postgres. Under a savepoint only the
	// savepoint is lost, and the request carries on.
	starter, ok := q.(interface {
		Begin(context.Context) (pgx.Tx, error)
	})
	if !ok {
		return write(ctx, q, r)
	}
	sp, err := starter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("audit: start a savepoint: %w", err)
	}
	if err := write(ctx, sp, r); err != nil {
		_ = sp.Rollback(context.WithoutCancel(ctx))
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return fmt.Errorf("audit: release the savepoint: %w", err)
	}
	return nil
}

// insertPlatform is the console's door: the function fixes the clinic (the nil uuid), the actor's kind
// and the category's family, so the console role needs no right on the table.
const insertPlatform = `SELECT audit.record_platform($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`

// InsertPlatform implements ports.Store.
func (s *Store) InsertPlatform(ctx context.Context, q db.DBTX, r ports.Row) error {
	_, err := q.Exec(ctx, insertPlatform,
		string(r.Category), r.Action, string(r.Outcome), nullID(r.ActorID), nullText(r.ActorRole),
		nullText(r.SubjectKind), nullID(r.SubjectID), nullID(r.RequestID), nullID(r.SessionID),
		nullBytes(r.IPHash), nullBytes(r.UAHash), nullText(r.Reason), string(r.Retention))
	if err != nil {
		return describe(err)
	}
	return nil
}

// InsertOwn implements ports.Store. It opens a transaction of its own for the entry's clinic, so the
// entry commits whatever becomes of the request.
func (s *Store) InsertOwn(ctx context.Context, r ports.Row) error {
	// The write must complete even when the request is already being cancelled: this is the
	// record of a refusal, written on the way out. A time limit keeps it from hanging forever.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ownWriteLimit)
	defer cancel()
	ctx = tenant.With(ctx, r.Clinic)
	return tenant.InTx(ctx, s.Pool, func(tx pgx.Tx) error { return write(ctx, tx, r) })
}

// ownWriteLimit is how long a denied entry may take to write on its own connection.
const ownWriteLimit = 5 * time.Second

func write(ctx context.Context, q db.DBTX, r ports.Row) error {
	_, err := q.Exec(ctx, insertEntry,
		r.Clinic, string(r.Category), r.Action, string(r.Outcome),
		string(r.ActorKind), nullID(r.ActorID), nullText(r.ActorRole), nullID(r.GrantID),
		nullText(r.SubjectKind), nullID(r.SubjectID), nullID(r.RequestID), nullID(r.SessionID),
		nullBytes(r.IPHash), nullBytes(r.UAHash), nullText(r.Reason), nullStrings(r.Sections),
		string(r.Retention))
	if err != nil {
		return describe(err)
	}
	return nil
}

// describe turns a database error into one that is safe to log: Postgres puts the failing row, with
// its values, in an error's detail, and an audit failure must not copy that into the logs.
func describe(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("audit: write entry: %s (SQLSTATE %s, constraint %q)", pgErr.Message, pgErr.Code, pgErr.ConstraintName)
	}
	return fmt.Errorf("audit: write entry: %w", err)
}

func nullID(id ids.ID) any {
	if id.IsZero() {
		return nil
	}
	return id
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullBytes(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func nullStrings(s []string) any {
	if len(s) == 0 {
		return nil
	}
	return s
}
