// Package domain holds Audit's pure rules: the catalogue of recordable actions, what an entry may
// contain, and the checks that keep names, contact details and clinical content out of it.
// It imports only the standard library and the shared ids.
package domain

// Category is the family an action belongs to. It decides who sees the entry, how long it is kept
// by default and what happens when it cannot be written.
type Category string

// The categories of the catalogue (Audit design, section 4.3).
const (
	Access   Category = "ACCESS"   // someone read patient data
	Change   Category = "CHANGE"   // someone changed a clinical or financial fact
	Privacy  Category = "PRIVACY"  // consent, exports, legal holds, purges
	Admin    Category = "ADMIN"    // staff and settings administration inside a clinic
	Security Category = "SECURITY" // sign-ins, lockouts, step-ups, rate-limit trips
	Platform Category = "PLATFORM" // the operator's actions: lifecycle, plans, sign-offs
)

// Valid reports whether c is one of the categories above.
func (c Category) Valid() bool {
	switch c {
	case Access, Change, Privacy, Admin, Security, Platform:
		return true
	}
	return false
}

// FailOpen reports whether a failure to write an entry of this category is logged and alerted
// instead of failing the request. Only SECURITY entries are best effort, because they include
// attempts made before anyone has signed in. Everything else fails closed: no entry, no action,
// and for a read, no data.
func (c Category) FailOpen() bool { return c == Security }

// PatientVisible reports whether entries of this category, when they are about a patient, belong in
// that patient's access history (Audit decision AU9). SECURITY, ADMIN and PLATFORM entries never do.
func (c Category) PatientVisible() bool {
	switch c {
	case Access, Change, Privacy:
		return true
	}
	return false
}

// Retention is the class that decides how long an entry is kept (decision AU10). The periods are
// set by the retention job, not here, because they are still to be confirmed with the lawyer and
// the accountant.
type Retention string

// The retention classes.
const (
	RetainClinical  Retention = "CLINICAL"  // as long as clinical records
	RetainFinancial Retention = "FINANCIAL" // financial and platform entries
	RetainSecurity  Retention = "SECURITY"  // sign-in noise: the shortest period
)

// Valid reports whether r is one of the classes above.
func (r Retention) Valid() bool {
	switch r {
	case RetainClinical, RetainFinancial, RetainSecurity:
		return true
	}
	return false
}

// Outcome says whether the attempt went ahead.
type Outcome string

// The outcomes. A DENIED entry is written when a request was refused, on its own connection, so it
// survives the rollback of the request.
const (
	Allowed Outcome = "ALLOWED"
	Denied  Outcome = "DENIED"
)

// ReasonRule says whether an action takes a reason, the one place free text can arrive.
type ReasonRule int

// The reason rules. The zero value forbids a reason: the catalogue must say so to allow one.
const (
	ReasonForbidden ReasonRule = iota
	ReasonRequired             // support access, overrides, clinic-wide access use, legal hold
)

// Valid reports whether r is one of the rules above.
func (r ReasonRule) Valid() bool { return r == ReasonForbidden || r == ReasonRequired }
