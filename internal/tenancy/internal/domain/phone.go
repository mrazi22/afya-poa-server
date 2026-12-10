package domain

import (
	"errors"
	"strings"
)

// ErrPhoneInvalid is returned for a public phone number that cannot be made into one.
var ErrPhoneInvalid = errors.New("tenancy: the phone number must be international (+254...) or a Kenyan number starting with 0")

// NormalizePhone returns a clinic's public phone number as +<country code><number>, the form the
// database accepts and messages print. It strips spaces, dashes, dots and brackets, and for a Kenyan
// clinic accepts the national form (0722 000 000, 020 123 4567) and "254..." as well.
func NormalizePhone(raw, country string) (string, error) {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && b.Len() == 0:
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
		default:
			return "", ErrPhoneInvalid
		}
	}
	s := b.String()
	switch {
	case strings.HasPrefix(s, "00"):
		s = "+" + s[2:]
	case strings.HasPrefix(s, "+"):
	case country == "KE" && strings.HasPrefix(s, "0") && len(s) == 10:
		s = "+254" + s[1:]
	case country == "KE" && strings.HasPrefix(s, "254") && len(s) == 12:
		s = "+" + s
	default:
		return "", ErrPhoneInvalid
	}
	digits := s[1:]
	if len(digits) < 8 || len(digits) > 15 || digits[0] == '0' {
		return "", ErrPhoneInvalid
	}
	if strings.HasPrefix(digits, "254") && len(digits) != 12 {
		return "", ErrPhoneInvalid
	}
	return s, nil
}
