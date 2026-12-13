package identity_test

// The permission matrix (design test T1). The table below is written from the design's section 4.3
// and from the sensitive-actions list in section 3, independently of the catalogue in
// permissions.go: for every permission and every kind of actor it says whether the answer is
// "yes", and everything the table does not list must be refused. A permission added to the
// catalogue without a row here fails TestEveryPermissionHasARowInTheMatrix.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

var (
	clinic       = ids.New()
	otherClinic  = ids.New()
	patientID    = ids.New()
	otherPatient = ids.New()
	staffID      = ids.New() // the person acting, when the actor is staff
	otherStaff   = ids.New()
	now          = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
)

// A profile is a kind of actor, as the middleware would build it for one request.
type profile struct {
	name  string
	actor identity.Actor
}

func staff(roles ...identity.Role) identity.Actor {
	return identity.Actor{Kind: principal.Staff, ID: staffID, Clinic: clinic, SessionID: ids.New(), Roles: roles,
		MFAAt: now.Add(-time.Minute)}
}

func profiles() []profile {
	doctor := func(mut func(*identity.Actor)) identity.Actor {
		a := staff(identity.RoleDoctor)
		a.DoctorActive = true
		if mut != nil {
			mut(&a)
		}
		return a
	}
	nurse := func(access bool) identity.Actor {
		a := staff(identity.RoleNurse)
		a.ClinicalAccess = access
		return a
	}
	solo := staff(identity.RoleOwner, identity.RoleAdmin, identity.RoleDoctor)
	solo.DoctorActive, solo.ClinicWideClinical = true, true

	return []profile{
		{"patient-bound", identity.Actor{Kind: principal.Patient, ID: patientID, Clinic: clinic, SessionID: ids.New(), Bound: true}},
		{"patient-phone-verified-only", identity.Actor{Kind: principal.Patient, ID: ids.New(), Clinic: clinic, SessionID: ids.New()}},
		{"doctor", doctor(nil)},
		{"doctor-clinic-wide", doctor(func(a *identity.Actor) { a.ClinicWideClinical = true })},
		{"doctor-suspended", doctor(func(a *identity.Actor) { a.DoctorActive = false })},
		{"nurse", nurse(false)},
		{"nurse-clinical-access", nurse(true)},
		{"reception", staff(identity.RoleReception)},
		{"admin", staff(identity.RoleAdmin)},
		{"owner", staff(identity.RoleOwner)},
		{"solo-doctor-owner-admin", solo},
		{"platform-operator", identity.Actor{Kind: principal.Platform, ID: ids.New(), SessionID: ids.New(), MFAAt: now.Add(-time.Minute)}},
		{"support-metadata-grant", identity.Actor{Kind: principal.Support, ID: ids.New(), Clinic: clinic, SessionID: ids.New(),
			Grant: &identity.SupportGrant{ID: ids.New(), Scope: identity.ScopeMetadata, ExpiresAt: now.Add(time.Hour)}}},
		{"support-clinical-grant", identity.Actor{Kind: principal.Support, ID: ids.New(), Clinic: clinic, SessionID: ids.New(),
			Grant: &identity.SupportGrant{ID: ids.New(), Scope: identity.ScopeClinical, ExpiresAt: now.Add(time.Hour)}}},
		{"system-job", identity.Actor{Kind: principal.System, SessionID: ids.New()}},
	}
}

// ownResource is the resource a permission is asked about when the actor stands in the right
// relationship to it: the consult is assigned to them, the records are their own, the doctor in
// question is themself, the role being granted is one an admin may grant. The tests of the
// relationships below change one thing at a time.
func ownResource(perm identity.Permission, a identity.Actor) identity.Resource {
	r := identity.Resource{Clinic: clinic, ID: ids.New()}
	switch perm.String() {
	case "patient.own_records.use":
		r.Kind, r.Patient = identity.KindPatient, a.ID
	case "reports.earlier.read":
		r.Kind, r.Patient = identity.KindPatient, patientID
	case "consult.clinical.read", "consult.clinical.work", "consult.metadata.read", "consult.visit.mark_attended", "consult.reassign":
		r.Kind, r.Doctor = identity.KindConsult, a.ID
	case "thread.logistics.use":
		r.Kind, r.Doctor, r.Patient = identity.KindThread, a.ID, a.ID // assigned to the doctor, and the patient's own
	case "payment.decide":
		r.Kind = identity.KindPayment
	case "doctor.availability.edit":
		r.Kind, r.ID = identity.KindUser, a.ID
	case "staff.manage":
		r.Kind, r.ID, r.TargetRole = identity.KindUser, ids.New(), identity.RoleNurse
	case "platform.administer":
		r.Kind, r.Clinic = identity.KindPlatform, ids.ID{}
	default:
		r.Kind, r.ID = identity.KindClinic, ids.ID{}
	}
	return r
}

type refusalLog struct {
	mu   sync.Mutex
	list []identity.Refusal
	err  error
}

func (l *refusalLog) Refused(_ context.Context, r identity.Refusal) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = append(l.list, r)
	return l.err
}

func (l *refusalLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.list)
}

func newAuthz(t *testing.T) (identity.Authz, *refusalLog, *clock.Fake) {
	t.Helper()
	log := &refusalLog{}
	clk := clock.NewFake(now)
	m, err := identity.New(identity.Deps{Clock: clk, Refusals: log})
	if err != nil {
		t.Fatal(err)
	}
	return m.Authz(), log, clk
}

func perm(t *testing.T, name string) identity.Permission {
	t.Helper()
	p, ok := identity.LookupPermission(name)
	if !ok {
		t.Fatalf("no permission %q in the catalogue", name)
	}
	return p
}

// matrix: for each permission, the profiles that hold it when the relationship is right. This is
// the design's table, row by row, with "if granted" and "clinic-wide" as the profiles that have the
// switch on. Everything else is refused.
var matrix = map[string][]string{
	// Open own records, pay, write in own thread: the bound patient.
	"patient.own_records.use": {"patient-bound"},
	// Read clinical content of assigned consults: the doctor in good standing; nurses if granted.
	"consult.clinical.read": {"doctor", "doctor-clinic-wide", "solo-doctor-owner-admin", "nurse-clinical-access", "support-clinical-grant"},
	// Read earlier reports at the clinic: doctors if clinic-wide, nurses if granted.
	"reports.earlier.read": {"doctor-clinic-wide", "solo-doctor-owner-admin", "nurse-clinical-access"},
	// Review, propose slots, run the call, report, prescribe, request tests, follow-ups: the doctor.
	"consult.clinical.work": {"doctor", "doctor-clinic-wide", "solo-doctor-owner-admin"},
	// Read consult metadata: the doctor on their own, nurses, reception, admin, owner.
	"consult.metadata.read": {"doctor", "doctor-clinic-wide", "doctor-suspended", "nurse", "nurse-clinical-access", "reception", "admin", "owner",
		"solo-doctor-owner-admin", "support-metadata-grant", "support-clinical-grant"},
	// Read and write LOGISTICS messages: the patient on their own, the doctor, reception, admin, owner.
	"thread.logistics.use": {"patient-bound", "doctor", "doctor-clinic-wide", "doctor-suspended", "reception", "admin", "owner", "solo-doctor-owner-admin"},
	// Mark a physical visit as attended: reception, admin, owner.
	"consult.visit.mark_attended": {"reception", "admin", "owner", "solo-doctor-owner-admin"},
	// Confirm or reject payments, record refunds: admin, owner.
	"payment.decide": {"admin", "owner", "solo-doctor-owner-admin"},
	// Reassign or cancel consults, resolve appointments: admin, owner.
	"consult.reassign": {"admin", "owner", "solo-doctor-owner-admin"},
	// Edit forms, report template, test catalogue, controlled list, hours: admin, owner.
	"clinic.content.edit": {"admin", "owner", "solo-doctor-owner-admin"},
	// ...and a doctor edits their own availability.
	"doctor.availability.edit": {"doctor", "doctor-clinic-wide", "solo-doctor-owner-admin"},
	// Approve the stamp and signature images: admin, owner.
	"clinic.images.approve": {"admin", "owner", "solo-doctor-owner-admin"},
	// Send broadcasts; change messaging settings: admin, owner.
	"messaging.manage": {"admin", "owner", "solo-doctor-owner-admin"},
	// Start record exports; place legal holds: admin, owner.
	"records.export.manage": {"admin", "owner", "solo-doctor-owner-admin"},
	// Invite staff, change roles: the owner, and an admin within limits (tested below).
	"staff.manage": {"admin", "owner", "solo-doctor-owner-admin"},
	// Change clinic settings: the owner.
	"clinic.settings.edit": {"owner", "solo-doctor-owner-admin"},
	// View counts, funnel and fees collected: admin, owner.
	"clinic.insights.view": {"admin", "owner", "solo-doctor-owner-admin"},
	// See the clinic's closure, export bundles and erasure state: the owner.
	"clinic.exit.view": {"owner", "solo-doctor-owner-admin"},
	// Request closure, build, confirm and download the export: the owner, with a fresh second factor.
	"clinic.exit.manage": {"owner", "solo-doctor-owner-admin"},
	// Create clinics, set plans, publish templates, verify doctors: the platform operator ("You").
	"platform.administer": {"platform-operator"},
}

// sensitive is the design's list of actions that need a fresh multi-factor sign-in (section 3):
// confirm or reject a payment, refunds, reassign or cancel a consult, exports, legal hold, staff
// and role changes; and the console's own sensitive actions.
var sensitive = map[string]bool{
	"payment.decide": true, "consult.reassign": true, "records.export.manage": true,
	"staff.manage": true, "platform.administer": true, "clinic.exit.manage": true,
}

func holds(permName, profileName string) bool {
	for _, p := range matrix[permName] {
		if p == profileName {
			return true
		}
	}
	return false
}

func TestEveryPermissionHasARowInTheMatrix(t *testing.T) {
	var inCatalogue []string
	for _, p := range identity.Permissions() {
		inCatalogue = append(inCatalogue, p.String())
		if _, ok := matrix[p.String()]; !ok {
			t.Errorf("permission %s is in the catalogue but not in the matrix: add its row to permissions_test.go", p)
		}
	}
	for name := range matrix {
		if _, ok := identity.LookupPermission(name); !ok {
			t.Errorf("the matrix has a row for %s, which is not in the catalogue", name)
		}
		if len(matrix[name]) == 0 {
			t.Errorf("%s: nobody holds it in the matrix", name)
		}
	}
	for name := range sensitive {
		if _, ok := matrix[name]; !ok {
			t.Errorf("sensitive list names %s, which has no row", name)
		}
	}
	if len(inCatalogue) != len(matrix) {
		sort.Strings(inCatalogue)
		t.Errorf("catalogue has %d permissions, matrix %d: %v", len(inCatalogue), len(matrix), inCatalogue)
	}
}

// TestPermissionMatrix runs every permission against every kind of actor, with fresh MFA and the
// right relationship, and compares the answer with the table. Anything the table does not list
// must be ErrForbidden: this is the deny-by-default check.
func TestPermissionMatrix(t *testing.T) {
	az, log, _ := newAuthz(t)
	for _, p := range identity.Permissions() {
		for _, pr := range profiles() {
			t.Run(fmt.Sprintf("%s/%s", p, pr.name), func(t *testing.T) {
				ctx := identity.WithActor(context.Background(), pr.actor)
				before := log.count()
				err := az.Can(ctx, p, ownResource(p, pr.actor))
				if holds(p.String(), pr.name) {
					if err != nil {
						t.Errorf("want allowed, got %v", err)
					}
					if log.count() != before {
						t.Error("an allowed request must not be recorded as a refusal")
					}
					return
				}
				if !errors.Is(err, identity.ErrForbidden) {
					t.Errorf("want ErrForbidden, got %v", err)
				}
				if log.count() != before+1 {
					t.Error("a refusal must be recorded exactly once")
				}
			})
		}
	}
}

// TestNobodyCrossesClinics is the first rule of Can: whoever the actor is and whatever they hold,
// a resource of another clinic is refused. It is the cross product of every permission and every
// profile, with the resource moved to a different clinic, and then to no clinic at all.
func TestNobodyCrossesClinics(t *testing.T) {
	az, _, _ := newAuthz(t)
	for _, p := range identity.Permissions() {
		for _, pr := range profiles() {
			ctx := identity.WithActor(context.Background(), pr.actor)

			res := ownResource(p, pr.actor)
			res.Clinic = otherClinic
			if err := az.Can(ctx, p, res); !errors.Is(err, identity.ErrForbidden) {
				t.Errorf("%s as %s on another clinic's resource: got %v, want ErrForbidden", p, pr.name, err)
			}

			if pr.actor.Clinic.IsZero() {
				continue
			}
			res = ownResource(p, pr.actor)
			res.Clinic = ids.ID{}
			if err := az.Can(ctx, p, res); !errors.Is(err, identity.ErrForbidden) {
				t.Errorf("%s as %s on a resource with no clinic: got %v, want ErrForbidden", p, pr.name, err)
			}
		}
	}
}

// TestRelationshipsAreRequired changes one fact at a time from the "right relationship" resource and
// expects the answer to change with it.
func TestRelationshipsAreRequired(t *testing.T) {
	az, _, _ := newAuthz(t)
	by := map[string]identity.Actor{}
	for _, pr := range profiles() {
		by[pr.name] = pr.actor
	}
	can := func(actor identity.Actor, permName string, res identity.Resource) error {
		return az.Can(identity.WithActor(context.Background(), actor), perm(t, permName), res)
	}
	forbidden := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, identity.ErrForbidden) {
			t.Errorf("got %v, want ErrForbidden", err)
		}
	}

	t.Run("a doctor reaches only the consults assigned to them", func(t *testing.T) {
		d := by["doctor"]
		for _, name := range []string{"consult.clinical.read", "consult.clinical.work", "consult.metadata.read", "thread.logistics.use"} {
			res := ownResource(perm(t, name), d)
			if err := can(d, name, res); err != nil {
				t.Fatalf("%s on their own consult: %v", name, err)
			}
			res.Doctor = otherStaff
			forbidden(t, can(d, name, res))
			res.Doctor = ids.ID{} // an unassigned consult is nobody's
			forbidden(t, can(d, name, res))
		}
	})

	t.Run("a suspended doctor cannot act clinically but can still see their consults' metadata", func(t *testing.T) {
		d := by["doctor-suspended"]
		for _, name := range []string{"consult.clinical.read", "consult.clinical.work", "doctor.availability.edit"} {
			forbidden(t, can(d, name, ownResource(perm(t, name), d)))
		}
		if err := can(d, "consult.metadata.read", ownResource(perm(t, "consult.metadata.read"), d)); err != nil {
			t.Errorf("metadata: %v", err)
		}
	})

	t.Run("a doctor edits only their own availability", func(t *testing.T) {
		d := by["doctor"]
		res := ownResource(perm(t, "doctor.availability.edit"), d)
		res.ID = otherStaff
		forbidden(t, can(d, "doctor.availability.edit", res))
		res.ID = ids.ID{}
		forbidden(t, can(d, "doctor.availability.edit", res))
		res = ownResource(perm(t, "doctor.availability.edit"), d)
		res.Kind = identity.KindClinic // the id is theirs but the thing is not a user
		forbidden(t, can(d, "doctor.availability.edit", res))
	})

	t.Run("a patient reaches only their own records, and only once bound", func(t *testing.T) {
		p := by["patient-bound"]
		for _, name := range []string{"patient.own_records.use", "thread.logistics.use"} {
			res := ownResource(perm(t, name), p)
			if err := can(p, name, res); err != nil {
				t.Fatalf("%s on their own: %v", name, err)
			}
			res.Patient = otherPatient
			forbidden(t, can(p, name, res))
			res.Patient = ids.ID{}
			forbidden(t, can(p, name, res))
		}
		// A phone-verified session has no patient: it cannot read any record, even a resource that
		// names the id the session carries.
		v := by["patient-phone-verified-only"]
		res := identity.Resource{Kind: identity.KindPatient, Clinic: clinic, Patient: v.ID}
		forbidden(t, can(v, "patient.own_records.use", res))
		// A bound patient is not staff: no staff permission is theirs.
		forbidden(t, can(p, "consult.metadata.read", ownResource(perm(t, "consult.metadata.read"), p)))
	})

	t.Run("nurses reach clinical content only when the clinic switched it on", func(t *testing.T) {
		n := by["nurse"]
		for _, name := range []string{"consult.clinical.read", "reports.earlier.read"} {
			forbidden(t, can(n, name, ownResource(perm(t, name), n)))
		}
		n.ClinicalAccess = true
		for _, name := range []string{"consult.clinical.read", "reports.earlier.read"} {
			if err := can(n, name, ownResource(perm(t, name), n)); err != nil {
				t.Errorf("%s with the switch on: %v", name, err)
			}
		}
		// The switch opens reading, never a doctor's work.
		forbidden(t, can(n, "consult.clinical.work", ownResource(perm(t, "consult.clinical.work"), n)))
	})

	t.Run("a switch belongs to its role", func(t *testing.T) {
		// A receptionist carrying both switches (which the database refuses to store) still reads nothing.
		r := by["reception"]
		r.ClinicalAccess, r.ClinicWideClinical, r.DoctorActive = true, true, true
		for _, name := range []string{"consult.clinical.read", "consult.clinical.work", "reports.earlier.read"} {
			forbidden(t, can(r, name, ownResource(perm(t, name), r)))
		}
		// And a doctor's clinic-wide switch opens nothing outside clinical reading.
		d := by["doctor-clinic-wide"]
		forbidden(t, can(d, "consult.reassign", ownResource(perm(t, "consult.reassign"), d)))
	})

	t.Run("clinic-wide reports need the doctor's switch and good standing", func(t *testing.T) {
		d := by["doctor"] // active, switch off
		forbidden(t, can(d, "reports.earlier.read", ownResource(perm(t, "reports.earlier.read"), d)))
		d.ClinicWideClinical = true
		if err := can(d, "reports.earlier.read", ownResource(perm(t, "reports.earlier.read"), d)); err != nil {
			t.Errorf("with the switch on: %v", err)
		}
		d.DoctorActive = false // a suspended doctor's switch means nothing
		forbidden(t, can(d, "reports.earlier.read", ownResource(perm(t, "reports.earlier.read"), d)))
	})

	t.Run("an admin manages only doctors, nurses and reception", func(t *testing.T) {
		a := by["admin"]
		target := func(role identity.Role) identity.Resource {
			return identity.Resource{Kind: identity.KindUser, Clinic: clinic, ID: ids.New(), TargetRole: role}
		}
		for _, role := range []identity.Role{identity.RoleDoctor, identity.RoleNurse, identity.RoleReception} {
			if err := can(a, "staff.manage", target(role)); err != nil {
				t.Errorf("admin managing a %s: %v", role, err)
			}
		}
		for _, role := range []identity.Role{identity.RoleOwner, identity.RoleAdmin, "", "wizard"} {
			forbidden(t, can(a, "staff.manage", target(role)))
		}
		// The owner may manage any role, including another owner.
		for _, role := range []identity.Role{identity.RoleOwner, identity.RoleAdmin, identity.RoleDoctor} {
			if err := can(by["owner"], "staff.manage", target(role)); err != nil {
				t.Errorf("owner managing a %s: %v", role, err)
			}
		}
		// A solo doctor holds owner as well as admin, so the owner's wider right applies.
		if err := can(by["solo-doctor-owner-admin"], "staff.manage", target(identity.RoleOwner)); err != nil {
			t.Errorf("solo doctor appointing an owner: %v", err)
		}
	})

	t.Run("admins, reception and owners never read clinical content, however they ask", func(t *testing.T) {
		for _, who := range []string{"admin", "owner", "reception"} {
			a := by[who]
			for _, name := range []string{"consult.clinical.read", "consult.clinical.work", "reports.earlier.read", "patient.own_records.use"} {
				res := ownResource(perm(t, name), a)
				res.Doctor, res.Patient = a.ID, a.ID // even naming themselves as the doctor or the patient
				forbidden(t, can(a, name, res))
			}
		}
	})

	t.Run("a resource of an unknown kind is refused", func(t *testing.T) {
		for _, kind := range []identity.ResourceKind{"", "everything", "Clinic"} {
			forbidden(t, can(by["owner"], "clinic.insights.view", identity.Resource{Kind: kind, Clinic: clinic}))
		}
	})
}

func TestSupportAccessIsBoundedByTheGrant(t *testing.T) {
	az, _, clk := newAuthz(t)
	grantID := ids.New()
	support := func(scope identity.GrantScope, expires time.Time) identity.Actor {
		return identity.Actor{Kind: principal.Support, ID: ids.New(), Clinic: clinic, SessionID: ids.New(),
			Grant: &identity.SupportGrant{ID: grantID, Scope: scope, ExpiresAt: expires}}
	}
	consult := identity.Resource{Kind: identity.KindConsult, Clinic: clinic, ID: ids.New()}
	can := func(a identity.Actor, name string, res identity.Resource) error {
		return az.Can(identity.WithActor(context.Background(), a), perm(t, name), res)
	}

	meta := support(identity.ScopeMetadata, now.Add(time.Hour))
	clin := support(identity.ScopeClinical, now.Add(time.Hour))

	if err := can(meta, "consult.metadata.read", consult); err != nil {
		t.Errorf("a metadata grant reads metadata: %v", err)
	}
	if err := can(meta, "consult.clinical.read", consult); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("a metadata grant must not read clinical content: %v", err)
	}
	if err := can(clin, "consult.clinical.read", consult); err != nil {
		t.Errorf("a clinical grant reads clinical content: %v", err)
	}
	// Whatever the scope, support does nothing else: not work, not payments, not staff, not settings.
	for _, p := range identity.Permissions() {
		switch p.String() {
		case "consult.metadata.read", "consult.clinical.read":
			continue
		}
		res := ownResource(p, clin)
		res.Doctor = clin.ID
		if err := can(clin, p.String(), res); !errors.Is(err, identity.ErrForbidden) {
			t.Errorf("support with a clinical grant on %s: %v, want ErrForbidden", p, err)
		}
	}
	// Another clinic is out of reach.
	other := consult
	other.Clinic = otherClinic
	if err := can(clin, "consult.clinical.read", other); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("a grant for one clinic reached another: %v", err)
	}

	// The grant expires by itself: at its end, not a moment after.
	short := support(identity.ScopeClinical, now.Add(10*time.Minute))
	clk.Advance(10*time.Minute - time.Nanosecond)
	if err := can(short, "consult.clinical.read", consult); err != nil {
		t.Errorf("a nanosecond before the grant ends: %v", err)
	}
	clk.Advance(time.Nanosecond)
	if err := can(short, "consult.clinical.read", consult); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("at the moment the grant ends: %v, want ErrForbidden", err)
	}
	clk.Advance(48 * time.Hour)
	if err := can(clin, "consult.metadata.read", consult); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("days after the grant ended: %v, want ErrForbidden", err)
	}

	// A support actor without a grant is not a support actor.
	noGrant := identity.Actor{Kind: principal.Support, ID: ids.New(), Clinic: clinic, SessionID: ids.New()}
	if err := can(noGrant, "consult.metadata.read", consult); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("support with no grant: %v", err)
	}
	// And a grant on anyone else is ignored: a staff member carrying one has no support rights.
	odd := staff(identity.RoleReception)
	odd.Grant = &identity.SupportGrant{ID: grantID, Scope: identity.ScopeClinical, ExpiresAt: now.Add(time.Hour)}
	if err := can(odd, "consult.clinical.read", consult); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("a staff actor with a stray grant: %v", err)
	}
}

// window is the design's 15 minutes (decision ID6), written out here so that a change to the
// constant in the code is a change the tests notice.
const window = 15 * time.Minute

func TestSensitiveActionsNeedAFreshSecondFactor(t *testing.T) {
	if identity.StepUpWindow != window {
		t.Fatalf("StepUpWindow = %s, the design says %s", identity.StepUpWindow, window)
	}
	az, log, clk := newAuthz(t)

	for _, p := range identity.Permissions() {
		for _, pr := range profiles() {
			if !holds(p.String(), pr.name) {
				// Someone who may not do it at all is refused, not asked to sign in again.
				a := pr.actor
				a.MFAAt = time.Time{}
				before := log.count()
				err := az.Can(identity.WithActor(context.Background(), a), p, ownResource(p, a))
				if !errors.Is(err, identity.ErrForbidden) {
					t.Errorf("%s as %s with no second factor: %v, want ErrForbidden and not a prompt to sign in", p, pr.name, err)
				}
				if log.count() != before+1 {
					t.Errorf("%s as %s: the refusal was not recorded", p, pr.name)
				}
				continue
			}

			a := pr.actor
			res := ownResource(p, a)
			ask := func(mfaAt time.Time) error {
				a.MFAAt = mfaAt
				return az.Can(identity.WithActor(context.Background(), a), p, res)
			}
			fresh := clk.Now().Add(-time.Minute)

			if !sensitive[p.String()] {
				// Not sensitive: the sign-in's age never matters, not even having no second factor at all.
				for _, at := range []time.Time{{}, clk.Now().Add(-9 * time.Hour), fresh} {
					if err := ask(at); err != nil {
						t.Errorf("%s as %s with MFA at %v: %v, want allowed (not a sensitive action)", p, pr.name, at, err)
					}
				}
				continue
			}
			if err := ask(fresh); err != nil {
				t.Errorf("%s as %s with a fresh sign-in: %v", p, pr.name, err)
			}
			if err := ask(clk.Now().Add(-window)); err != nil {
				t.Errorf("%s as %s exactly %s after sign-in: %v, want allowed (no older than the window)", p, pr.name, window, err)
			}
			stale := map[string]time.Time{
				"a nanosecond past the window": clk.Now().Add(-window - time.Nanosecond),
				"hours old":                    clk.Now().Add(-5 * time.Hour),
				"never":                        {},
				"in the future (clock jump)":   clk.Now().Add(3 * time.Hour),
			}
			for label, at := range stale {
				before := log.count()
				if err := ask(at); !errors.Is(err, identity.ErrStepUp) {
					t.Errorf("%s as %s with a sign-in %s: %v, want ErrStepUp", p, pr.name, label, err)
				}
				if log.count() != before {
					t.Errorf("%s as %s: a step-up prompt must not be recorded as a refusal", p, pr.name)
				}
			}
		}
	}

	// Exactly the design's list asks for a second factor: read it off behaviour, with the actor
	// who holds each permission and no second factor at all.
	asked := map[string]bool{}
	for _, p := range identity.Permissions() {
		for _, pr := range profiles() {
			if !holds(p.String(), pr.name) {
				continue
			}
			a := pr.actor
			a.MFAAt = time.Time{}
			err := az.Can(identity.WithActor(context.Background(), a), p, ownResource(p, a))
			if errors.Is(err, identity.ErrStepUp) {
				asked[p.String()] = true
			}
		}
	}
	for name := range matrix {
		if asked[name] != sensitive[name] {
			t.Errorf("%s: asks for a second factor = %v, the design's sensitive list says %v", name, asked[name], sensitive[name])
		}
	}
}

func TestDenyByDefault(t *testing.T) {
	az, log, _ := newAuthz(t)
	owner := identity.WithActor(context.Background(), staff(identity.RoleOwner))
	res := identity.Resource{Kind: identity.KindClinic, Clinic: clinic}

	t.Run("the zero permission", func(t *testing.T) {
		before := log.count()
		if err := az.Can(owner, identity.Permission{}, res); !errors.Is(err, identity.ErrForbidden) {
			t.Errorf("got %v", err)
		}
		if log.count() != before+1 || log.list[len(log.list)-1].Permission != "unknown" {
			t.Errorf("the refusal of an unknown permission must be recorded as 'unknown': %+v", log.list)
		}
	})

	t.Run("no actor in the context", func(t *testing.T) {
		before := log.count()
		if err := az.Can(context.Background(), perm(t, "clinic.insights.view"), res); !errors.Is(err, identity.ErrUnauthenticated) {
			t.Errorf("got %v", err)
		}
		if log.count() != before {
			t.Error("a request with no actor has nobody to record against")
		}
	})

	t.Run("a principal swapped after the actor was set", func(t *testing.T) {
		// Somebody replaced the principal with a more powerful one; the actor no longer matches it.
		ctx := principal.With(owner, principal.Principal{Kind: principal.Platform, ID: ids.New()})
		if err := az.Can(ctx, perm(t, "clinic.insights.view"), res); !errors.Is(err, identity.ErrForbidden) {
			t.Errorf("got %v", err)
		}
	})

	t.Run("actors that are not well formed", func(t *testing.T) {
		bad := map[string]identity.Actor{
			"unknown kind":            {Kind: "ROOT", ID: ids.New(), Clinic: clinic},
			"staff with no roles":     {Kind: principal.Staff, ID: ids.New(), Clinic: clinic},
			"staff with a bogus role": {Kind: principal.Staff, ID: ids.New(), Clinic: clinic, Roles: []identity.Role{"god"}},
			"staff with no id":        {Kind: principal.Staff, Clinic: clinic, Roles: []identity.Role{identity.RoleOwner}},
			"staff with no clinic":    {Kind: principal.Staff, ID: ids.New(), Roles: []identity.Role{identity.RoleOwner}},
			"platform with a clinic":  {Kind: principal.Platform, ID: ids.New(), Clinic: clinic},
			"patient with roles":      {Kind: principal.Patient, ID: ids.New(), Clinic: clinic, Roles: []identity.Role{identity.RoleOwner}},
			"support with a bogus scope": {Kind: principal.Support, ID: ids.New(), Clinic: clinic,
				Grant: &identity.SupportGrant{ID: ids.New(), Scope: "ALL", ExpiresAt: now.Add(time.Hour)}},
			"support with an anonymous grant": {Kind: principal.Support, ID: ids.New(), Clinic: clinic,
				Grant: &identity.SupportGrant{Scope: identity.ScopeClinical, ExpiresAt: now.Add(time.Hour)}},
		}
		for name, a := range bad {
			ctx := identity.WithActor(context.Background(), a)
			for _, p := range identity.Permissions() {
				if err := az.Can(ctx, p, ownResource(p, a)); !errors.Is(err, identity.ErrForbidden) {
					t.Errorf("%s: %s gave %v, want ErrForbidden", name, p, err)
				}
			}
		}
	})

	t.Run("a refusal that cannot be recorded is still a refusal", func(t *testing.T) {
		broken := &refusalLog{err: errors.New("audit is down")}
		m, _ := identity.New(identity.Deps{Clock: clock.NewFake(now), Refusals: broken})
		if err := m.Authz().Can(owner, perm(t, "platform.administer"), res); !errors.Is(err, identity.ErrForbidden) {
			t.Errorf("got %v, want ErrForbidden although the record failed", err)
		}
		if broken.count() != 1 {
			t.Error("the refusal was not even attempted")
		}
	})
}

func TestARefusalNamesWhatWasRefusedAndNothingElse(t *testing.T) {
	az, log, _ := newAuthz(t)
	reception := identity.WithActor(context.Background(), staff(identity.RoleReception))
	consult := ids.New()
	err := az.Can(reception, perm(t, "consult.clinical.read"),
		identity.Resource{Kind: identity.KindConsult, ID: consult, Clinic: clinic, Patient: patientID, Doctor: otherStaff})
	if !errors.Is(err, identity.ErrForbidden) {
		t.Fatal(err)
	}
	if len(log.list) != 1 {
		t.Fatalf("recorded %d refusals", len(log.list))
	}
	got := log.list[0]
	if got.Permission != "consult.clinical.read" || got.Kind != identity.KindConsult || got.ID != consult {
		t.Errorf("recorded %+v", got)
	}
	// An unusable resource kind is dropped from the record rather than stored.
	_ = az.Can(reception, perm(t, "consult.clinical.read"), identity.Resource{Kind: "<script>", ID: consult, Clinic: clinic})
	if last := log.list[len(log.list)-1]; last.Kind != "" || !last.ID.IsZero() {
		t.Errorf("a bogus kind was recorded: %+v", last)
	}
}

func TestLookupPermissionIsExact(t *testing.T) {
	for _, name := range []string{"consult.clinical.read ", "CONSULT.CLINICAL.READ", "", "consult.clinical", "consult.clinical.read\x00"} {
		if _, ok := identity.LookupPermission(name); ok {
			t.Errorf("LookupPermission(%q) matched", name)
		}
	}
	for _, p := range identity.Permissions() {
		if got, ok := identity.LookupPermission(p.String()); !ok || got != p {
			t.Errorf("LookupPermission(%q) = %v, %v", p, got, ok)
		}
	}
}

func TestWithActorCopiesWhatItIsGiven(t *testing.T) {
	az, _, _ := newAuthz(t)
	roles := []identity.Role{identity.RoleReception}
	a := identity.Actor{Kind: principal.Staff, ID: staffID, Clinic: clinic, SessionID: ids.New(), Roles: roles}
	ctx := identity.WithActor(context.Background(), a)
	roles[0] = identity.RoleOwner // changing the caller's slice afterwards must not promote anybody
	res := identity.Resource{Kind: identity.KindClinic, Clinic: clinic}
	if err := az.Can(ctx, perm(t, "clinic.settings.edit"), res); !errors.Is(err, identity.ErrForbidden) {
		t.Errorf("a role changed after WithActor took effect: %v", err)
	}
	got, ok := identity.ActorFrom(ctx)
	if !ok || got.Roles[0] != identity.RoleReception {
		t.Errorf("ActorFrom = %+v, %v", got, ok)
	}

	// The principal the audit trail will see is derived from the actor: kind, id, clinic and the highest role.
	p, _ := principal.From(identity.WithActor(context.Background(), staff(identity.RoleDoctor, identity.RoleOwner)))
	if p.Kind != principal.Staff || p.Role != "owner" || p.Clinic != clinic {
		t.Errorf("principal = %+v", p)
	}
	sup := identity.Actor{Kind: principal.Support, ID: ids.New(), Clinic: clinic,
		Grant: &identity.SupportGrant{ID: ids.New(), Scope: identity.ScopeMetadata, ExpiresAt: now}}
	if p, _ := principal.From(identity.WithActor(context.Background(), sup)); p.GrantID != sup.Grant.ID {
		t.Errorf("a support actor's principal must carry its grant id, got %+v", p)
	}
}

func TestNewRequiresARefusalRecorder(t *testing.T) {
	if _, err := identity.New(identity.Deps{}); err == nil {
		t.Error("a module that cannot record refusals must not start")
	}
}

func TestAModuleWithNoStaffSignInGuardsOtherRoutesByRefusingThem(t *testing.T) {
	m, err := identity.New(identity.Deps{Clock: clock.NewFake(time.Now()), Refusals: &refusalLog{}})
	if err != nil {
		t.Fatal(err)
	}
	reached := false
	h := m.Guard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	for _, method := range []string{"GET", "POST"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "https://api.afyapoa.example/v1/admin/x", nil))
		if rec.Code != http.StatusServiceUnavailable || reached {
			t.Errorf("%s: %d, reached %v: a route that needs a person must not run when there is no sign-in", method, rec.Code, reached)
		}
	}
}
