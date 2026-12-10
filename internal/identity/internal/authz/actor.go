package authz

import (
	"context"
	"errors"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// StepUpWindow is how recent a multi-factor sign-in must be for a sensitive action (decision ID6).
const StepUpWindow = 15 * time.Minute

// maxFutureMFA is how far in the future a sign-in time may be before it is not believed. A little
// slack covers rounding; more means the clock went backwards, and a clock jump must never make an
// old sign-in look fresh.
const maxFutureMFA = time.Minute

// GrantScope is how far a support grant reaches (decision ID14).
type GrantScope string

// The scopes of a support grant.
const (
	ScopeMetadata GrantScope = "METADATA"
	ScopeClinical GrantScope = "CLINICAL"
)

// A SupportGrant is the open, unrevoked grant a support actor works under. The middleware loads it
// from the grant's row on every request, so a revoked grant is simply not there.
type SupportGrant struct {
	ID        ids.ID
	Scope     GrantScope
	ExpiresAt time.Time
}

// Actor is who is acting, with everything Can needs to decide: the principal's identity plus the
// facts that come from the membership, the doctor's registration, the patient's session and the
// sign-in. Identity's middleware builds it once per request from the database (roles come from the
// membership table on each request, so a change applies at once) and puts it in the context with
// With. Nothing a client sends goes in it.
type Actor struct {
	Kind principal.Kind
	// ID is the staff user, the platform operator or the support operator. For a patient it is the
	// patient once the session is bound, and the session's own id before that.
	ID ids.ID
	// Clinic is the clinic the actor works in. It is the zero id for the platform operator only.
	Clinic    ids.ID
	SessionID ids.ID

	// Roles are the staff roles held at Clinic, from the membership table.
	Roles []domain.Role
	// ClinicalAccess is the nurse role's switch (ID10); ClinicWideClinical is the doctor role's (RR9).
	ClinicalAccess     bool
	ClinicWideClinical bool
	// DoctorActive is true while the doctor's registration is VERIFIED, the licence is in date and
	// they are an active member of the clinic.
	DoctorActive bool

	// Bound is true for a patient session that has been bound to a patient (the date of birth matched).
	Bound bool

	// MFAAt is when the actor last signed in with a second factor; the zero time means never.
	MFAAt time.Time

	// Grant is the support grant, for Kind Support and for nobody else.
	Grant *SupportGrant
}

// Errors for an actor that cannot be what it says.
var errBadActor = errors.New("authz: the actor is incomplete or contradicts itself")

// check reports whether the actor is well formed. A malformed actor is refused everything.
func (a Actor) check() error {
	if !a.Kind.Valid() {
		return errBadActor
	}
	if a.Kind != principal.System && a.ID.IsZero() {
		return errBadActor
	}
	if (a.Kind == principal.Platform || a.Kind == principal.System) != a.Clinic.IsZero() {
		return errBadActor // only the platform operator and system jobs have no clinic
	}
	if (a.Kind == principal.Support) != (a.Grant != nil) {
		return errBadActor
	}
	if a.Kind == principal.Support && (a.Grant.ID.IsZero() || (a.Grant.Scope != ScopeMetadata && a.Grant.Scope != ScopeClinical)) {
		return errBadActor
	}
	if a.Kind == principal.Staff {
		if len(a.Roles) == 0 {
			return errBadActor
		}
		for _, r := range a.Roles {
			if !r.Valid() {
				return errBadActor
			}
		}
	} else if len(a.Roles) > 0 {
		return errBadActor
	}
	return nil
}

// Principal is the actor as the audit trail and the rest of the system see it. It is derived, never
// set separately, so what is authorised and what is recorded cannot disagree. A person with several
// roles is named by the highest.
func (a Actor) Principal() principal.Principal {
	p := principal.Principal{Kind: a.Kind, ID: a.ID, Clinic: a.Clinic, SessionID: a.SessionID}
	if a.Kind == principal.Staff {
		if r, ok := domain.Highest(a.Roles); ok {
			p.Role = string(r)
		}
	}
	if a.Grant != nil {
		p.GrantID = a.Grant.ID
	}
	return p
}

// fresh reports whether the actor signed in with a second factor recently enough.
func (a Actor) fresh(now time.Time) bool {
	if a.MFAAt.IsZero() || a.MFAAt.After(now.Add(maxFutureMFA)) {
		return false
	}
	return now.Sub(a.MFAAt) <= StepUpWindow
}

type actorKey struct{}

// With returns a context that carries the actor and the principal derived from it. It copies the
// actor, so changing the caller's slices later does not change who is authorised.
func With(ctx context.Context, a Actor) context.Context {
	a.Roles = append([]domain.Role(nil), a.Roles...)
	if a.Grant != nil {
		g := *a.Grant
		a.Grant = &g
	}
	return context.WithValue(principal.With(ctx, a.Principal()), actorKey{}, a)
}

// From returns the actor in ctx, and false when there is none.
func From(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorKey{}).(Actor)
	return a, ok
}
