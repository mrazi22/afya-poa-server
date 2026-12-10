// Package authz is Identity's authorisation: the catalogue of permissions, who holds each one, and
// the Can check every module calls before it discloses or changes anything (design section 6.3).
//
// The catalogue is reviewed data. A permission is a name plus a Rule, and adding one is a pull
// request, so the whole question "who may do what" is answerable by reading one file. The rules
// are closed: a condition is one of a short list of named relationships, not a function, so the
// permission matrix can be tested against every one of them.
package authz

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
)

// A Permission is one named thing a person may do. The only way to get one is Catalogue.Define,
// and its fields are private, so code outside this package cannot make one up from a string: a
// permission that is not in the catalogue does not compile. The zero value is the unknown
// permission, which nobody holds.
type Permission struct {
	name string
	cat  *Catalogue // the catalogue that minted it: an Authz answers only for its own
}

// String returns the dotted name.
func (p Permission) String() string { return p.name }

// IsZero reports whether p is the unknown permission.
func (p Permission) IsZero() bool { return p.name == "" }

// A Condition is the relationship a role must have to the thing it asks for. Roles in the
// catalogue are paired with one; "Always" means the role alone is enough.
type Condition int

// The conditions. The zero value is invalid on purpose, so a forgotten condition is caught.
const (
	// Always: holding the role at this clinic is enough.
	Always Condition = iota + 1
	// Assigned: the resource names this person as its doctor ("a doctor reaches only assigned consults").
	Assigned
	// AssignedActive: assigned, and the doctor is in good standing: registration VERIFIED, licence in
	// date, active member (invariant 4.2).
	AssignedActive
	// OwnActive: the resource is the doctor themself, and they are in good standing (their own availability).
	OwnActive
	// ClinicWideActive: in good standing and the clinic switched on earlier reports at the clinic (RR9).
	ClinicWideActive
	// ClinicalAccess: the clinic switched clinical content on for nurses (ID10).
	ClinicalAccess
	// TargetBelowAdmin: the role being granted or changed is doctor, nurse or reception. This is the
	// "limited" in an admin's right to manage staff: an admin cannot make or change an owner or an admin.
	TargetBelowAdmin
)

func (c Condition) String() string {
	names := map[Condition]string{Always: "always", Assigned: "assigned", AssignedActive: "assigned-active",
		OwnActive: "own-active", ClinicWideActive: "clinic-wide-active", ClinicalAccess: "clinical-access",
		TargetBelowAdmin: "target-below-admin"}
	if n, ok := names[c]; ok {
		return n
	}
	return fmt.Sprintf("condition(%d)", int(c))
}

// roleConditions says which conditions make sense for which role. A pairing outside it (a
// clinical-access switch on reception, say) is refused when the permission is defined, because it
// could only be a mistake.
var roleConditions = map[domain.Role][]Condition{
	domain.Owner:     {Always, TargetBelowAdmin},
	domain.Admin:     {Always, TargetBelowAdmin},
	domain.Doctor:    {Always, Assigned, AssignedActive, OwnActive, ClinicWideActive},
	domain.Nurse:     {Always, ClinicalAccess},
	domain.Reception: {Always},
}

// A StaffGrant lets one role do a thing when the condition holds. A person who holds several roles
// at a clinic is allowed if any of them is.
type StaffGrant struct {
	Role domain.Role
	If   Condition
}

// SupportNeed says what a support grant must cover to do the thing.
type SupportNeed int

const (
	// SupportNone: support access never does this, whatever the grant.
	SupportNone SupportNeed = iota
	// SupportMetadata: a grant of either scope is enough.
	SupportMetadata
	// SupportClinical: only a grant of scope CLINICAL.
	SupportClinical
)

// Rule says who holds a permission. Every field defaults to "nobody": a rule that lists nothing
// refuses everyone.
type Rule struct {
	// Doc is the design's wording of what the permission lets someone do.
	Doc string
	// Clinical marks permissions that disclose or change clinical content. Define holds them to the
	// invariant of design section 4.2: admins and reception never get them, nurses only when the
	// clinic switched it on, the platform operator never, and support only inside a CLINICAL grant.
	Clinical bool
	// Staff lists the roles that hold it, with their conditions.
	Staff []StaffGrant
	// Patient lets a patient whose session is bound to a patient use it on that patient's own records.
	Patient bool
	// Platform lets the platform operator (outside any clinic) use it.
	Platform bool
	// Support says what a support grant needs to cover.
	Support SupportNeed
	// FreshMFA makes it a sensitive action: it needs a multi-factor sign-in no older than StepUpWindow
	// (decision ID6). It is checked last, so someone who may not do the thing at all is refused and
	// not told to sign in again.
	FreshMFA bool
}

var nameFormat = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)

const maxNameLength = 64

// validate checks a rule before it enters the catalogue.
func validate(name string, r Rule) error {
	if !nameFormat.MatchString(name) || len(name) > maxNameLength {
		return fmt.Errorf("permission %q: want lowercase dotted words such as consult.clinical.read, at most %d characters", name, maxNameLength)
	}
	if strings.TrimSpace(r.Doc) == "" {
		return fmt.Errorf("permission %q: say in Doc what it lets someone do", name)
	}
	if len(r.Staff) == 0 && !r.Patient && !r.Platform && r.Support == SupportNone {
		return fmt.Errorf("permission %q: nobody holds it; a permission that refuses everyone is a mistake", name)
	}
	if r.Support < SupportNone || r.Support > SupportClinical {
		return fmt.Errorf("permission %q: unknown support need %d", name, r.Support)
	}
	seen := map[domain.Role]bool{}
	for _, g := range r.Staff {
		if !g.Role.Valid() {
			return fmt.Errorf("permission %q: unknown role %q", name, g.Role)
		}
		if seen[g.Role] {
			return fmt.Errorf("permission %q: role %s is listed twice", name, g.Role)
		}
		seen[g.Role] = true
		if !slices.Contains(roleConditions[g.Role], g.If) {
			return fmt.Errorf("permission %q: condition %s does not apply to role %s", name, g.If, g.Role)
		}
	}
	if r.Clinical {
		for _, g := range r.Staff {
			switch {
			case g.Role != domain.Doctor && g.Role != domain.Nurse:
				return fmt.Errorf("permission %q: clinical content is never given to the %s role (invariant 4.2)", name, g.Role)
			case g.Role == domain.Nurse && g.If != ClinicalAccess:
				return fmt.Errorf("permission %q: nurses reach clinical content only when the clinic switched it on", name)
			}
		}
		if r.Platform {
			return fmt.Errorf("permission %q: the platform operator never reaches clinical content outside a support grant", name)
		}
		if r.Support == SupportMetadata {
			return fmt.Errorf("permission %q: a metadata grant must not reach clinical content", name)
		}
	}
	return nil
}
