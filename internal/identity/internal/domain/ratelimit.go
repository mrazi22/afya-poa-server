package domain

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// A Scope says what a counter counts. The scopes are the design's list (section 5); the database
// holds the same list in a CHECK.
type Scope string

const (
	ScopeOTPPhone  Scope = "otp_phone"  // codes sent to one phone number
	ScopeOTPIP     Scope = "otp_ip"     // codes asked for from one network address
	ScopeOTPClinic Scope = "otp_clinic" // codes sent on behalf of one clinic: its daily budget
	ScopeDOBPhone  Scope = "dob_phone"  // wrong dates of birth for one phone number
	ScopeLoginIP   Scope = "login_ip"   // sign-in attempts from one network address
	// ScopeTripNote marks that a limit running out has been noted this hour (one audit entry and one
	// alert, not one per refused request), so a flood cannot also flood the trail.
	ScopeTripNote Scope = "trip_note"
)

// Scopes lists every scope.
var Scopes = []Scope{ScopeOTPPhone, ScopeOTPIP, ScopeOTPClinic, ScopeDOBPhone, ScopeLoginIP, ScopeTripNote}

// Valid reports whether s is one of the scopes.
func (s Scope) Valid() bool {
	for _, known := range Scopes {
		if s == known {
			return true
		}
	}
	return false
}

// A Limit allows at most Max attempts in any period of length Window. Several limits on one key
// make the design's rules: 5 codes an hour and 10 a day per phone, and a 30-second pause before a
// resend is a limit of one in 30 seconds.
type Limit struct {
	Window time.Duration
	Max    int
}

// ErrBadLimit is returned for a limit that could never work.
var ErrBadLimit = errors.New("identity: a rate limit needs a positive window and a maximum of at least one")

// Validate reports whether the limit makes sense.
func (l Limit) Validate() error {
	if l.Window <= 0 || l.Max < 1 {
		return fmt.Errorf("%w (window %s, max %d)", ErrBadLimit, l.Window, l.Max)
	}
	return nil
}

// A Bucket is one thing being counted: a scope and the key inside it (a phone, an address, a clinic
// id), with the limits that apply to it. The key is raw here and is hashed before it is stored.
type Bucket struct {
	Scope  Scope
	Key    string
	Limits []Limit
}

// A Reading is what one limit says about one key at one moment.
type Reading struct {
	Limit Limit
	// Used is how many allowed attempts fall inside the window.
	Used int
	// RetryAfter is zero while there is room. Otherwise it is how long until the oldest attempt that
	// matters leaves the window and one more is allowed.
	RetryAfter time.Duration
}

// Exceeded reports whether one more attempt would break the limit.
func (r Reading) Exceeded() bool { return r.RetryAfter > 0 }

// Read counts the attempts in events (the times of the allowed attempts on one key, in any order)
// against each limit as of now. An attempt counts while it is newer than now minus the window, so
// an attempt exactly one window old no longer does. Attempts stamped later than now (the clock
// went backwards) count too: a clock jump must never loosen a limit.
func Read(now time.Time, events []time.Time, limits []Limit) []Reading {
	readings := make([]Reading, len(limits))
	for i, l := range limits {
		cutoff := now.Add(-l.Window)
		var inside []time.Time
		for _, at := range events {
			if at.After(cutoff) {
				inside = append(inside, at)
			}
		}
		slices.SortFunc(inside, func(a, b time.Time) int { return a.Compare(b) })
		r := Reading{Limit: l, Used: len(inside)}
		if len(inside) >= l.Max {
			// Room opens when enough of the oldest attempts have aged out to leave Max-1 inside.
			pivot := inside[len(inside)-l.Max]
			r.RetryAfter = pivot.Add(l.Window).Sub(now)
			if r.RetryAfter <= 0 {
				r.RetryAfter = time.Nanosecond // cannot happen for an event inside the window; never report "free"
			}
		}
		readings[i] = r
	}
	return readings
}
