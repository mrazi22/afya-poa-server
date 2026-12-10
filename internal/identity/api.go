package identity

// This file is the public contract of the identity module: the interface other modules may call
// and the types it takes and returns. Modules do not import this package (they meet in
// internal/wiring); each defines the small port it needs and wiring satisfies it with these.

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
)

// A Permission is one named thing a person may do. The values are the variables declared in
// permissions.go; there is no way to make one from a string, so a permission that is not in the
// catalogue does not compile. LookupPermission turns a name from a module's port into one.
type Permission = authz.Permission

// A Resource is what a permission is asked about: what it is, which clinic owns it, and the facts
// the relationship rules need (the patient it concerns, the assigned doctor, the role being
// granted). The module fills it in from its own data.
type Resource = authz.Resource

// A ResourceKind says what sort of thing a Resource is.
type ResourceKind = authz.ResourceKind

// The kinds of resource.
const (
	KindClinic   = authz.KindClinic
	KindPatient  = authz.KindPatient
	KindConsult  = authz.KindConsult
	KindThread   = authz.KindThread
	KindPayment  = authz.KindPayment
	KindUser     = authz.KindUser
	KindPlatform = authz.KindPlatform
)

// ResourceKinds lists every kind. The audit catalogue accepts the same kinds as the subject of a
// refusal; a test in internal/wiring keeps the two lists equal.
func ResourceKinds() []ResourceKind { return append([]ResourceKind(nil), authz.ResourceKinds...) }

// A Role is what a staff member is at one clinic.
type Role = domain.Role

// The staff roles. A person may hold several at one clinic.
const (
	RoleOwner     = domain.Owner
	RoleAdmin     = domain.Admin
	RoleDoctor    = domain.Doctor
	RoleNurse     = domain.Nurse
	RoleReception = domain.Reception
)

// An Actor is who is acting and the facts about them that Can needs. Identity's middleware builds
// one per request from the database and puts it in the context with WithActor.
type Actor = authz.Actor

// A SupportGrant is the open grant a support actor works under.
type SupportGrant = authz.SupportGrant

// A GrantScope is how far a support grant reaches.
type GrantScope = authz.GrantScope

// The scopes of a support grant.
const (
	ScopeMetadata = authz.ScopeMetadata
	ScopeClinical = authz.ScopeClinical
)

// StepUpWindow is how recent a multi-factor sign-in must be for a sensitive action (ID6).
const StepUpWindow = authz.StepUpWindow

// Authz is how every other module asks whether an action is allowed.
type Authz interface {
	// Can decides whether the actor in ctx may do perm to res. It returns nil to allow,
	// ErrForbidden to refuse (and has recorded the refusal) or ErrStepUp when the actor may do it
	// but must sign in with a second factor again. It denies by default: an unknown permission, a
	// resource of another clinic, an actor that is not well formed and a missing actor are all
	// refused. Allowing is not recorded here; the module's own audit Record call does that in the
	// action's transaction.
	Can(ctx context.Context, perm Permission, res Resource) error
}

var _ Authz = (*authz.Authz)(nil)

// The answers Can gives besides nil. Match them with errors.Is.
var (
	ErrForbidden       = authz.ErrForbidden
	ErrStepUp          = authz.ErrStepUp
	ErrUnauthenticated = authz.ErrUnauthenticated
)

// A Refusal is what is recorded when Can says no. Refusals records them; internal/wiring
// implements it with the audit module.
type Refusal = authz.Refusal

// Refusals records refusals on their own connection, so they survive the rollback of the request.
type Refusals = authz.Refusals

// WithActor returns a context that carries the actor and the principal derived from it, which is
// what the audit trail records. Identity's middleware calls it once the sign-in or the session is
// verified; tests call it to act as someone.
func WithActor(ctx context.Context, a Actor) context.Context { return authz.With(ctx, a) }

// ActorFrom returns the actor in ctx, and false when there is none.
func ActorFrom(ctx context.Context) (Actor, bool) { return authz.From(ctx) }

// LookupPermission returns the permission with the given name, and false when there is none. A
// module that names permissions as strings in its own port gets them through this; an unknown name
// must be treated as a refusal.
func LookupPermission(name string) (Permission, bool) { return catalogue.ByName(name) }

// Permissions lists every permission in the catalogue, in the order they are declared.
func Permissions() []Permission { return catalogue.All() }
