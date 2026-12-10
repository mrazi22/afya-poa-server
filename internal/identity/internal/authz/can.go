package authz

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// The answers Can gives besides yes. Match them with errors.Is.
var (
	// ErrForbidden: the actor may not do this. The default answer.
	ErrForbidden = errors.New("identity: forbidden")
	// ErrStepUp: the actor may do this, but must sign in with a second factor again first. It is
	// given only to someone who would be allowed, so it reveals nothing to someone who is not.
	ErrStepUp = errors.New("identity: a recent multi-factor sign-in is needed")
	// ErrUnauthenticated: there is no actor in the context. Every request is authenticated first;
	// reaching Can without one is a wiring mistake and is refused like any other.
	ErrUnauthenticated = errors.New("identity: no signed-in actor in the context")
)

// A Refusal is what is recorded when Can says no: which permission and what it was asked about.
// The permission name goes in as the entry's reason, which the audit catalogue allows for this
// action; no name, number or content ever does.
type Refusal struct {
	Permission string
	Kind       ResourceKind
	ID         ids.ID
}

// Refusals records refusals. wiring implements it with the audit module's RecordDenied, which
// writes on its own connection, so the entry survives the rollback of the refused request.
type Refusals interface {
	Refused(ctx context.Context, r Refusal) error
}

// Authz answers "may this actor do this to that?".
type Authz struct {
	catalogue *Catalogue
	clock     clock.Clock
	refusals  Refusals
	log       *slog.Logger
}

// New returns an Authz over the catalogue. A nil clock means the system clock and a nil log means
// slog.Default().
func New(c *Catalogue, clk clock.Clock, refusals Refusals, log *slog.Logger) *Authz {
	if clk == nil {
		clk = clock.System{}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Authz{catalogue: c, clock: clk, refusals: refusals, log: log}
}

// Can decides whether the actor in ctx may do perm to res. It returns nil to allow, ErrForbidden or
// ErrStepUp. The order matters and follows the design:
//
//  1. the clinic first, always: an actor of one clinic never reaches another's resource;
//  2. the catalogue: a permission nobody holds, or this actor's role does not hold, is refused
//     (deny by default);
//  3. the relationship: assigned doctor, own records, the clinic's switches, the grant's scope;
//  4. only then the multi-factor check, so a refusal is never mistaken for a request to sign in.
//
// A refusal is recorded through Refusals before it returns. Allowing is not recorded here: the
// module's own Record call writes the ACCESS or CHANGE entry in the action's transaction (AU2).
func (a *Authz) Can(ctx context.Context, perm Permission, res Resource) error {
	actor, ok := From(ctx)
	if !ok {
		return ErrUnauthenticated
	}
	now := a.clock.Now()

	if err := a.decide(ctx, actor, perm, res, now); err != nil {
		if errors.Is(err, ErrForbidden) {
			a.record(ctx, perm, res)
		}
		return err
	}
	return nil
}

func (a *Authz) decide(ctx context.Context, actor Actor, perm Permission, res Resource, now time.Time) error {
	// The actor must be well formed, and must be the principal everybody else will see: the two
	// are derived together, so a mismatch means somebody replaced the principal afterwards.
	if actor.check() != nil {
		return ErrForbidden
	}
	if p, ok := principal.From(ctx); !ok || p != actor.Principal() {
		return ErrForbidden
	}

	// 1. The clinic first.
	if actor.Clinic != res.Clinic || !res.Kind.Valid() {
		return ErrForbidden
	}

	// 2 and 3. The catalogue and the relationship.
	rule, ok := a.catalogue.Lookup(perm)
	if !ok || !rule.allows(actor, res, now) {
		return ErrForbidden
	}

	// 4. Sensitive actions need a recent second factor.
	if rule.FreshMFA && !actor.fresh(now) {
		return ErrStepUp
	}
	return nil
}

// allows reports whether the rule lets this actor do it to this resource at this time, ignoring the
// multi-factor check.
func (r Rule) allows(a Actor, res Resource, now time.Time) bool {
	switch a.Kind {
	case principal.Patient:
		return r.Patient && a.Bound && !a.ID.IsZero() && res.Patient == a.ID
	case principal.Staff:
		return slices.ContainsFunc(r.Staff, func(g StaffGrant) bool {
			return slices.Contains(a.Roles, g.Role) && g.If.holds(a, res)
		})
	case principal.Platform:
		return r.Platform
	case principal.Support:
		g := a.Grant
		if g == nil || !now.Before(g.ExpiresAt) {
			return false // outside an unexpired grant there is no support access at all
		}
		switch r.Support {
		case SupportMetadata:
			return g.Scope == ScopeMetadata || g.Scope == ScopeClinical
		case SupportClinical:
			return g.Scope == ScopeClinical
		}
	}
	return false // system jobs and anything unknown hold nothing until a rule names them
}

// record writes the refusal. A refusal stands whether or not it could be written, so a failure is
// logged and the answer is unchanged; the log names the permission and the kind and nothing else.
func (a *Authz) record(ctx context.Context, perm Permission, res Resource) {
	name := perm.String()
	if name == "" {
		name = "unknown"
	}
	kind, id := res.Kind, res.ID
	if !kind.Valid() {
		kind, id = "", ids.ID{}
	}
	if a.refusals == nil {
		return
	}
	if err := a.refusals.Refused(ctx, Refusal{Permission: name, Kind: kind, ID: id}); err != nil {
		a.log.ErrorContext(ctx, "identity: could not record a refusal", "permission", name, "kind", string(kind), "error", err)
	}
}
