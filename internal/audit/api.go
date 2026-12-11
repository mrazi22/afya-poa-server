package audit

// This file is the public contract of the audit module: the interface other modules may call and
// the types it takes and returns.

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
)

// An ActionKey names one recordable action. The keys are the variables declared in this package's
// actions_<module>.go files; there is no way to make one from a string, so a key that is not in the
// catalogue does not compile. The zero value is refused with ErrUnknownAction.
type ActionKey = domain.ActionKey

// An Entry is what a module hands to Record: the action, what it was done to, the reason where the
// catalogue asks for one, and for a patient page which sections were shown. Who did it, in which
// clinic and in which request are not here: they come from the verified context, so a module cannot
// forge them.
type Entry = domain.Entry

// A Subject is what an action was done to: a kind such as "patient" and the id, never a name.
type Subject = domain.Subject

// Audit is how every other module records what happened. Modules receive it from internal/wiring.
type Audit interface {
	// Record writes an entry in tx, the transaction of the action it describes, so the entry exists
	// if and only if the action committed. For a read, call it before returning any data and let its
	// error fail the request: a read that cannot be recorded does not happen. (SECURITY entries are
	// the exception: they are best effort, and a failed write is logged and returns nil.)
	//
	// The principal and the request must be in ctx (internal/platform/principal), and ctx and tx
	// must belong to the same clinic (internal/platform/tenant.InTx); an entry written for another
	// clinic than the transaction's is refused by the database.
	Record(ctx context.Context, tx db.DBTX, e Entry) error

	// RecordPlatform writes an entry of the platform's own chain in tx, the console's transaction of
	// the action it describes. The context's principal must be the platform operator (an id, no
	// clinic) and the action of the PLATFORM or SECURITY category; anything else is ErrNotPlatform.
	// It fails closed: if the entry cannot be written, the console's action does not happen.
	RecordPlatform(ctx context.Context, tx db.DBTX, e Entry) error

	// RecordDenied writes a DENIED entry on its own connection, in its own transaction, for a request
	// that is being refused and rolled back: the refusal stays on record although the request's
	// transaction does not.
	RecordDenied(ctx context.Context, e Entry) error
}

var _ Audit = (*app.Recorder)(nil)

// Errors Record and RecordDenied return when an entry breaks the catalogue's rules or the context
// cannot support one. Match them with errors.Is.
var (
	ErrUnknownAction      = domain.ErrUnknownAction
	ErrReasonRequired     = domain.ErrReasonRequired
	ErrReasonNotAllowed   = domain.ErrReasonNotAllowed
	ErrReasonTooLong      = domain.ErrReasonTooLong
	ErrReasonPersonalData = domain.ErrReasonPersonalData
	ErrSubjectRequired    = domain.ErrSubjectRequired
	ErrSubjectNotAllowed  = domain.ErrSubjectNotAllowed
	ErrSectionNotAllowed  = domain.ErrSectionNotAllowed

	ErrNotPlatform  = app.ErrNotPlatform
	ErrNoPrincipal  = app.ErrNoPrincipal
	ErrBadPrincipal = app.ErrBadPrincipal
	ErrNoClinic     = app.ErrNoClinic
)
