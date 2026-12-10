package domain

import (
	"errors"
	"regexp"
	"strings"
)

// A Slug is a clinic's public address: afyapoa.co.ke/c/{slug}. It is chosen at creation and never
// changes or comes back (TC14), so it is checked hard and in one place.
type Slug string

// Errors from ParseSlug and the stores.
var (
	ErrSlugInvalid  = errors.New("tenancy: the address must be 3 to 41 lowercase letters, digits or hyphens, starting with a letter or digit")
	ErrSlugReserved = errors.New("tenancy: that address is reserved by the platform")
	ErrSlugTaken    = errors.New("tenancy: that address belongs to another clinic, or did once")
)

// slugPattern is the same rule the database checks (tenancy.clinic's CHECK), so a slug that passes
// here is never refused there for its shape.
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,40}$`)

// ParseSlug returns s as a Slug, or ErrSlugInvalid. It does not change case: "Mercy" is not a slug.
// Whether a word is reserved or taken is for the store to say, because that list is data.
func ParseSlug(s string) (Slug, error) {
	if !slugPattern.MatchString(s) {
		return "", ErrSlugInvalid
	}
	return Slug(s), nil
}

// ParseRequestedSlug is for the address in a patient's link: it ignores case and surrounding
// spaces, because a link typed or copied by hand should still arrive, and returns false for
// anything that cannot be a clinic's address.
func ParseRequestedSlug(s string) (Slug, bool) {
	slug, err := ParseSlug(strings.ToLower(strings.TrimSpace(s)))
	return slug, err == nil
}

// String returns the slug as text.
func (s Slug) String() string { return string(s) }
