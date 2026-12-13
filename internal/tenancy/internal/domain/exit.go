package domain

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// How long things take on the way out (design TC8, TC9).
const (
	// ArchiveAfter is how long a clinic suspended for non-payment or closure waits before it is archived.
	ArchiveAfter = 90 * 24 * time.Hour
	// CoolingOff is how long after the owner confirms the export before the clinic may be erased.
	CoolingOff = 14 * 24 * time.Hour
	// BundleLifetime is how long a finished export bundle that nobody confirmed stays in the store.
	BundleLifetime = 30 * 24 * time.Hour
	// MaxPartBytes is the largest part a module may write in one piece. A module with more writes more parts.
	MaxPartBytes = 64 << 20
)

// The events of the way out. Closure raises clinic.suspended (reason CLOSURE) like any suspension.
const (
	EventArchived  = "clinic.archived"
	EventErased    = "clinic.erased"
	EventDemoReset = "clinic.demo_reset"
)

// ClinicErased is the payload of clinic.erased: ids only. Nothing of the clinic remains but its row.
type ClinicErased struct {
	ClinicID ids.ID `json:"clinic_id"`
	Slug     string `json:"slug"`
}

// DemoReset is the payload of clinic.demo_reset: a demo clinic's data was erased and it starts again.
type DemoReset struct {
	ClinicID ids.ID `json:"clinic_id"`
}

// The ways the exit refuses. Each leaves everything as it was.
var (
	// ErrNotReadyToErase: the clinic is not archived, its owner has not confirmed an export, or the cooling-off has not ended.
	ErrNotReadyToErase = errors.New("tenancy: the clinic is not ready to be erased")
	// ErrNameMismatch: the name typed is not the clinic's.
	ErrNameMismatch = errors.New("tenancy: the typed name is not the clinic's name")
	// ErrParticipantMissing: a module that holds clinic data has not said how it exports or erases it, so
	// nothing is erased: a key destroyed over data nobody erased leaves that data unreadable but present.
	ErrParticipantMissing = errors.New("tenancy: a module that holds the clinic's data is not registered for export and erasure")
	// ErrNoBundleStore: no object store is configured for export bundles.
	ErrNoBundleStore = errors.New("tenancy: no store for export bundles is configured")
	// ErrBundleNotReady: the bundle is still being built, failed, or expired.
	ErrBundleNotReady = errors.New("tenancy: the export bundle is not ready")
	// ErrExportIncomplete: a module could not write its part; the bundle stays BUILDING and the part is retried.
	ErrExportIncomplete = errors.New("tenancy: a module could not write its part of the export")
	// ErrTampered: a stored part or the manifest no longer matches its checksum.
	ErrTampered = errors.New("tenancy: the export bundle does not match its checksums")
	// ErrRealClinic: a demo reset was asked for a REAL clinic (invariant: a REAL clinic can never be reset).
	ErrRealClinic = errors.New("tenancy: a real clinic cannot be reset")
	// ErrErasureStarted: the erasure has begun, so the clinic can no longer be reopened.
	ErrErasureStarted = errors.New("tenancy: the clinic's erasure has begun")
	// ErrPartTooLarge: a module wrote more than MaxPartBytes in one part.
	ErrPartTooLarge = errors.New("tenancy: an export part is larger than one part may be")
)

// BundleStatus is where an export bundle is.
type BundleStatus string

// The statuses of a bundle.
const (
	BundleBuilding BundleStatus = "BUILDING"
	BundleReady    BundleStatus = "READY"
	BundleFailed   BundleStatus = "FAILED"
	BundleExpired  BundleStatus = "EXPIRED"
)

// ErasureStatus is where a clinic's erasure is.
type ErasureStatus string

// The statuses of an erasure.
const (
	ErasureAwaiting ErasureStatus = "AWAITING_CONFIRMATION"
	ErasureCooling  ErasureStatus = "COOLING_OFF"
	ErasureErasing  ErasureStatus = "ERASING"
	ErasureDone     ErasureStatus = "DONE"
)

// The steps of an erasure besides the modules', which are named after the modules. The key is last.
const (
	StepStorage = "storage"
	StepKeys    = "keys"
)

// An ExportFile is one part a module wrote: its name, size, the SHA-256 of its plain text (hex) and where
// the sealed object is in the store.
type ExportFile struct {
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	Object string `json:"object"`
}

// A ManifestModule is what one module put in the bundle.
type ManifestModule struct {
	Module string       `json:"module"`
	Files  []ExportFile `json:"files"`
}

// A Manifest lists everything in a bundle. Its checksum is kept apart from it, so a changed manifest is noticed.
type Manifest struct {
	Version int              `json:"version"`
	Clinic  ids.ID           `json:"clinic_id"`
	Bundle  ids.ID           `json:"bundle_id"`
	Built   time.Time        `json:"built_at"`
	Modules []ManifestModule `json:"modules"`
}

// ManifestVersion is the layout of the manifest.
const ManifestVersion = 1

// Text returns the manifest as the text its checksum is taken over. Modules are in name order, so the same
// content always gives the same text.
func (m Manifest) Text() []byte {
	c := m
	c.Modules = slices.Clone(m.Modules)
	slices.SortFunc(c.Modules, func(a, b ManifestModule) int { return strings.Compare(a.Module, b.Module) })
	for i := range c.Modules {
		c.Modules[i].Files = slices.Clone(c.Modules[i].Files)
		slices.SortFunc(c.Modules[i].Files, func(a, b ExportFile) int { return strings.Compare(a.Name, b.Name) })
	}
	out, _ := json.Marshal(c) // only strings, numbers and ids: it cannot fail
	return out
}

// Checksum is the SHA-256 of the manifest's text.
func (m Manifest) Checksum() []byte {
	sum := sha256.Sum256(m.Text())
	return sum[:]
}

// A ModuleProgress is how far one module got in building a bundle.
type ModuleProgress struct {
	Module    string
	Done      bool
	Files     []ExportFile
	Attempts  int
	LastError string
}

// An ExportBundle is a bundle as the registry holds it.
type ExportBundle struct {
	ID          ids.ID
	Clinic      ids.ID
	Status      BundleStatus
	Prefix      string
	Manifest    *Manifest
	Checksum    []byte
	RequestedBy string
	RequestedAt time.Time
	ReadyAt     time.Time
	ExpiresAt   time.Time
	ConfirmedBy string
	ConfirmedAt time.Time
	LastError   string
	Progress    []ModuleProgress
}

// Confirmed reports whether the owner confirmed this bundle as the complete export.
func (b ExportBundle) Confirmed() bool { return !b.ConfirmedAt.IsZero() }

// An Erasure is the state of a clinic's erasure.
type Erasure struct {
	Clinic       ids.ID
	Status       ErasureStatus
	CreatedAt    time.Time
	Bundle       ids.ID
	ConfirmedBy  string
	ConfirmedAt  time.Time
	CoolingUntil time.Time
	StartedBy    string
	StartedAt    time.Time
	StepsDone    []string
	FinishedAt   time.Time
}

// Done reports whether the step is already finished.
func (e Erasure) Done(step string) bool { return slices.Contains(e.StepsDone, step) }

// CanBegin reports whether the operator may begin (or resume) the erasure now: it is erasing already, or the
// owner confirmed an export and the cooling-off has ended.
func (e Erasure) CanBegin(now time.Time) bool {
	switch e.Status {
	case ErasureErasing:
		return true // resume
	case ErasureCooling:
		return !now.Before(e.CoolingUntil)
	}
	return false
}

// CanRequestClosure reports whether the owner may close a clinic in this state: a REAL clinic that is ACTIVE
// or PAST_DUE. Closing makes it SUSPENDED with reason CLOSURE (WIND_DOWN: consults already paid finish).
func CanRequestClosure(k Kind, s Status) bool {
	return k == Real && (s == Active || s == PastDue)
}

// CanArchive reports whether a clinic in this state may be archived (sealed): a REAL clinic that is suspended.
func CanArchive(k Kind, s Status) bool { return k == Real && s == Suspended }

// ArchiveDue reports whether the clock archives a clinic: REAL, suspended for non-payment or closure, and
// that for ArchiveAfter. A suspension for cause or incident is the operator's to end or archive.
func ArchiveDue(k Kind, s Status, r Reason, suspendedAt, now time.Time) bool {
	if !CanArchive(k, s) || (r != Nonpayment && r != Closure) || suspendedAt.IsZero() {
		return false
	}
	return !now.Before(suspendedAt.Add(ArchiveAfter))
}

// CanReopen reports whether the operator may reopen a clinic in this state: a REAL clinic that is ARCHIVED.
func CanReopen(k Kind, s Status) bool { return k == Real && s == Archived }

// CanExport reports whether a clinic in this state has data to export: from ACTIVE on, until deleted.
func CanExport(s Status) bool {
	switch s {
	case Active, PastDue, Suspended, Archived:
		return true
	}
	return false
}

// CanConfirmExport reports whether the owner may confirm an export of a clinic in this state: it has left
// (suspended or archived). Confirming an export of a clinic that is working changes nothing about it.
func CanConfirmExport(s Status) bool { return s == Suspended || s == Archived }

// NameMatches reports whether a typed name is the clinic's: the same words, any case, any spacing.
func NameMatches(typed, name string) bool {
	t, n := strings.Join(strings.Fields(typed), " "), strings.Join(strings.Fields(name), " ")
	return t != "" && strings.EqualFold(t, n)
}

var moduleName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,30}$`)

var partName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)

// ModuleName reports whether name is usable as a module's name in a bundle and in the erasure's steps.
func ModuleName(name string) bool { return moduleName.MatchString(name) }

// CleanPartName checks the name of a part a module writes: lower-case words and dots, with folders, no
// leading slash and no "..".
func CleanPartName(name string) error {
	if len(name) > 120 || !partName.MatchString(name) || strings.Contains(name, "..") {
		return fieldError("name", "a part's name is lower-case letters, digits, dots, dashes and slashes, at most 120 characters")
	}
	return nil
}

// BundlePrefix is where a bundle's objects are in the store.
func BundlePrefix(clinic, bundle ids.ID) string {
	return ClinicPrefix(clinic) + "exports/" + bundle.String() + "/"
}

// ClinicPrefix is everything of a clinic in the store.
func ClinicPrefix(clinic ids.ID) string { return "clinics/" + clinic.String() + "/" }

// ErasePlan is the steps of an erasure in order: each module, then the store, then the key.
func ErasePlan(modules []string) []string {
	plan := slices.Clone(modules)
	return append(plan, StepStorage, StepKeys)
}

// Blank is what a deleted clinic keeps in its name columns: nothing. The row stays as a tombstone (its id,
// address, kind, country and dates) so the address is never reused and the invoices still have a clinic.
const Blank = ""
