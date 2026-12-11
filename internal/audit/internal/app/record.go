// Package app holds the audit use cases: Record and RecordDenied.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/audit/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// Errors for a request whose context cannot support an entry. They are programming or wiring
// errors, not user errors: the request fails and nothing is returned.
var (
	ErrNoPrincipal  = errors.New("audit: the context has no verified principal, so there is nobody to record")
	ErrBadPrincipal = errors.New("audit: the principal in the context is incomplete")
	ErrNoClinic     = errors.New("audit: the principal has no clinic; the platform operator's own entries are written with RecordPlatform")
	// ErrNotPlatform is returned by RecordPlatform for a principal that is not the platform operator,
	// and by Record for an action of the platform's chain.
	ErrNotPlatform = errors.New("audit: only the platform operator, outside any clinic, writes the platform's own entries")
)

var roleFormat = regexp.MustCompile(`^[a-z][a-z_]{0,31}$`)

// Recorder writes audit entries. Actor, role, clinic, support grant, session and request come from
// the verified context, never from the caller, so a module cannot forge them.
type Recorder struct {
	Catalogue *domain.Catalogue
	Store     ports.Store
	Hasher    ports.Hasher
	Log       *slog.Logger // where a best-effort failure is reported; defaults to slog.Default()
}

// Record writes an ALLOWED entry in tx, the transaction of the action it describes, so the entry
// exists if and only if the action committed. For a read, call it before returning any data and let
// its error fail the request: a read that cannot be recorded does not happen.
//
// SECURITY entries are best effort: if the write fails it is logged and nil is returned, and tx
// stays usable. Every other category fails closed.
func (r *Recorder) Record(ctx context.Context, tx db.DBTX, e domain.Entry) error {
	row, def, err := r.build(ctx, e, domain.Allowed, false)
	if err != nil {
		return err
	}
	if !def.Category.FailOpen() {
		return r.Store.Insert(ctx, tx, row, false)
	}
	if err := r.Store.Insert(ctx, tx, row, true); err != nil {
		r.logFailure(ctx, row, err)
	}
	return nil
}

// RecordPlatform writes an entry of the platform's own chain in tx, the console's transaction of the
// action it describes. The principal must be the platform operator with an id and no clinic, and the
// action must be of the PLATFORM or SECURITY category. Entries of these categories are never
// best effort here: the console's action fails when its entry cannot be written, as the design says
// for PLATFORM entries.
func (r *Recorder) RecordPlatform(ctx context.Context, tx db.DBTX, e domain.Entry) error {
	def, ok := r.Catalogue.Lookup(e.Action)
	if !ok {
		return domain.ErrUnknownAction
	}
	if def.Category != domain.Platform && def.Category != domain.Security {
		return fmt.Errorf("%w: %s is a %s action", ErrNotPlatform, e.Action, def.Category)
	}
	row, _, err := r.build(ctx, e, domain.Allowed, true)
	if err != nil {
		return err
	}
	return r.Store.InsertPlatform(ctx, tx, row)
}

// RecordDenied writes a DENIED entry on its own connection and transaction, for a request that is
// being refused and rolled back: the refusal must stay on record even though the request's own
// transaction does not. It still writes in the principal's clinic.
func (r *Recorder) RecordDenied(ctx context.Context, e domain.Entry) error {
	row, def, err := r.build(ctx, e, domain.Denied, false)
	if err != nil {
		return err
	}
	if err := r.Store.InsertOwn(ctx, row); err != nil {
		if def.Category.FailOpen() {
			r.logFailure(ctx, row, err)
			return nil
		}
		return err
	}
	return nil
}

// build checks the entry against the catalogue and the principal and turns it into a row.
func (r *Recorder) build(ctx context.Context, e domain.Entry, outcome domain.Outcome, platform bool) (ports.Row, domain.Def, error) {
	def, ok := r.Catalogue.Lookup(e.Action)
	if !ok {
		return ports.Row{}, domain.Def{}, domain.ErrUnknownAction
	}
	if err := def.Check(e); err != nil {
		return ports.Row{}, domain.Def{}, err
	}

	p, ok := principal.From(ctx)
	if !ok {
		return ports.Row{}, domain.Def{}, ErrNoPrincipal
	}
	if platform {
		if p.Kind != principal.Platform || !p.Clinic.IsZero() {
			return ports.Row{}, domain.Def{}, ErrNotPlatform
		}
		if p.ID.IsZero() || (p.Role != "" && !roleFormat.MatchString(p.Role)) {
			return ports.Row{}, domain.Def{}, fmt.Errorf("%w: the operator needs an id and a short lowercase role", ErrBadPrincipal)
		}
	} else if err := checkPrincipal(p); err != nil {
		return ports.Row{}, domain.Def{}, err
	}

	req := principal.RequestFrom(ctx)
	row := ports.Row{
		Clinic:      p.Clinic,
		Category:    def.Category,
		Action:      e.Action.String(),
		Outcome:     outcome,
		ActorKind:   p.Kind,
		ActorID:     p.ID,
		ActorRole:   p.Role,
		GrantID:     p.GrantID,
		SubjectKind: e.Subject.Kind,
		SubjectID:   e.Subject.ID,
		RequestID:   req.ID,
		SessionID:   p.SessionID,
		Reason:      e.Reason,
		Retention:   def.Retention,
	}
	if len(e.Sections) > 0 {
		row.Sections = append([]string(nil), e.Sections...)
	}
	if r.Hasher != nil {
		if req.IP != "" {
			row.IPHash = r.Hasher.Hash("audit.ip", req.IP)
		}
		if req.UserAgent != "" {
			row.UAHash = r.Hasher.Hash("audit.ua", req.UserAgent)
		}
	}
	return row, def, nil
}

func checkPrincipal(p principal.Principal) error {
	switch {
	case !p.Kind.Valid():
		return fmt.Errorf("%w: unknown kind %q", ErrBadPrincipal, p.Kind)
	case p.Clinic.IsZero():
		return ErrNoClinic
	case p.Kind != principal.System && p.ID.IsZero():
		return fmt.Errorf("%w: a %s needs an id", ErrBadPrincipal, p.Kind)
	case p.Kind == principal.Support && p.GrantID.IsZero():
		return fmt.Errorf("%w: support access needs its grant id", ErrBadPrincipal)
	case p.Role != "" && !roleFormat.MatchString(p.Role):
		return fmt.Errorf("%w: the role must be a short lowercase code", ErrBadPrincipal)
	}
	return nil
}

// logFailure reports a best-effort write that failed. It names the action and the clinic, never any
// other part of the entry.
func (r *Recorder) logFailure(ctx context.Context, row ports.Row, err error) {
	log := r.Log
	if log == nil {
		log = slog.Default()
	}
	log.ErrorContext(ctx, "audit write failed", "action", row.Action, "clinic", row.Clinic.String(), "error", err)
}
