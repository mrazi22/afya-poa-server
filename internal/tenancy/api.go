package tenancy

// This file is the public contract of the tenancy module: the interfaces other modules and the
// processes may call and the types they take and return. Write it before the first use case that
// another module depends on.

import (
	"context"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// The words of the design, as other modules use them.
type (
	// ClinicID names a clinic.
	ClinicID = ids.ID
	// Status is where a clinic is in its life: PENDING_SETUP, ACTIVE, PAST_DUE, SUSPENDED, ARCHIVED or DELETED.
	Status = domain.Status
	// Kind is REAL or DEMO.
	Kind = domain.Kind
	// Mode is what commands the platform allows for a clinic now.
	Mode = domain.Mode
	// Access is what a clinic's patients may do now.
	Access = domain.Access
	// Entry is what the public entry page of a clinic says.
	Entry = domain.Entry
	// Resolved is what a request needs to know about the clinic whose address it was sent to.
	Resolved = app.Resolved
	// Profile is the facts about a clinic that every module may read.
	Profile = app.Profile
	// EntryPage is the content of the public page at a clinic's address.
	EntryPage = app.EntryPage
	// Key is one version of a clinic's key. It never prints its material.
	Key = app.Key
)

// The statuses, kinds, modes and entry states.
const (
	PendingSetup = domain.PendingSetup
	Active       = domain.Active
	PastDue      = domain.PastDue
	Suspended    = domain.Suspended
	Archived     = domain.Archived
	Deleted      = domain.Deleted

	Real = domain.Real
	Demo = domain.Demo

	ModeNormal   = domain.Normal
	ModeWindDown = domain.WindDown
	ModeReadOnly = domain.ReadOnly
	ModeSealed   = domain.Sealed

	EntryOpen         = domain.EntryOpen
	EntryNotOpenYet   = domain.EntryNotOpenYet
	EntryNotTakingNew = domain.EntryNotTakingNew
	EntryUnavailable  = domain.EntryUnavailable
)

// Errors. Match them with errors.Is.
var (
	// ErrNotFound: no such clinic, or it is deleted. Show one page for every reason.
	ErrNotFound = app.ErrNotFound
	// ErrNoKey: the clinic has no key that can be used.
	ErrNoKey = app.ErrNoKey
	// ErrNotAllowed: only the platform operator may do that.
	ErrNotAllowed = app.ErrNotAllowed
	// ErrWrongState: the clinic is not in a state where that can be done.
	ErrWrongState = app.ErrWrongState
	// ErrInvalid wraps the form's problems; errors.As to *ValidationError lists them.
	ErrInvalid = domain.ErrInvalid
	// ErrSlugTaken: the address belongs to another clinic, or did once.
	ErrSlugTaken = domain.ErrSlugTaken
	// ErrSlugReserved: the platform uses that word.
	ErrSlugReserved = domain.ErrSlugReserved
	// ErrIdempotencyMismatch: a clinic with that id exists with other details.
	ErrIdempotencyMismatch = ports.ErrIdempotencyMismatch
	// ErrKeyNotFound is what a Vault returns for a key it does not hold.
	ErrKeyNotFound = ports.ErrKeyNotFound
)

// ValidationError lists everything wrong with a new clinic's form.
type ValidationError = domain.ValidationError

// Tenancy is what every other module calls (design 3.3). Each call reads the registry as the API:
// no clinic's data is visible but the one asked about.
type Tenancy interface {
	// ResolveSlug finds the clinic whose address a request was sent to. A bad address, an unknown one
	// and a deleted clinic are all ErrNotFound, so the caller shows one page for them.
	ResolveSlug(ctx context.Context, slug string) (Resolved, error)
	// Entry says what the public page at an address shows. It has no error for a wrong address: an
	// address that is not a clinic a visitor may see is EntryUnavailable.
	Entry(ctx context.Context, slug string) (EntryPage, error)
	// Profile returns a clinic's profile.
	Profile(ctx context.Context, clinic ClinicID) (Profile, error)
	// Mode returns what commands the platform allows for the clinic now.
	Mode(ctx context.Context, clinic ClinicID) (Mode, error)
	// Access returns what the clinic's patients may do now: sign in, and start a consultation.
	Access(ctx context.Context, clinic ClinicID) (Access, error)
	// EntryLink returns the clinic's public address, such as https://afyapoa.co.ke/c/mercy-clinic.
	EntryLink(ctx context.Context, clinic ClinicID) (string, error)
	// CurrentKey returns the key new data for the clinic is sealed with.
	CurrentKey(ctx context.Context, clinic ClinicID) (Key, error)
	// KeyVersion returns one version of the clinic's key, to open data sealed with it.
	KeyVersion(ctx context.Context, clinic ClinicID, version int) (Key, error)
}

// NewClinic is what the operator gives when creating a clinic. The id is chosen by the caller so that
// creating twice makes one clinic.
type NewClinic = domain.NewClinic

// Provisioning is where a clinic's creation stands: each step, whether all are done, and the step that
// stopped the run, if one did.
type Provisioning = app.Provisioning

// StepFailure is the step that failed and what it said.
type StepFailure = app.StepFailure

// Step names one stage of creating a clinic, and StepState says where it stands.
type (
	Step      = domain.Step
	StepState = domain.StepState
)

// Platform is what the console calls: creating clinics and running their setup. Every call needs the
// platform operator in the context (internal/platform/principal) and refuses anyone else with
// ErrNotAllowed.
type Platform interface {
	// CreateClinic creates a clinic PENDING_SETUP and runs its setup steps. Calling it again with the same
	// id finds the clinic and carries on from the step that stopped. A step that fails is in the
	// result, not an error: the clinic stays PENDING_SETUP and the step can be run again.
	CreateClinic(ctx context.Context, in NewClinic) (Provisioning, error)
	// Provision runs a clinic's steps that are not done: the retry button.
	Provision(ctx context.Context, clinic ClinicID) (Provisioning, error)
	// ProvisioningStatus shows where a clinic's setup stands without running anything.
	ProvisioningStatus(ctx context.Context, clinic ClinicID) (Provisioning, error)
}

// Vault is the secrets store that holds the clinic keys; the Infisical adapter implements it. The key
// never leaves it except to the process that seals and opens data, and is never logged.
type Vault = ports.Vault

// IdentityProvisioner is what Tenancy asks of Identity when creating a clinic: its organisation in the
// sign-in service and the owner's invitation. It must be safe to call twice for one clinic.
type IdentityProvisioner = ports.Identity

// ProvisionRequest is what Identity is given to set a clinic up.
type ProvisionRequest = ports.ProvisionRequest
