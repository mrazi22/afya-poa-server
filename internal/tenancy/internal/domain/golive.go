package domain

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// This file is Tenancy S3: what a clinic needs before it opens. A module says what it needs through a
// readiness check, the operator records what only a person can confirm as a manual item, and the real-data
// gate says whether any real clinic may open at all. Going live needs all three (design 6.2, TC4, TC5).

// A CheckStatus is a module's answer to one thing a clinic needs.
type CheckStatus string

// The statuses. UNKNOWN is what a check that could not be run is: it blocks, because an error is never
// read as ready.
const (
	CheckPass    CheckStatus = "PASS"
	CheckFail    CheckStatus = "FAIL"
	CheckUnknown CheckStatus = "UNKNOWN"
)

// Valid reports whether s is one of the statuses.
func (s CheckStatus) Valid() bool { return s == CheckPass || s == CheckFail || s == CheckUnknown }

// A Check is one thing a module needs before a clinic opens.
type Check struct {
	// Module is the module that answered. Tenancy sets it, so a module cannot answer for another.
	Module string
	// Key names the check inside its module, for example owner_joined.
	Key    string
	Title  string
	Detail string
	// FixLink is where the clinic's admin goes to put it right; empty when only the platform can.
	FixLink string
	// Required checks block go-live; advisory ones are shown and block nothing.
	Required bool
	Status   CheckStatus
}

// Blocks reports whether this check stops the clinic opening: it is required and not a pass.
func (c Check) Blocks() bool { return c.Required && c.Status != CheckPass }

var keyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,40}$`)

// Limits on what a module may put in a check, so one that misbehaves cannot fill the console's page.
const (
	maxTitle  = 120
	maxDetail = 300
	maxLink   = 200
)

// CleanCheck makes a module's check fit to show: the module is the one that answered, text is trimmed
// without control characters and cut, a status Tenancy does not know and a key that is not a plain word
// make it UNKNOWN (a required check stays required, so nothing slips through).
func CleanCheck(module string, c Check) Check {
	c.Module = module
	c.Title, c.Detail, c.FixLink = clip(c.Title, maxTitle), clip(c.Detail, maxDetail), clip(c.FixLink, maxLink)
	if !insidePlatform(c.FixLink) {
		c.FixLink = ""
	}
	if !c.Status.Valid() || !keyPattern.MatchString(c.Key) {
		c.Status = CheckUnknown
	}
	if c.Title == "" {
		c.Title = c.Key
	}
	return c
}

// insidePlatform reports whether link is a path of this site: it starts with one slash, and not two (a
// protocol-relative address) or a slash and a backslash (which browsers read the same way).
func insidePlatform(link string) bool {
	return strings.HasPrefix(link, "/") && !strings.HasPrefix(link, "//") && !strings.HasPrefix(link, `/\`) && !strings.ContainsAny(link, " \t")
}

// clip trims s, drops control characters and cuts it to max runes.
func clip(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return strings.TrimSpace(s)
}

// A ManualItem is something only the operator can confirm, recorded with a note and evidence (TC4).
type ManualItem struct {
	Key   string
	Title string
	// RealOnly items are legal or commercial and do not apply to a demo clinic, which holds synthetic
	// data only, has no invoices and takes no real payment.
	RealOnly bool
}

// ManualItems are the manual items, in the order the console lists them. The clinic's public phone is
// here and not a module's check because the operator confirms it (UX-P2-13).
var ManualItems = []ManualItem{
	{Key: "processor_agreement", Title: "Processor agreement signed", RealOnly: true},
	{Key: "consent_text", Title: "Consent text version assigned", RealOnly: true},
	{Key: "facility_registration", Title: "Facility registration checked", RealOnly: true},
	{Key: "controller_registration", Title: "The clinic's own data-controller registration recorded", RealOnly: true},
	{Key: "setup_invoice", Title: "Setup invoice paid or waived", RealOnly: true},
	{Key: "first_real_payment", Title: "First small real payment tested", RealOnly: true},
	{Key: "public_phone", Title: "Clinic public phone recorded"},
}

// ManualItemByKey finds a manual item.
func ManualItemByKey(key string) (ManualItem, bool) {
	for _, m := range ManualItems {
		if m.Key == key {
			return m, true
		}
	}
	return ManualItem{}, false
}

// Applies reports whether the item is required of a clinic of this kind.
func (m ManualItem) Applies(k Kind) bool { return !m.RealOnly || k == Real }

// A ManualCheck is what the operator recorded for one item of one clinic: that it is done, with a note
// and a reference to the evidence, or that it is not, with why. The latest record counts; every record
// is kept in the history.
type ManualCheck struct {
	Clinic ids.ID
	Key    string
	Done   bool
	Note   string
	// Evidence says where the proof is: a reference to the signed document, a registration number, a
	// receipt. The file itself is not kept here (uploads belong to a storage module that does not exist
	// yet); this is the pointer an auditor would follow.
	Evidence string
	By       ids.ID
	ByName   string // filled when read, from the operator's row
	At       time.Time
}

// Limits on a manual record.
const (
	maxNote     = 500
	maxEvidence = 300
)

// ManualInput is what the operator typed for one item.
type ManualInput struct {
	Done     bool
	Note     string
	Evidence string
}

// Clean checks the input and returns it trimmed. Marking an item done needs both a note and evidence;
// marking it not done (taking a record back) needs the note that says why. Every problem is reported.
func (in ManualInput) Clean() (ManualInput, error) {
	var problems []FieldError
	bad := func(field, reason string) { problems = append(problems, FieldError{field, reason}) }
	out := ManualInput{Done: in.Done}
	out.Note = text("note", in.Note, maxNote, true, bad)
	out.Evidence = text("evidence", in.Evidence, maxEvidence, in.Done, bad)
	if len(problems) > 0 {
		return ManualInput{}, &ValidationError{Fields: problems}
	}
	return out, nil
}

// A Blocker is one reason a clinic cannot go live yet, in words the operator can act on.
type Blocker struct {
	Source BlockerSource
	Module string // for a check
	Key    string
	Title  string
	Reason string
}

// A BlockerSource says which part of go-live a blocker comes from.
type BlockerSource string

// The sources.
const (
	BlockState  BlockerSource = "state"  // the clinic is not in setup
	BlockSetup  BlockerSource = "setup"  // its creation steps are not all done
	BlockCheck  BlockerSource = "check"  // a module's required check
	BlockManual BlockerSource = "manual" // a manual item
	BlockGate   BlockerSource = "gate"   // the real-data gate
)

// The platform setting behind the real-data gate (TC5). Only this one exists until S6 adds the others.
const SettingRealDataAllowed = "real_data_allowed"

// A Gate is the state of the real-data gate: while it is closed, no REAL clinic can go live.
type Gate struct {
	Open bool
	// Version counts the changes; 0 means it was never touched and is closed.
	Version   int
	ChangedBy ids.ID
	ChangedAt time.Time
}

// A Signoff is a person's recorded approval: who gave it, in what capacity, where the proof is and the
// day it was given. The platform's register of sign-offs against exact content versions arrives with S6;
// until then the gate keeps what the operator was shown.
type Signoff struct {
	Signer    string
	Role      string
	Reference string
	SignedOn  time.Time // a date, UTC midnight
}

// SignoffInput is a sign-off as typed.
type SignoffInput struct {
	Signer    string
	Role      string
	Reference string
	SignedOn  string // 2006-01-02
}

// Clean checks the sign-off. field names the sign-off in the problems, for example hosting_signoff.
func (in SignoffInput) Clean(field string, now time.Time, bad func(field, reason string)) Signoff {
	s := Signoff{
		Signer:    text(field+".signer", in.Signer, 120, true, bad),
		Role:      text(field+".role", in.Role, 120, true, bad),
		Reference: text(field+".reference", in.Reference, maxEvidence, true, bad),
	}
	d, err := time.Parse("2006-01-02", strings.TrimSpace(in.SignedOn))
	switch {
	case err != nil:
		bad(field+".signed_on", "is a date such as 2026-12-01")
	case d.After(now.UTC().Add(24 * time.Hour)): // a day of slack for a clock a little ahead
		bad(field+".signed_on", "cannot be in the future")
	case d.Before(now.UTC().AddDate(-2, 0, 0)):
		bad(field+".signed_on", "is more than two years old; ask for a fresh sign-off")
	default:
		s.SignedOn = d
	}
	return s
}

// A ClinicRef is a clinic named in a list, with no more than the operator needs to recognise it.
type ClinicRef struct {
	ID          ids.ID
	Slug        Slug
	DisplayName string
}

// OpenPhrase is what the operator types to open the real-data gate: it counts the clinics the change
// affects, the REAL clinics waiting to go live, so the confirmation is about this state and not a habit.
// If a clinic is created between the page loading and the press, the count differs and the press is
// refused.
func OpenPhrase(affected int) string {
	if affected == 1 {
		return "open real data for 1 clinic"
	}
	return fmt.Sprintf("open real data for %d clinics", affected)
}

// ErrConfirmation: what the operator typed does not match what was asked for.
var ErrConfirmation = errors.New("tenancy: the typed confirmation does not match")

// ClinicActivated is the payload of the event that announces a clinic going live.
type ClinicActivated struct {
	ClinicID ids.ID `json:"clinic_id"`
	Slug     string `json:"slug"`
	Kind     Kind   `json:"kind"`
	Country  string `json:"country"`
	Timezone string `json:"timezone"`
}

// EventClinicActivated is the type of that event.
const EventClinicActivated = "clinic.activated"
