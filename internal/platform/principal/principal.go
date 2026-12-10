// Package principal carries who is acting and which request this is, as the sign-in and the
// request middleware established them. Modules read it from the context; they never take an actor,
// a clinic or a request id as an argument, so a caller cannot forge one (Audit AU2, AU4).
//
// Identity's middleware sets the principal once the sign-in is verified, and the HTTP layer sets the
// request. Until those exist, tests set them with With and WithRequest.
//
// Shared library. It imports no module and not internal/wiring.
package principal

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// Kind says what sort of actor this is.
type Kind string

// The kinds of actor. SUPPORT is the platform operator acting inside a clinic under a support grant.
const (
	Staff    Kind = "STAFF"
	Patient  Kind = "PATIENT"
	Platform Kind = "PLATFORM"
	Support  Kind = "SUPPORT"
	System   Kind = "SYSTEM" // a job or worker, not a person
)

// Valid reports whether k is one of the kinds above.
func (k Kind) Valid() bool {
	switch k {
	case Staff, Patient, Platform, Support, System:
		return true
	}
	return false
}

// Principal is the verified actor. Every field comes from the sign-in, never from the request body.
type Principal struct {
	Kind      Kind
	ID        ids.ID // the user or patient; the zero id only for System
	Role      string // the role in force, for example "doctor" or "admin"
	Clinic    ids.ID // the clinic the actor is working in
	GrantID   ids.ID // the support grant, when Kind is Support
	SessionID ids.ID
}

// Request identifies one request, for reconstructing everything it did across modules (AU15).
type Request struct {
	ID        ids.ID
	IP        string // only ever stored as a keyed hash
	UserAgent string // likewise
}

type principalKey struct{}
type requestKey struct{}

// With returns a context that carries p.
func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// From returns the principal in ctx, and false when there is none.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// WithRequest returns a context that carries r.
func WithRequest(ctx context.Context, r Request) context.Context {
	return context.WithValue(ctx, requestKey{}, r)
}

// RequestFrom returns the request in ctx, or the zero Request when there is none.
func RequestFrom(ctx context.Context) Request {
	r, _ := ctx.Value(requestKey{}).(Request)
	return r
}
