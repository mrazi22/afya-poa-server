package tenancy

// This file is the public contract of the tenancy module: the interfaces other modules and the
// processes may call and the types they take and return. Write it before the first use case that
// another module depends on.

import (
	"context"
	"io"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/blobs"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/infisical"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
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
	// Class is what a command does to a clinic, as far as its mode cares.
	Class = domain.Class
	// Banner is the notice a clinic's staff see above their pages, as a code.
	Banner = domain.Banner
	// SignoffKind says what a sign-off approves: a form, a text, a list, a template, a country.
	SignoffKind = domain.SignoffKind
	// ContentHash is the SHA-256 of one exact version of some content.
	ContentHash = domain.ContentHash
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

	ClassRead    = domain.ClassRead
	ClassSignIn  = domain.ClassSignIn
	ClassWork    = domain.ClassWork
	ClassStart   = domain.ClassStart
	ClassAdmin   = domain.ClassAdmin
	ClassBilling = domain.ClassBilling
	ClassExport  = domain.ClassExport

	BannerNone     = domain.BannerNone
	BannerPastDue  = domain.BannerPastDue
	BannerWindDown = domain.BannerWindDown
	BannerReadOnly = domain.BannerReadOnly
	BannerSealed   = domain.BannerSealed
	BannerDemo     = domain.BannerDemo

	SignoffBaseForm            = domain.SignoffBaseForm
	SignoffSwahiliText         = domain.SignoffSwahiliText
	SignoffConsentText         = domain.SignoffConsentText
	SignoffEmergencyNumbers    = domain.SignoffEmergencyNumbers
	SignoffReportTemplate      = domain.SignoffReportTemplate
	SignoffControlledList      = domain.SignoffControlledList
	SignoffMessageTemplates    = domain.SignoffMessageTemplates
	SignoffReviewReplyGuidance = domain.SignoffReviewReplyGuidance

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
	// ErrNotSignedOff: no sign-off exists for exactly that content, so it must not be released.
	ErrNotSignedOff = domain.ErrNotSignedOff
	// ErrUnknownSetting: the key is not a platform setting.
	ErrUnknownSetting = app.ErrUnknownSetting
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
	// Banner returns the notice the clinic's staff see above their pages: a restricted mode first, then a
	// late invoice, then the demo notice. An empty banner is none.
	Banner(ctx context.Context, clinic ClinicID) (Banner, error)
	// EntryLink returns the clinic's public address, such as https://afyapoa.co.ke/c/mercy-clinic.
	EntryLink(ctx context.Context, clinic ClinicID) (string, error)
	// CurrentKey returns the key new data for the clinic is sealed with.
	CurrentKey(ctx context.Context, clinic ClinicID) (Key, error)
	// Setting returns a platform setting: what the operator saved, or its default. Keys are real_data_allowed,
	// reviews_allowed, invoice_due_days and maintenance_banner; any other is ErrUnknownSetting.
	Setting(ctx context.Context, key string) (string, error)
	// OpenCountries lists the countries open for patients, as upper-case codes (design TC15). A clinic's
	// allowed countries must be a subset of it.
	OpenCountries(ctx context.Context) ([]string, error)
	// RequireSignoff returns nil only when a person approved exactly this content (the same kind and
	// SHA-256). A module publishes content only when it returns nil; ErrNotSignedOff means it did not, and
	// any other error means the register could not be read, which also stops the release.
	RequireSignoff(ctx context.Context, kind SignoffKind, hash []byte) error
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
	// ReissueOwnerInvitation makes a fresh link for the clinic's first owner (a zero invitation when they
	// have joined). The link is returned once and cannot be read back.
	ReissueOwnerInvitation(ctx context.Context, clinic ClinicID) (OwnerInvitation, error)
	// OwnerState says whether the clinic's first owner has joined, is awaited or ran out of time.
	OwnerState(ctx context.Context, clinic ClinicID) (OwnerState, error)
}

// Vault is the secrets store that holds the clinic keys; the Infisical adapter implements it. The key
// never leaves it except to the process that seals and opens data, and is never logged.
type Vault = ports.Vault

// IdentityProvisioner is what Tenancy asks of Identity when creating a clinic: its organisation in the
// sign-in service and the owner's invitation. It must be safe to call twice for one clinic.
type IdentityProvisioner = ports.Identity

// What the console's sign-in asks of the world outside Tenancy.
type (
	// OIDC is Keycloak's platform realm as the console's sign-in provider.
	OIDC = ports.OIDC
	// AuthRequest is what the redirect to Keycloak carries.
	AuthRequest = ports.AuthRequest
	// OIDCClaims are what Keycloak vouched for in a verified ID token.
	OIDCClaims = domain.Claims
	// Facts writes the console's entries on the platform's own chain of the audit trail.
	Facts = ports.Facts
	// Fact is one of the console's actions to record; wiring maps each to a catalogue action.
	Fact = ports.Fact
	// Subject is what a fact was done to.
	Subject = ports.Subject
	// Hasher makes keyed hashes; the platform's *crypto.KeyedHasher is one.
	Hasher = app.Hasher
)

// The facts the console records.
const (
	FactConsoleLogin          = ports.FactConsoleLogin
	FactClinicCreateRequested = ports.FactClinicCreateRequested
	FactClinicSetupRun        = ports.FactClinicSetupRun
	FactClinicOwnerLinkIssued = ports.FactClinicOwnerLinkIssued

	FactClinicManualCheckRecorded = ports.FactClinicManualCheckRecorded
	FactClinicWentLive            = ports.FactClinicWentLive
	FactClinicSuspended           = ports.FactClinicSuspended
	FactClinicReinstated          = ports.FactClinicReinstated
	FactRealDataOpened            = ports.FactRealDataOpened
	FactRealDataClosed            = ports.FactRealDataClosed

	FactPlanChanged            = ports.FactPlanChanged
	FactBillingDaySet          = ports.FactBillingDaySet
	FactSubscriptionChanged    = ports.FactSubscriptionChanged
	FactInvoiceEdited          = ports.FactInvoiceEdited
	FactInvoiceVoided          = ports.FactInvoiceVoided
	FactInvoiceIssued          = ports.FactInvoiceIssued
	FactInvoicePaymentRecorded = ports.FactInvoicePaymentRecorded
	FactInvoiceCreditNoted     = ports.FactInvoiceCreditNoted

	FactSignoffRecorded = ports.FactSignoffRecorded
	FactContentReleased = ports.FactContentReleased
	FactCountryEnabled  = ports.FactCountryEnabled
	FactCountryDisabled = ports.FactCountryDisabled
	FactSettingChanged  = ports.FactSettingChanged

	FactClinicArchived = ports.FactClinicArchived
	FactClinicReopened = ports.FactClinicReopened
	FactExportPrepared = ports.FactExportPrepared
	FactErasureStarted = ports.FactErasureStarted
	FactClinicErased   = ports.FactClinicErased
	FactKeyDestroyed   = ports.FactKeyDestroyed
	FactDemoReset      = ports.FactDemoReset
)

// Readiness is what a module tells Tenancy about a clinic's setup (design 3.3): the checks it needs
// passing before the clinic opens. It only reads. An error is shown as UNKNOWN and blocks.
type Readiness = ports.Readiness

// ReadinessSource is one module's Readiness with the module's name, which Tenancy shows with each check.
type ReadinessSource = ports.ReadinessSource

// Check is one thing a module needs before a clinic opens; CheckStatus is its answer.
type (
	Check       = domain.Check
	CheckStatus = domain.CheckStatus
)

// The answers a check can give.
const (
	CheckPass    = domain.CheckPass
	CheckFail    = domain.CheckFail
	CheckUnknown = domain.CheckUnknown
)

// Operators is who may use the console: the people allowed to operate the platform, listed by their
// Keycloak subject. Keycloak says who a person is; this list says whether they may.
type Operators interface {
	// Add lists a person as an operator. ErrOperatorExists if their account is already listed.
	Add(ctx context.Context, subject, displayName string) (ids.ID, error)
	// Enable lets a disabled operator in again.
	Enable(ctx context.Context, subject string) error
	// Disable stops an operator at once: their sessions end with it. ErrNotFound if none is listed.
	Disable(ctx context.Context, subject string) error
}

// BillingJobs is the billing-day batch and the late-payment clock. Both are idempotent: a run that is
// cut short or repeated changes nothing twice. A clinic that fails is logged and the others go on.
type BillingJobs interface {
	RunJobs(ctx context.Context) (JobReport, error)
}

// AlertJobs is the alerts' watch: it evaluates the rules over the console's counts and says in the log what
// changed. It is read-only and safe to run as often as wanted.
type AlertJobs interface {
	RunAlerts(ctx context.Context) (AlertRun, error)
}

// ConsoleJobs is everything the console process runs on a timer.
type ConsoleJobs interface {
	BillingJobs
	AlertJobs
}

// AlertRun is what one pass of the watch did.
type AlertRun = app.AlertRun

// JobReport is what one run of the billing jobs did.
type JobReport = app.JobReport

// InfisicalConfig says where the clinic keys are kept and how to log in to the secrets store.
type InfisicalConfig = infisical.Config

// NewInfisicalVault returns the clinic keys' secrets store: Infisical, through its API with Universal
// Auth. It checks the configuration and does not contact Infisical.
func NewInfisicalVault(cfg InfisicalConfig) (Vault, error) {
	v, err := infisical.New(cfg)
	if err != nil {
		return nil, err
	}
	return v, nil
}

// ErrOperatorExists: that Keycloak account is already an operator.
var ErrOperatorExists = postgres.ErrOperatorExists

// ProvisionRequest is what Identity is given to set a clinic up.
type ProvisionRequest = ports.ProvisionRequest

// The owner's invitation as Identity returns it, a fresh-link request, and where the owner stands.
type (
	OwnerInvitation = ports.OwnerInvitation
	ReissueRequest  = ports.ReissueRequest
	OwnerState      = ports.OwnerState
	OwnerStatus     = ports.OwnerStatus
)

// The owner's statuses.
const (
	OwnerNone    = ports.OwnerNone
	OwnerWaiting = ports.OwnerWaiting
	OwnerExpired = ports.OwnerExpired
	OwnerJoined  = ports.OwnerJoined
)

// ErrNoOwnerInvitation is a reissue for a clinic whose setup never wrote an owner invitation.
var ErrNoOwnerInvitation = ports.ErrNoOwnerInvitation

// HashOf returns the hash of content: what an owning module computes to ask RequireSignoff and what a
// sign-off is recorded against.
func HashOf(content []byte) ContentHash { return domain.HashOf(content) }

// EventContentReleased, EventSignoffRecorded, EventCountryEnabled and the others are the platform's
// events: they have no clinic. The owning module of each kind of content publishes on content.released.
const (
	EventContentReleased = domain.EventContentReleased
	EventSignoffRecorded = domain.EventSignoffRecorded
	EventCountryEnabled  = domain.EventCountryEnabled
	EventCountryDisabled = domain.EventCountryDisabled
	EventSettingChanged  = domain.EventSettingChanged
)

// ContentReleased is the payload of content.released.
type ContentReleased = domain.ContentReleasedEvent

// The way out (Tenancy S7). Every module that holds a clinic's data registers one Participant: how it writes
// its part of the export bundle and how it erases its data. The names are the modules' own ("intake",
// "records"); ExitDeps.Required lists every module that must be registered before a bundle or an erasure runs.
type (
	// Participant is one module in the exit.
	Participant = ports.Participant
	// ClinicExporter is what a module implements to write its part of an export bundle.
	ClinicExporter = ports.ClinicExporter
	// ClinicEraser is what a module implements to erase its data.
	ClinicEraser = ports.ClinicEraser
	// BundleWriter is what a module writes its export through.
	BundleWriter = ports.BundleWriter
	// ErasureProof is what a module is given with the order to erase.
	ErasureProof = ports.ErasureProof
	// ErasureKind says whether an erasure is a clinic's deletion or a demo reset.
	ErasureKind = ports.ErasureKind
	// BundleStore is the object store of export bundles.
	BundleStore = ports.BundleStore
)

// The kinds of erasure.
const (
	EraseClinic = ports.EraseClinic
	EraseDemo   = ports.EraseDemo
)

// NewDirBundleStore returns an object store for export bundles on a directory (made if missing). Objects are
// sealed with the clinic's key before they arrive, so the directory holds nothing readable. It is for one
// server; an S3-compatible store can replace it behind BundleStore.
func NewDirBundleStore(dir string) (BundleStore, error) {
	d, err := blobs.NewDir(dir)
	if err != nil {
		return nil, err
	}
	return d, nil
}

// ExportBundle is an export bundle with each module's progress; Erasure is the state of a clinic's erasure.
type (
	ExportBundle = domain.ExportBundle
	Erasure      = domain.Erasure
)

// ExitOwner is the owner's side of the way out (design D6, steps 1 to 6): closing the clinic, building and
// confirming the export, and downloading it. The caller (the API's owner routes, in a later step) has checked who
// the owner is and that their second factor is fresh, and passes the entry it writes in the clinic's own chain as
// record, which runs in the transaction of the change. It answers ErrNotConfigured in a process that did not build
// the console's side, and every call is checked against the clinic's state: only a REAL clinic can leave.
type ExitOwner interface {
	// RequestClosure suspends the clinic with reason CLOSURE (WIND_DOWN: consults already paid finish).
	RequestClosure(ctx context.Context, clinic ClinicID, owner ids.ID, record Record) error
	// StartExport builds the export bundle, or carries on the one being built. When a module could not write its
	// part it returns the bundle (still BUILDING) and domain.ErrExportIncomplete's error; call it again to retry.
	StartExport(ctx context.Context, clinic ClinicID, owner ids.ID, record Record) (ExportBundle, error)
	// Bundle returns one of the clinic's bundles with its progress.
	Bundle(ctx context.Context, clinic ClinicID, bundle ids.ID) (ExportBundle, error)
	// ConfirmExport records that the owner has their records: they type the clinic's name. The clinic is archived
	// if it was only suspended and the 14 days of cooling-off begin.
	ConfirmExport(ctx context.Context, clinic ClinicID, bundle ids.ID, typedName string, owner ids.ID, record Record) (Erasure, error)
	// WriteBundle writes the bundle as a zip after checking every part and the manifest against their checksums.
	WriteBundle(ctx context.Context, clinic ClinicID, bundle ids.ID, w io.Writer) error
}

// What the owner's routes ask of Identity and of the audit trail, and what Identity's answers become here. Wiring
// builds an OwnerAuthz from Identity's Can and OwnerFacts from the audit module.
type (
	OwnerAuthz  = ports.OwnerAuthz
	OwnerFacts  = ports.OwnerFacts
	OwnerCaller = ports.OwnerCaller
	OwnerAction = ports.OwnerAction
	OwnerFact   = ports.OwnerFact
)

// The owner's two kinds of action, and their entries in the clinic's audit chain.
const (
	OwnerLook   = ports.OwnerLook
	OwnerManage = ports.OwnerManage

	OwnerClosureRequested = ports.OwnerClosureRequested
	OwnerExportCreated    = ports.OwnerExportCreated
	OwnerExportConfirmed  = ports.OwnerExportConfirmed
)

// What an OwnerAuthz answers when the request is not allowed.
var (
	ErrNotSignedIn = ports.ErrUnauthenticated
	ErrNotOwner    = ports.ErrForbidden
	ErrNeedsStepUp = ports.ErrStepUp
)

// Record is what the caller writes in the same transaction as a change, usually an audit entry.
type Record = func(ctx context.Context, tx db.DBTX) error

// The ways the exit refuses, as the caller maps them.
var (
	ErrExportIncomplete   = domain.ErrExportIncomplete
	ErrBundleNotReady     = domain.ErrBundleNotReady
	ErrTampered           = domain.ErrTampered
	ErrNameMismatch       = domain.ErrNameMismatch
	ErrParticipantMissing = domain.ErrParticipantMissing
	ErrNoBundleStore      = domain.ErrNoBundleStore
	ErrEraseIncomplete    = app.ErrEraseIncomplete
	ErrRealClinic         = domain.ErrRealClinic
	ErrNotReadyToErase    = domain.ErrNotReadyToErase
)
