package wiring

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// IdentityDeps is what Identity is built from.
type IdentityDeps struct {
	// Audit is required. Every refusal of Identity's Authz is written to it through RecordDenied, on
	// its own connection, so it survives the rollback of the refused request, and the facts of
	// patient sign-in are written to it in the transaction of the sign-in.
	Audit audit.Audit
	Clock clock.Clock
	Log   *slog.Logger

	// Pool and Hasher turn patient sign-in on, and are both needed for it: a Pool without a Hasher,
	// or the reverse, is a mistake and stops the build. With neither, Patients() refuses everything
	// (a process that only authorises staff, or a test of Authz). Pool logs in as a member of
	// app_role.
	Pool   db.Beginner
	Hasher *crypto.KeyedHasher
	Tuning identity.Tuning

	// What patient sign-in asks of the other modules. Each is nil until that module exists, and
	// nil means a stand-in that refuses: no code is sent without Messaging, no phone number is
	// sealed without the clinic keys, no clinic is open to patients without Tenancy. A stand-in
	// that said yes would be a hole; one that says no is only a missing feature.
	Messenger identity.Messenger
	Sealer    identity.Sealer
	Clinics   identity.Clinics
	Bookings  identity.Bookings

	// Staff sign-in is turned on by giving WebBase and OIDC (and needs the Pool and Hasher above):
	// one without the others is a mistake and stops the build, because a process that half-serves
	// staff sign-in would fail at the first request. The neighbours below are nil until their module
	// exists, and nil means a stand-in that refuses (no invitation is sent without Messaging, no
	// clinic can be worked in without Tenancy, no address is sealed without the platform key).
	WebBase      string
	OIDC         identity.OIDC
	Directory    identity.Directory
	StaffMailer  identity.StaffMailer
	StaffClinics identity.StaffClinics
	People       identity.PersonSealer
}

// Identity builds the identity module with its real adapters.
func Identity(d IdentityDeps) (*identity.Module, error) {
	if d.Audit == nil {
		return nil, errors.New("wiring: Identity needs an audit module")
	}
	deps := identity.Deps{Clock: d.Clock, Refusals: auditRefusals{audit: d.Audit}, Log: d.Log}
	switch {
	case d.Pool != nil && d.Hasher != nil:
		p := identity.PatientDeps{
			Pool: d.Pool, Hasher: d.Hasher, Tuning: d.Tuning,
			Messenger: d.Messenger, Sealer: d.Sealer, Clinics: d.Clinics, Bookings: d.Bookings,
			Facts: auditFacts{audit: d.Audit},
		}
		if p.Messenger == nil {
			p.Messenger = noMessaging{}
		}
		if p.Sealer == nil {
			p.Sealer = noClinicKeys{}
		}
		if p.Clinics == nil {
			p.Clinics = noClinics{}
		}
		if p.Bookings == nil {
			p.Bookings = noBookings{}
		}
		deps.Patients = &p
	case d.Pool != nil || d.Hasher != nil:
		return nil, errors.New("wiring: patient sign-in needs both a Pool and a Hasher, and only one was given")
	}
	if d.WebBase != "" || d.OIDC != nil {
		if d.Pool == nil || d.Hasher == nil || d.WebBase == "" || d.OIDC == nil {
			return nil, errors.New("wiring: staff sign-in needs a Pool, a Hasher, a WebBase and an OIDC together")
		}
		st := identity.StaffDeps{
			Pool: d.Pool, Hasher: d.Hasher, OIDC: d.OIDC, Directory: d.Directory, Mailer: d.StaffMailer,
			Clinics: d.StaffClinics, Sealer: d.Sealer, People: d.People, Facts: auditFacts{audit: d.Audit}, WebBase: d.WebBase,
		}
		if st.Directory == nil {
			st.Directory = noDirectory{}
		}
		if st.Mailer == nil {
			st.Mailer = noStaffMailer{}
		}
		if st.Clinics == nil {
			st.Clinics = noStaffClinics{}
		}
		if st.Sealer == nil {
			st.Sealer = noClinicKeys{}
		}
		if st.People == nil {
			st.People = noPeople{}
		}
		deps.Staff = &st
	}
	return identity.New(deps)
}

// auditRefusals satisfies identity.Refusals with the audit module: the one place the two meet.
type auditRefusals struct{ audit audit.Audit }

func (r auditRefusals) Refused(ctx context.Context, f identity.Refusal) error {
	e := audit.Entry{Action: audit.IdentityAuthzRefused, Reason: f.Permission}
	if f.Kind != "" && !f.ID.IsZero() {
		e.Subject = audit.Subject{Kind: string(f.Kind), ID: f.ID}
	}
	return r.audit.RecordDenied(ctx, e)
}

// factActions says which audit action each fact of patient sign-in is. A test keeps this list equal
// to identity.Facts(), so a fact added to one is added to the other.
var factActions = map[identity.Fact]audit.ActionKey{
	identity.FactOTPRequested:   audit.IdentityOTPRequested,
	identity.FactLoginSucceeded: audit.IdentityLoginSucceeded,
	identity.FactLoginFailed:    audit.IdentityLoginFailed,
	identity.FactSessionRevoked: audit.IdentitySessionRevoked,
	identity.FactRateLimitTrip:  audit.IdentityRateLimitTripped,

	identity.FactStaffLoginSucceeded: audit.IdentityStaffLoginSucceeded,
	identity.FactStaffLoginFailed:    audit.IdentityStaffLoginFailed,
	identity.FactStaffSessionRevoked: audit.IdentityStaffSessionRevoked,
	identity.FactStaffInvited:        audit.IdentityStaffInvited,
	identity.FactStaffJoined:         audit.IdentityStaffJoined,
	identity.FactStaffRolesChanged:   audit.IdentityStaffRolesChanged,
	identity.FactStaffRemoved:        audit.IdentityStaffRemoved,
}

// auditFacts satisfies identity.FactRecorder with the audit module.
type auditFacts struct{ audit audit.Audit }

func (a auditFacts) Record(ctx context.Context, tx db.DBTX, f identity.Fact, s identity.FactSubject, reason string) error {
	action, ok := factActions[f]
	if !ok {
		return fmt.Errorf("wiring: identity fact %q has no audit action", f)
	}
	e := audit.Entry{Action: action, Reason: reason}
	if s.Kind != "" && !s.ID.IsZero() {
		e.Subject = audit.Subject{Kind: s.Kind, ID: s.ID}
	}
	return a.audit.Record(ctx, tx, e)
}

// The stand-ins below are what Identity is given until the module behind each exists. Every one
// refuses, so the missing feature is a visible failure and never a quiet permission.

var errNotBuilt = errors.New("wiring: the module this needs is not built yet")

type noMessaging struct{}

func (noMessaging) SendCode(context.Context, identity.CodeMessage) error { return errNotBuilt }
func (noMessaging) LinkUsed(context.Context, ids.ID, ids.ID) error       { return errNotBuilt }

type noClinicKeys struct{}

func (noClinicKeys) Seal(context.Context, ids.ID, []byte) ([]byte, error) { return nil, errNotBuilt }
func (noClinicKeys) Open(context.Context, ids.ID, []byte) ([]byte, error) { return nil, errNotBuilt }

// noClinics treats every clinic as closed to patients.
type noClinics struct{}

func (noClinics) SignInPolicy(context.Context, ids.ID) (identity.ClinicPolicy, error) {
	return identity.ClinicPolicy{}, nil
}

type noBookings struct{}

func (noBookings) HasBooking(context.Context, ids.ID, identity.Phone) (bool, error) {
	return false, errNotBuilt
}

type noDirectory struct{}

func (noDirectory) EnsureOrganisation(context.Context, ids.ID, string, string) error {
	return errNotBuilt
}
func (noDirectory) SetEnabled(context.Context, string, bool) error { return errNotBuilt }

type noStaffMailer struct{}

func (noStaffMailer) SendInvitation(context.Context, identity.InvitationMessage) error {
	return errNotBuilt
}

// noStaffClinics treats every clinic as closed: nobody can work anywhere until Tenancy answers.
type noStaffClinics struct{}

func (noStaffClinics) StaffClinic(context.Context, ids.ID) (identity.StaffClinic, error) {
	return identity.StaffClinic{}, nil
}
func (noStaffClinics) BySlug(context.Context, string) (ids.ID, bool, error) {
	return ids.ID{}, false, nil
}

type noPeople struct{}

func (noPeople) Seal(context.Context, []byte) ([]byte, error) { return nil, errNotBuilt }
func (noPeople) Open(context.Context, []byte) ([]byte, error) { return nil, errNotBuilt }
