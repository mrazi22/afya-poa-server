package domain

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode"

	// The time zone database travels with the program, so a clinic's zone is checked the same on a
	// developer's Windows machine, in CI and on the server.
	_ "time/tzdata"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// NewClinic is what the operator gives when creating a clinic.
type NewClinic struct {
	// ID is chosen by the caller (the console form makes one when it opens), so pressing Create twice
	// makes one clinic: the second press finds the first and carries on from where it stopped.
	ID           ids.ID
	Slug         string
	Kind         Kind
	LegalName    string
	DisplayName  string
	Country      string // empty means KE
	Timezone     string // empty means Africa/Nairobi
	PublicPhone  string // optional
	ContactEmail string // optional
	OwnerEmail   string // who is invited as the clinic's owner
	Address      string // optional
	FacilityReg  string // optional
	TaxPIN       string // optional
}

// A Clinic is a clinic as the registry holds it.
type Clinic struct {
	ID           ids.ID
	Slug         Slug
	Kind         Kind
	Status       Status
	Reason       Reason
	LegalName    string
	DisplayName  string
	Country      string
	Timezone     string
	PublicPhone  string
	ContactEmail string
	OwnerEmail   string
	Address      string
	FacilityReg  string
	TaxPIN       string
	CreatedAt    time.Time
}

// A FieldError says which field of a form is wrong and why, in words the operator can act on.
type FieldError struct {
	Field  string
	Reason string
}

func (e FieldError) Error() string { return e.Field + ": " + e.Reason }

// ErrInvalid wraps every FieldError, so a caller can test errors.Is(err, ErrInvalid) and then read
// the fields with errors.As.
var ErrInvalid = errors.New("tenancy: the clinic's details are not valid")

// ValidationError lists everything that is wrong with a form at once, not one problem per attempt.
type ValidationError struct{ Fields []FieldError }

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		parts[i] = f.Error()
	}
	return ErrInvalid.Error() + ": " + strings.Join(parts, "; ")
}

// Is makes errors.Is(err, ErrInvalid) true.
func (e *ValidationError) Is(target error) bool { return target == ErrInvalid }

// New checks what the operator typed and returns the clinic to be created, PENDING_SETUP. Every
// problem is reported, so the form can show them together.
func (n NewClinic) New(now time.Time) (Clinic, error) {
	var problems []FieldError
	bad := func(field, reason string) { problems = append(problems, FieldError{field, reason}) }

	c := Clinic{ID: n.ID, Kind: n.Kind, Status: PendingSetup, CreatedAt: now.UTC()}
	if n.ID.IsZero() {
		bad("id", "is required")
	}
	if slug, err := ParseSlug(n.Slug); err != nil {
		bad("slug", err.Error())
	} else {
		c.Slug = slug
	}
	if !n.Kind.Valid() {
		bad("kind", "must be REAL or DEMO")
	}

	c.LegalName = text("legal_name", n.LegalName, 200, true, bad)
	c.DisplayName = text("display_name", n.DisplayName, 100, true, bad)
	c.Address = text("address", n.Address, 500, false, bad)
	c.FacilityReg = text("facility_reg_no", n.FacilityReg, 100, false, bad)
	c.TaxPIN = text("tax_pin", n.TaxPIN, 50, false, bad)

	c.Country = strings.ToUpper(strings.TrimSpace(n.Country))
	if c.Country == "" {
		c.Country = "KE"
	}
	if len(c.Country) != 2 || c.Country[0] < 'A' || c.Country[0] > 'Z' || c.Country[1] < 'A' || c.Country[1] > 'Z' {
		bad("country", "must be a two-letter country code such as KE")
	}
	c.Timezone = strings.TrimSpace(n.Timezone)
	if c.Timezone == "" {
		c.Timezone = "Africa/Nairobi"
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil || c.Timezone == "Local" {
		bad("timezone", "is not a time zone name such as Africa/Nairobi")
	}

	if strings.TrimSpace(n.PublicPhone) != "" {
		phone, err := NormalizePhone(n.PublicPhone, c.Country)
		if err != nil {
			bad("public_phone", err.Error())
		}
		c.PublicPhone = phone
	}
	c.ContactEmail = optionalEmail("contact_email", n.ContactEmail, bad)
	c.OwnerEmail = optionalEmail("owner_email", n.OwnerEmail, bad)
	if c.OwnerEmail == "" {
		bad("owner_email", "is required: the owner is invited from it")
	}

	if len(problems) > 0 {
		return Clinic{}, &ValidationError{Fields: problems}
	}
	return c, nil
}

// text trims s and checks its length and that it holds no control characters (a name with a
// newline in it would break a message or a page header).
func text(field, s string, max int, required bool, bad func(field, reason string)) string {
	s = strings.TrimSpace(s)
	switch {
	case s == "" && required:
		bad(field, "is required")
	case len([]rune(s)) > max:
		bad(field, fmt.Sprintf("must be at most %d characters", max))
	case strings.IndexFunc(s, unicode.IsControl) >= 0:
		bad(field, "must not contain control characters")
	}
	return s
}

func optionalEmail(field, s string, bad func(field, reason string)) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s || len(s) > 254 || strings.ContainsAny(s, " ,;<>") {
		bad(field, "must be an email address such as name@example.com")
		return ""
	}
	return strings.ToLower(s)
}
