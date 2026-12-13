package ports

import (
	"context"
	"errors"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// ClinicFinder reads one clinic's row. The console's store reads any clinic; the API's reads the clinic of the
// context, and neither shows the owner's address to a caller who may not have it.
type ClinicFinder interface {
	Find(ctx context.Context, clinic ids.ID) (domain.Clinic, bool, error)
}

// What the owner's side answers when the request is not allowed. Identity decides, and wiring turns its answers
// into these.
var (
	// ErrUnauthenticated: there is no signed-in person (the guard in front of the routes makes this rare).
	ErrUnauthenticated = errors.New("tenancy: nobody is signed in")
	// ErrForbidden: the signed-in person is not the clinic's owner.
	ErrForbidden = errors.New("tenancy: only the clinic's owner may do this")
	// ErrStepUp: the owner must sign in with a second factor again first.
	ErrStepUp = errors.New("tenancy: a recent second-factor sign-in is needed")
)

// An OwnerAction is what the owner is about to do: look, or change something.
type OwnerAction int

// The owner's two kinds of action. Managing needs a fresh second factor.
const (
	OwnerLook OwnerAction = iota + 1
	OwnerManage
)

// An OwnerCaller is the signed-in owner and the clinic they are working in.
type OwnerCaller struct {
	Clinic ids.ID
	User   ids.ID
}

// OwnerAuthz says whether the person in the context may do an action to their clinic as its owner. It returns
// ErrUnauthenticated, ErrForbidden or ErrStepUp when not. Wiring answers it with Identity's Can.
type OwnerAuthz interface {
	Authorize(ctx context.Context, a OwnerAction) (OwnerCaller, error)
}

// An OwnerFact is an owner's action that goes on the clinic's own chain of the audit trail (design: ADMIN entries,
// "the clinic owner's own actions").
type OwnerFact string

// The owner's facts.
const (
	OwnerClosureRequested OwnerFact = "closure.requested"
	OwnerExportCreated    OwnerFact = "export.created"
	OwnerExportConfirmed  OwnerFact = "export.confirmed"
)

// OwnerFacts writes an owner's fact into the clinic's chain, inside the transaction of the change. Wiring answers
// it with the audit module.
type OwnerFacts interface {
	Record(ctx context.Context, tx db.DBTX, f OwnerFact, clinic ids.ID) error
}
