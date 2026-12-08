package domain

import (
	"errors"
	"fmt"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// Limits on an entry's free text and lists.
const (
	// MaxReasonRunes is the longest reason, in characters. The database enforces it too.
	MaxReasonRunes = 200
	// maxDigitsInReason is the most digits a reason may hold: a phone number, an ID number or a
	// card number has more, a ticket number or a count does not.
	maxDigitsInReason = 6
)

// Subject is what an action was done to: a kind and an id, never a name.
type Subject struct {
	Kind string
	ID   ids.ID
}

// IsZero reports whether there is no subject.
func (s Subject) IsZero() bool { return s.Kind == "" && s.ID.IsZero() }

// Entry is what a module hands to Record. Who did it, in which clinic, in which request and when
// are not here: they come from the verified context, so a module cannot forge them.
type Entry struct {
	Action   ActionKey
	Subject  Subject
	Reason   string   // only where the catalogue requires one
	Sections []string // for a patient page: which parts were shown, as catalogue codes
}

// Errors returned when an entry breaks the catalogue's rules. They wrap nothing sensitive: they
// name the rule, never the content.
var (
	ErrUnknownAction      = errors.New("audit: the action is not in the catalogue")
	ErrReasonRequired     = errors.New("audit: this action needs a reason")
	ErrReasonNotAllowed   = errors.New("audit: this action does not take a reason")
	ErrReasonTooLong      = errors.New("audit: the reason is too long")
	ErrReasonPersonalData = errors.New("audit: the reason looks like it holds a contact detail or a number; a reason must not hold personal or health information")
	ErrSubjectRequired    = errors.New("audit: this action needs a subject")
	ErrSubjectNotAllowed  = errors.New("audit: this action does not take that subject")
	ErrSectionNotAllowed  = errors.New("audit: this action does not take that section")
)

// Check reports whether e follows d's rules: the reason, the subject and the sections.
func (d Def) Check(e Entry) error {
	if err := d.checkReason(e.Reason); err != nil {
		return err
	}
	switch {
	case e.Subject.IsZero():
		if d.SubjectRequired {
			return ErrSubjectRequired
		}
	case e.Subject.ID.IsZero() || !slices.Contains(d.Subjects, e.Subject.Kind):
		return fmt.Errorf("%w (kind %q)", ErrSubjectNotAllowed, e.Subject.Kind)
	}
	seen := map[string]bool{}
	for _, s := range e.Sections {
		if !slices.Contains(d.Sections, s) || seen[s] {
			return fmt.Errorf("%w (section %q)", ErrSectionNotAllowed, s)
		}
		seen[s] = true
	}
	return nil
}

func (d Def) checkReason(reason string) error {
	switch {
	case reason == "" && d.Reason == ReasonRequired:
		return ErrReasonRequired
	case reason == "":
		return nil
	case d.Reason != ReasonRequired:
		return ErrReasonNotAllowed
	case utf8.RuneCountInString(reason) > MaxReasonRunes:
		return ErrReasonTooLong
	case looksPersonal(reason):
		return ErrReasonPersonalData
	}
	return nil
}

// looksPersonal is the cheap guard on the one place free text can arrive: it refuses anything with
// an at sign (an email address) or more than a few digits (a phone, ID or card number). It cannot
// find a name, which is why the reason field also carries a warning in the screens that fill it.
func looksPersonal(s string) bool {
	digits := 0
	for _, r := range s {
		switch {
		case r == '@':
			return true
		case unicode.IsDigit(r):
			digits++
		}
	}
	return digits > maxDigitsInReason
}
