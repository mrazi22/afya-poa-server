package domain

// A Role is what a staff member is at one clinic (design decision ID7). A person may hold several
// at once: a solo doctor is owner, admin and doctor of their own clinic (ID11). Patients and the
// platform operator are not roles; they are kinds of actor.
type Role string

// The roles of a clinic, highest first.
const (
	Owner     Role = "owner"
	Admin     Role = "admin"
	Doctor    Role = "doctor"
	Nurse     Role = "nurse"
	Reception Role = "reception"
)

// Roles lists every role, highest first. The order is how a person who holds several is named in
// one word (for the audit trail) and how the tests walk them.
var Roles = []Role{Owner, Admin, Doctor, Nurse, Reception}

// Valid reports whether r is one of the roles.
func (r Role) Valid() bool {
	for _, known := range Roles {
		if r == known {
			return true
		}
	}
	return false
}

// Highest returns the highest of the given roles, and false when there are none or one is unknown.
func Highest(roles []Role) (Role, bool) {
	if len(roles) == 0 {
		return "", false
	}
	for _, r := range roles {
		if !r.Valid() {
			return "", false
		}
	}
	for _, known := range Roles {
		for _, r := range roles {
			if r == known {
				return known, true
			}
		}
	}
	return "", false
}
