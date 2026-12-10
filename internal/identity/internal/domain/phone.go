package domain

import "strings"

// A Phone is a Kenyan mobile number in its one canonical form, +254 followed by nine digits.
// Everything that hashes, limits or looks up a phone does so on this form, so that 0712 345 678,
// +254712345678 and 254-712-345-678 are the same person and cannot be used to slip past a limit
// (design section 6.4: numbers are normalised before anything else).
type Phone string

const (
	countryCode    = "254"
	subscriberSize = 9 // digits after the country code
	maxRawPhone    = 24
)

// NormalisePhone reads a Kenyan mobile number as people write it and returns it in canonical form.
// It accepts a leading +254, 254, 00254, 0 or nothing, then nine digits starting with 7 or 1 (the
// mobile ranges; landlines start 2 to 6 and are refused), with spaces, hyphens, dots and
// parentheses between them. It returns false for anything else, including letters and non-ASCII
// digits, without saying why: the caller gives one neutral answer for every refusal.
func NormalisePhone(raw string) (Phone, bool) {
	if raw == "" || len(raw) > maxRawPhone {
		return "", false
	}
	var digits strings.Builder
	for i, r := range raw {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == '+' && i == 0:
			// only as the first character
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
			// punctuation people put between groups
		default:
			return "", false
		}
	}
	d := digits.String()
	switch {
	case strings.HasPrefix(d, "00"+countryCode):
		d = d[2+len(countryCode):]
	case strings.HasPrefix(d, countryCode) && len(d) == len(countryCode)+subscriberSize:
		d = d[len(countryCode):]
	case strings.HasPrefix(d, "0"):
		d = d[1:]
	}
	if len(d) != subscriberSize || (d[0] != '7' && d[0] != '1') {
		return "", false
	}
	return Phone("+" + countryCode + d), true
}

// String returns the number in +254 form.
func (p Phone) String() string { return string(p) }
