// Package domain holds the rules of the tenancy module that need no database: what a slug may look
// like, how a clinic's status decides its mode and what a patient sees, and what a new clinic must
// be told before it is created.
package domain

import "errors"

// A Status is where a clinic is in its life (design D2).
type Status string

// The statuses. A clinic is created PENDING_SETUP and only the transitions of D2 move it on (those
// arrive with the steps that make them: go-live S3, the billing clock S4, exit S7).
const (
	PendingSetup Status = "PENDING_SETUP"
	Active       Status = "ACTIVE"
	PastDue      Status = "PAST_DUE"
	Suspended    Status = "SUSPENDED"
	Archived     Status = "ARCHIVED"
	Deleted      Status = "DELETED"
)

// Valid reports whether s is one of the statuses.
func (s Status) Valid() bool {
	switch s {
	case PendingSetup, Active, PastDue, Suspended, Archived, Deleted:
		return true
	}
	return false
}

// A Reason says why a clinic is suspended. It decides the mode and is never shown to a patient.
type Reason string

// The reasons a clinic is suspended.
const (
	Nonpayment Reason = "NONPAYMENT"
	Closure    Reason = "CLOSURE"
	Cause      Reason = "CAUSE"
	Incident   Reason = "INCIDENT"
)

// A Kind is REAL (a clinic with patients) or DEMO (synthetic data only, no invoices).
type Kind string

// The two kinds of clinic.
const (
	Real Kind = "REAL"
	Demo Kind = "DEMO"
)

// Valid reports whether k is REAL or DEMO.
func (k Kind) Valid() bool { return k == Real || k == Demo }

// A Mode is what commands the platform allows for a clinic now (design 4.3).
type Mode string

// The modes. WIND_DOWN lets consults already paid finish and nothing new start; READ_ONLY lets
// nothing clinical change; SEALED is an archived clinic, open only to its owner for the export.
const (
	Normal   Mode = "NORMAL"
	WindDown Mode = "WIND_DOWN"
	ReadOnly Mode = "READ_ONLY"
	Sealed   Mode = "SEALED"
)

// ErrNoMode is returned for a deleted clinic, which has no mode: nothing of it remains to act on.
var ErrNoMode = errors.New("tenancy: a deleted clinic has no mode")

// ModeOf returns the mode of a clinic with this status and reason. It fails closed: a suspended
// clinic whose reason is missing or unknown is READ_ONLY, the strictest mode a clinic with live
// data can have, and a status nobody knows is SEALED.
func ModeOf(s Status, r Reason) (Mode, error) {
	switch s {
	case PendingSetup, Active, PastDue:
		return Normal, nil
	case Suspended:
		switch r {
		case Nonpayment, Closure:
			return WindDown, nil
		default:
			return ReadOnly, nil
		}
	case Archived:
		return Sealed, nil
	case Deleted:
		return "", ErrNoMode
	}
	return Sealed, nil
}

// An Entry is what the public entry page of a clinic says (UX-P1-4). There are four, and the
// closed ones never say why: not payment, not a suspension, not a deletion.
type Entry string

// The entry states.
const (
	// EntryOpen: patients may start a consultation or sign in.
	EntryOpen Entry = "OPEN"
	// EntryNotOpenYet: the clinic exists but has not gone live.
	EntryNotOpenYet Entry = "NOT_OPEN_YET"
	// EntryNotTakingNew: starting is hidden, signing in stays so patients can read their records.
	EntryNotTakingNew Entry = "NOT_TAKING_NEW"
	// EntryUnavailable: an archived or deleted clinic and an address nobody has look the same.
	EntryUnavailable Entry = "UNAVAILABLE"
)

// EntryOf returns the entry state of a clinic with this status. An unknown status is unavailable.
func EntryOf(s Status) Entry {
	switch s {
	case Active, PastDue:
		return EntryOpen
	case PendingSetup:
		return EntryNotOpenYet
	case Suspended:
		return EntryNotTakingNew
	}
	return EntryUnavailable
}

// Access is what a clinic's patients may do now.
type Access struct {
	// SignIn: a patient may ask for a code and sign in, to read their records or finish what they started.
	SignIn bool
	// StartConsult: a patient may start a new consultation.
	StartConsult bool
}

// AccessOf returns what patients may do at a clinic with this status (design 4.3).
func AccessOf(s Status) Access {
	switch s {
	case Active, PastDue:
		return Access{SignIn: true, StartConsult: true}
	case Suspended:
		return Access{SignIn: true}
	}
	return Access{}
}
