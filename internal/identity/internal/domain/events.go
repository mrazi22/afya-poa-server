package domain

import "time"

// The payloads of the events patient sign-in raises. They carry numbers, names of limits and times,
// never a phone number, an address or a clinic's name: the outbox is read across clinics (ADR 0003).

// CodeBudgetThreshold is raised when a clinic has used 80 percent of the codes its patients can
// use in a day, and again when they are used up and new patients are turned away (ID3, UX-P2-7).
// Percent is 80 or 100. Limit is the number the percentages are of: the day's budget less the share
// held back for patients with a booking.
type CodeBudgetThreshold struct {
	Percent int    `json:"percent"`
	Day     string `json:"day"` // the Nairobi day, for example 2026-12-10
	Used    int    `json:"used"`
	Limit   int    `json:"limit"`
}

// DOBLocked is raised when five wrong dates of birth in an hour have paused the lookup for a phone,
// so the clinic's admin can be told (IF2). It names no phone: the admin hears that it happened.
type DOBLocked struct {
	At time.Time `json:"at"`
}

// AuthAnomaly is raised for a signal of pumping or brute force: the first time in an hour that a
// network address, a clinic's daily budget or a phone's date-of-birth tries run out. Signal is the
// name of the limit.
type AuthAnomaly struct {
	Signal string    `json:"signal"`
	At     time.Time `json:"at"`
}
