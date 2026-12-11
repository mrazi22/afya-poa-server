// Package ports holds what the audit use cases need from the outside world.
package ports

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// Row is one entry as it is stored: ids, codes and times only. The database sets the entry's id,
// its time and its row hash, so none of them is here.
type Row struct {
	Clinic      ids.ID
	Category    domain.Category
	Action      string
	Outcome     domain.Outcome
	ActorKind   principal.Kind
	ActorID     ids.ID
	ActorRole   string
	GrantID     ids.ID
	SubjectKind string
	SubjectID   ids.ID
	RequestID   ids.ID
	SessionID   ids.ID
	IPHash      []byte
	UAHash      []byte
	Reason      string
	Sections    []string
	Retention   domain.Retention
}

// Store writes entries.
type Store interface {
	// Insert writes r in the caller's transaction q, so the entry commits or rolls back with the
	// action it describes. With bestEffort the write is wrapped in a savepoint: if it fails, the
	// error is returned but the caller's transaction is still usable.
	Insert(ctx context.Context, q db.DBTX, r Row, bestEffort bool) error

	// InsertOwn writes r in a transaction of its own, on its own connection, for the clinic in
	// r.Clinic, so the entry survives the rollback of the request that caused it.
	InsertOwn(ctx context.Context, r Row) error

	// InsertPlatform writes r, an entry of the platform's own chain, in the caller's transaction q.
	// It goes through audit.record_platform, which fixes the clinic, the actor's kind and the
	// category, so q's role needs no right on the trail.
	InsertPlatform(ctx context.Context, q db.DBTX, r Row) error
}

// Hasher makes the keyed hashes stored in place of an IP address and a device string.
type Hasher interface {
	Hash(purpose, data string) []byte
}
