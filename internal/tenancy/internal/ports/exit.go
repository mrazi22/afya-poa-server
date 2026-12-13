package ports

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// Errors of the exit.
var (
	// ErrNoBundle: there is no such export bundle for this clinic.
	ErrNoBundle = errors.New("tenancy: no such export bundle")
	// ErrObjectNotFound: the store has no such object.
	ErrObjectNotFound = errors.New("tenancy: no such object in the store")
)

// A BundleWriter is what a module writes its export through. A part is written whole and under a name; writing
// the same name again replaces it, so a module that is asked again after a failure writes the same parts and
// leaves no duplicates. A part may not be larger than domain.MaxPartBytes: a module with more writes more parts.
type BundleWriter interface {
	WritePart(ctx context.Context, name string, r io.Reader) error
}

// ClinicExporter is what every module that holds a clinic's data implements. It writes everything the clinic
// has in the module, in a form the clinic can read, and is safe to call again.
type ClinicExporter interface {
	ExportClinic(ctx context.Context, clinic ids.ID, w BundleWriter) error
}

// An ErasureKind says why a module is asked to erase.
type ErasureKind string

// The two reasons. An erasure removes everything of the clinic; a demo reset removes the synthetic data and
// keeps the clinic's own settings, so the demo can be used again.
const (
	EraseClinic ErasureKind = "ERASE"
	EraseDemo   ErasureKind = "DEMO_RESET"
)

// An ErasureProof is what a module is given with the order to erase: the safeguards that were passed. A module
// treats an order without a proof of its kind as a bug and refuses it.
type ErasureProof struct {
	Kind         ErasureKind
	Clinic       ids.ID
	Bundle       ids.ID // the export the owner confirmed (ERASE only)
	ConfirmedAt  time.Time
	CoolingUntil time.Time
	By           string // the operator who typed the name
}

// ClinicEraser is what every module that holds a clinic's data implements. EraseClinic removes the clinic's data
// from the module, and is safe to call again: a second call finds nothing and changes nothing.
type ClinicEraser interface {
	EraseClinic(ctx context.Context, clinic ids.ID, p ErasureProof) error
}

// A Participant is one module in the exit: the name it goes by in the bundle and in the erasure's steps, and
// what it does to export and to erase.
type Participant struct {
	Name     string
	Exporter ClinicExporter
	Eraser   ClinicEraser
}

// BundleStore is the object store the export bundle's parts are kept in. Everything put there is sealed
// with the clinic's key before it arrives.
type BundleStore interface {
	// Put stores the object under the key, replacing one that is there.
	Put(ctx context.Context, key string, r io.Reader) error
	// Get returns the object, or ErrObjectNotFound.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// DeletePrefix removes every object whose key starts with the prefix. Nothing there is not an error.
	DeletePrefix(ctx context.Context, prefix string) error
}

// ExitStore is the console's side of the clinic's way out. Each method that changes anything is one transaction
// that locks the clinic's row, and calls record in it last, so an entry that cannot be written changes nothing.
// A clinic in a state that does not allow the change is ErrCannotChange; no such clinic is ErrNoClinic.
type ExitStore interface {
	// RequestClosure makes an ACTIVE or PAST_DUE REAL clinic SUSPENDED with reason CLOSURE.
	RequestClosure(ctx context.Context, clinic ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error)
	// Archive seals a suspended REAL clinic and makes sure its erasure exists (AWAITING_CONFIRMATION if new).
	// With auto set it also requires, under the lock, that the clock's archive is due.
	Archive(ctx context.Context, clinic ids.ID, actor, note string, auto bool, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error)
	// Reopen makes an archived REAL clinic ACTIVE and removes its erasure. domain.ErrErasureStarted if it has begun.
	Reopen(ctx context.Context, clinic ids.ID, actor, note string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Transition, error)
	// DueForArchive lists the clinics the clock would archive at now.
	DueForArchive(ctx context.Context, now time.Time) ([]ids.ID, error)

	// BeginBundle starts a bundle for a clinic with an exportable status, or returns the one already being
	// built (and calls record only for a new one).
	BeginBundle(ctx context.Context, id, clinic ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.ExportBundle, error)
	// Bundle returns a bundle with its progress. false means there is none.
	Bundle(ctx context.Context, id ids.ID) (domain.ExportBundle, bool, error)
	// Bundles lists a clinic's bundles, newest first.
	Bundles(ctx context.Context, clinic ids.ID) ([]domain.ExportBundle, error)
	// FinishModule records a module's part as done with the files it wrote; FailModule records a failed attempt.
	FinishModule(ctx context.Context, bundle ids.ID, module string, files []domain.ExportFile, now time.Time) error
	FailModule(ctx context.Context, bundle ids.ID, module, what string, now time.Time) error
	// Ready makes a BUILDING bundle READY with its manifest and checksum, expiring after domain.BundleLifetime.
	Ready(ctx context.Context, bundle ids.ID, m domain.Manifest, now time.Time) (domain.ExportBundle, error)
	// ExpireBundles marks READY bundles nobody confirmed, past their time, EXPIRED, and returns them.
	ExpireBundles(ctx context.Context, now time.Time) ([]domain.ExportBundle, error)
	// Confirm records that the owner confirmed the bundle as the complete export. A suspended clinic becomes
	// ARCHIVED; the erasure enters its cooling-off. Confirming the same bundle again changes nothing.
	// ErrNoBundle for a bundle that is not the clinic's; ErrCannotChange for one not READY or a clinic still working;
	// domain.ErrErasureStarted once the erasure has begun.
	Confirm(ctx context.Context, clinic, bundle ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error)

	// Erasure returns a clinic's erasure. false means there is none.
	Erasure(ctx context.Context, clinic ids.ID) (domain.Erasure, bool, error)
	// BeginErasure moves an erasure whose cooling-off has ended to ERASING and keeps who began it. An erasure
	// that is already ERASING is returned as it is (that is the resume) and record is not called.
	// domain.ErrNotReadyToErase otherwise.
	BeginErasure(ctx context.Context, clinic ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) (domain.Erasure, error)
	// FinishStep records a step as done; a step already done changes nothing.
	FinishStep(ctx context.Context, clinic ids.ID, step string) error
	// FinishErasure is the last transaction: every version of the clinic's key is marked destroyed, the clinic
	// becomes a DELETED tombstone with its names and contact details blanked, the erasure is DONE and clinic.erased
	// is raised. Called again for a finished erasure it changes nothing.
	FinishErasure(ctx context.Context, clinic ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) error
	// Keys lists the versions of a clinic's key, newest first.
	Keys(ctx context.Context, clinic ids.ID) ([]KeyRecord, error)

	// MarkReset records that a DEMO clinic's data was erased: it raises clinic.demo_reset. domain.ErrRealClinic
	// for a REAL clinic; ErrCannotChange for a deleted one.
	MarkReset(ctx context.Context, clinic ids.ID, actor string, now time.Time,
		record func(ctx context.Context, tx db.DBTX) error) error
}
