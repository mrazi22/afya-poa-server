// Package ports holds the interfaces the tenancy use cases depend on: the two sides of the
// registry's store, the secrets store that holds the clinic keys, and Identity as Tenancy needs it.
//
// The interfaces say what the use cases need, not what a database offers.
package ports

import (
	"context"
	"errors"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// Errors the stores and the neighbours return. Use cases match them with errors.Is.
var (
	// ErrIdempotencyMismatch: a clinic with this id exists with other details, so this is not the
	// same request repeated.
	ErrIdempotencyMismatch = errors.New("tenancy: a clinic with this id exists with different details")
	// ErrKeyNotFound: the secrets store has no such key.
	ErrKeyNotFound = errors.New("tenancy: no such clinic key")
)

// Resolved is what the entry page and the tenant context need to know about a clinic found by its
// address: the public fields, and nothing a visitor may not see.
type Resolved struct {
	ID          ids.ID
	Kind        domain.Kind
	Status      domain.Status
	DisplayName string
	PublicPhone string
}

// A KeyRecord says which versions of a clinic's key exist and what each is for. The key itself is
// only in the secrets store.
type KeyRecord struct {
	Version int
	Status  string // ACTIVE, ROTATED or DESTROYED
}

// Reader is the API's side of the registry. Every method but Resolve belongs to one clinic: the
// adapter runs it as that clinic, so it can see that clinic's rows and no other's.
type Reader interface {
	// Resolve finds the clinic with exactly this address. It is the one way to find a clinic
	// before any clinic context exists. false means there is none.
	Resolve(ctx context.Context, slug domain.Slug) (Resolved, bool, error)
	// Clinic returns the clinic's own row, without the owner's address. false means there is none.
	Clinic(ctx context.Context, clinic ids.ID) (domain.Clinic, bool, error)
	// Keys lists the versions of the clinic's key, newest first.
	Keys(ctx context.Context, clinic ids.ID) ([]KeyRecord, error)
}

// Console is the console's side: it creates clinics and runs their creation saga. It runs as the
// console's database role, which sees every clinic's rows in the tenancy schema and nothing outside it.
type Console interface {
	// Create inserts the clinic, its first history row and a row for each saga step (the registry
	// step done, the others pending) in one transaction. If a clinic with this id and the same
	// address, kind and names exists it changes nothing and returns false; with different details it
	// returns ErrIdempotencyMismatch. An address that belongs to another clinic, or is reserved,
	// returns domain.ErrSlugTaken or domain.ErrSlugReserved.
	Create(ctx context.Context, c domain.Clinic, actor string) (created bool, err error)
	// Find returns any clinic's row, with the owner's address while it is still kept. false means there is none.
	Find(ctx context.Context, clinic ids.ID) (domain.Clinic, bool, error)
	// Steps returns the clinic's saga rows in the order of domain.Steps; a step with no row is absent.
	Steps(ctx context.Context, clinic ids.ID) ([]domain.StepState, error)
	// EnsureSteps adds a pending row for each step the clinic has none for, and changes nothing else.
	EnsureSteps(ctx context.Context, clinic ids.ID, steps []domain.Step) error
	// Finish marks a step done. Calling it for a step that is done changes nothing.
	Finish(ctx context.Context, clinic ids.ID, step domain.Step) error
	// FinishKey records version as the clinic's active key and marks the key step done, together.
	FinishKey(ctx context.Context, clinic ids.ID, version int) error
	// FinishIdentity clears the owner's address (it is needed only until the invitation is sent)
	// and marks the identity step done, together.
	FinishIdentity(ctx context.Context, clinic ids.ID) error
	// FinishAnnounce marks the announce step done and, only if it was not done before, adds the
	// event to the outbox in the same transaction, so the event is raised once however often this runs.
	FinishAnnounce(ctx context.Context, clinic ids.ID, ev domain.ClinicCreated) error
	// Fail marks a step failed, keeps what went wrong (cut to domain.MaxStepError) and counts the attempt.
	Fail(ctx context.Context, clinic ids.ID, step domain.Step, what string) error
}

// Vault is the secrets store that holds the clinic keys (Infisical). The key is never in the
// database, in a log or in an error.
type Vault interface {
	// Create makes a new random 256-bit key for this clinic and version, unless one already
	// exists, in which case it changes nothing and returns nil. It is safe to call twice, and
	// safe to call from two places at once: only one key is ever made for a clinic and version.
	Create(ctx context.Context, clinic ids.ID, version int) error
	// Get returns the key, or ErrKeyNotFound.
	Get(ctx context.Context, clinic ids.ID, version int) ([]byte, error)
}

// ProvisionRequest is what Identity needs to set a clinic up.
type ProvisionRequest struct {
	Clinic      ids.ID
	Slug        string
	DisplayName string
	OwnerEmail  string
}

// Identity is what Tenancy asks of Identity when creating a clinic: its organisation in the
// sign-in service, and the owner's invitation. Calling it twice for one clinic must not make two
// organisations or send two invitations.
type Identity interface {
	ProvisionClinic(ctx context.Context, r ProvisionRequest) error
}
