package domain

import (
	"strings"
	"unicode/utf8"
)

// A Class is what a command does to a clinic, as far as its mode cares (design 4.3). Every command a
// module serves belongs to exactly one class, and the mode decides which classes run.
type Class string

// The classes of command.
const (
	// ClassRead shows what already exists: records, lists, a consultation under way.
	ClassRead Class = "READ"
	// ClassSignIn is signing in or choosing the clinic to work in.
	ClassSignIn Class = "SIGN_IN"
	// ClassWork changes clinical data of work that is already under way: finishing a consultation that
	// was paid for, writing its notes, answering its thread.
	ClassWork Class = "WORK"
	// ClassStart begins something new: a consultation, a draft, a broadcast.
	ClassStart Class = "START"
	// ClassAdmin changes the clinic's own settings and team.
	ClassAdmin Class = "ADMIN"
	// ClassBilling is the clinic's invoices and balance.
	ClassBilling Class = "BILLING"
	// ClassExport is downloading the clinic's records.
	ClassExport Class = "EXPORT"
)

// Valid reports whether c is one of the classes.
func (c Class) Valid() bool {
	switch c {
	case ClassRead, ClassSignIn, ClassWork, ClassStart, ClassAdmin, ClassBilling, ClassExport:
		return true
	}
	return false
}

// Allows reports whether a command of class c may run in mode m. It fails closed: an unknown mode or
// class allows nothing. Reinstating is the platform's, not a clinic's, so it has no class here.
//
// WIND_DOWN lets work under way finish and refuses anything new. READ_ONLY changes no clinical data
// and, because the design leaves the clinic's own settings and team unsaid, changes no settings
// either. SEALED is an archived clinic: its owner signs in, sees invoices and downloads the export.
func (m Mode) Allows(c Class) bool {
	if !c.Valid() {
		return false
	}
	switch m {
	case Normal:
		return true
	case WindDown:
		return c != ClassStart
	case ReadOnly:
		return c == ClassRead || c == ClassSignIn || c == ClassBilling || c == ClassExport
	case Sealed:
		return c == ClassSignIn || c == ClassBilling || c == ClassExport
	}
	return false
}

// A Banner is the one notice a clinic's staff see above their pages. It is a code, not words: the page
// owns the wording, and none says why a suspension happened beyond what the mode already tells.
type Banner string

// The banners. None is the empty banner.
const (
	BannerNone     Banner = ""
	BannerPastDue  Banner = "PAST_DUE"
	BannerWindDown Banner = "WIND_DOWN"
	BannerReadOnly Banner = "READ_ONLY"
	BannerSealed   Banner = "SEALED"
	BannerDemo     Banner = "DEMO"
)

// BannerOf returns the banner for a clinic: its mode's restriction first, then a late invoice, then
// the demo notice.
func BannerOf(k Kind, s Status, r Reason) Banner {
	mode, err := ModeOf(s, r)
	switch {
	case err != nil:
		return BannerNone
	case mode == WindDown:
		return BannerWindDown
	case mode == ReadOnly:
		return BannerReadOnly
	case mode == Sealed:
		return BannerSealed
	case s == PastDue:
		return BannerPastDue
	case k == Demo:
		return BannerDemo
	}
	return BannerNone
}

// A Transition is what a lifecycle action did to a clinic.
type Transition struct {
	From, To Status
	Reason   Reason
	Mode     Mode
}

// MaxNoteLength is the longest note an operator may leave with a suspension or a reinstatement.
const MaxNoteLength = 500

func fieldError(field, reason string) error {
	return &ValidationError{Fields: []FieldError{{Field: field, Reason: reason}}}
}

// CleanLifecycleNote trims a note and checks it: it must say something, and not too much.
func CleanLifecycleNote(note string) (string, error) {
	n := strings.TrimSpace(note)
	switch {
	case n == "":
		return "", fieldError("note", "say why")
	case utf8.RuneCountInString(n) > MaxNoteLength:
		return "", fieldError("note", "at most 500 characters")
	}
	return n, nil
}

// CleanSuspendReason checks the reason an operator gives for suspending a clinic. Only CAUSE and
// INCIDENT are the operator's to give: NONPAYMENT is the clock's, and CLOSURE belongs to the owner's exit.
func CleanSuspendReason(r Reason) (Reason, error) {
	switch r {
	case Cause, Incident:
		return r, nil
	}
	return "", fieldError("reason", "CAUSE or INCIDENT")
}

// CanSuspend reports whether a clinic in this state may be suspended for cause or incident: a REAL clinic
// that is ACTIVE or PAST_DUE, or one suspended for non-payment (the stricter mode then applies).
func CanSuspend(k Kind, s Status, r Reason) bool {
	if k != Real {
		return false
	}
	return s == Active || s == PastDue || (s == Suspended && r == Nonpayment)
}

// CanReinstate reports whether a clinic in this state may be reinstated by the operator: only one
// suspended for cause or incident. A clinic suspended for non-payment is brought back by payment (or a
// credit note), and one suspended for closure by the exit path.
func CanReinstate(s Status, r Reason) bool {
	return s == Suspended && (r == Cause || r == Incident)
}
