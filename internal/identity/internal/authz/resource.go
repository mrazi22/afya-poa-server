package authz

import (
	"slices"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// A ResourceKind says what sort of thing a permission is being asked about. The set is closed, and
// the audit catalogue lists the same kinds as the subjects of a refusal, so every refusal can be
// recorded; a test in internal/wiring keeps the two lists equal.
type ResourceKind string

// The kinds of resource.
const (
	KindClinic   ResourceKind = "clinic"   // the clinic as a whole: its settings, forms, figures
	KindPatient  ResourceKind = "patient"  // one patient's records
	KindConsult  ResourceKind = "consult"  // one consultation
	KindThread   ResourceKind = "thread"   // one message thread
	KindPayment  ResourceKind = "payment"  // one payment
	KindUser     ResourceKind = "user"     // one staff member
	KindPlatform ResourceKind = "platform" // the platform itself, outside any clinic
)

// ResourceKinds lists every kind.
var ResourceKinds = []ResourceKind{KindClinic, KindPatient, KindConsult, KindThread, KindPayment, KindUser, KindPlatform}

// Valid reports whether k is one of the kinds.
func (k ResourceKind) Valid() bool { return slices.Contains(ResourceKinds, k) }

// Resource is what a module asks about: what it is, which clinic it belongs to, and the facts the
// relationship rules need. The module fills in what it knows from its own data; nothing here comes
// from the client.
type Resource struct {
	Kind ResourceKind
	// ID is the thing itself; the zero id means "the clinic in general" (its settings, its figures).
	ID ids.ID
	// Clinic is the clinic that owns it. It is the zero id only for a platform resource.
	Clinic ids.ID
	// Patient is the patient the thing is about, for the rule that a patient reaches only their own.
	Patient ids.ID
	// Doctor is the consult's assigned doctor, for the rule that a doctor reaches only their own.
	Doctor ids.ID
	// TargetRole is the role being granted or changed, for the rule that an admin cannot make an owner.
	TargetRole domain.Role
}

// holds reports whether a staff member with this role satisfies the condition for the resource.
func (c Condition) holds(a Actor, res Resource) bool {
	switch c {
	case Always:
		return true
	case Assigned:
		return !a.ID.IsZero() && res.Doctor == a.ID
	case AssignedActive:
		return a.DoctorActive && !a.ID.IsZero() && res.Doctor == a.ID
	case OwnActive:
		return a.DoctorActive && !a.ID.IsZero() && res.Kind == KindUser && res.ID == a.ID
	case ClinicWideActive:
		return a.DoctorActive && a.ClinicWideClinical
	case ClinicalAccess:
		return a.ClinicalAccess
	case TargetBelowAdmin:
		return res.TargetRole == domain.Doctor || res.TargetRole == domain.Nurse || res.TargetRole == domain.Reception
	}
	return false
}
