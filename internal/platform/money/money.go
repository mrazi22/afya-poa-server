package money

import (
	"errors"
	"math"
	"strconv"
	"strings"
)

// Currency is an ISO 4217 code. Only KES exists in v1.
type Currency string

// KES is the Kenyan shilling.
const KES Currency = "KES"

// minorPerShilling: the minor unit of KES is the cent.
const minorPerShilling = 100

var (
	ErrUnknownCurrency   = errors.New("money: unknown currency")
	ErrCurrencyMismatch  = errors.New("money: currencies differ")
	ErrNegative          = errors.New("money: amount would be negative")
	ErrOverflow          = errors.New("money: amount too large")
	ErrNotWholeShillings = errors.New("money: not a whole number of shillings")
	ErrInvalid           = errors.New("money: not a valid amount")
)

// Money is a non-negative amount: an integer number of minor units (cents) and a currency code.
// There is no floating point anywhere in this package. The zero value has no currency and every
// operation on it fails; build amounts with New, Shillings or ParseKES.
//
// Money is comparable, so a == b means the same amount in the same currency.
//
// Refunds are separate records and never negative amounts: Sub refuses to go below zero.
type Money struct {
	minor    int64
	currency Currency
}

func known(c Currency) bool { return c == KES }

// New returns an amount of minor units (cents for KES).
func New(minor int64, c Currency) (Money, error) {
	if !known(c) {
		return Money{}, ErrUnknownCurrency
	}
	if minor < 0 {
		return Money{}, ErrNegative
	}
	return Money{minor: minor, currency: c}, nil
}

// Shillings returns n whole Kenyan shillings.
func Shillings(n int64) (Money, error) {
	if n < 0 {
		return Money{}, ErrNegative
	}
	if n > math.MaxInt64/minorPerShilling {
		return Money{}, ErrOverflow
	}
	return Money{minor: n * minorPerShilling, currency: KES}, nil
}

// ParseKES reads a plain decimal amount of shillings such as "1500", "1500.5" or "1500.50".
// It accepts digits and at most two decimals only: no sign, no thousands separators, no spaces,
// no exponent. It never goes through floating point.
func ParseKES(s string) (Money, error) {
	whole, frac, hasDot := strings.Cut(s, ".")
	if !allDigits(whole) || (hasDot && (len(frac) == 0 || len(frac) > 2 || !allDigits(frac))) {
		return Money{}, ErrInvalid
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return Money{}, ErrOverflow
		}
		return Money{}, ErrInvalid
	}
	var cents int64
	if hasDot {
		cents, _ = strconv.ParseInt(frac, 10, 64)
		if len(frac) == 1 {
			cents *= 10
		}
	}
	if w > (math.MaxInt64-cents)/minorPerShilling {
		return Money{}, ErrOverflow
	}
	return Money{minor: w*minorPerShilling + cents, currency: KES}, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Minor is the amount in minor units. Store this, with Currency, in the database.
func (m Money) Minor() int64 { return m.minor }

// Currency is the currency code.
func (m Money) Currency() Currency { return m.currency }

// IsZero reports whether the amount is zero.
func (m Money) IsZero() bool { return m.minor == 0 }

// WholeShillings reports whether the amount has no cents. M-Pesa takes whole shillings only, so
// a clinic's fee must pass this (decision PM3).
func (m Money) WholeShillings() bool { return m.minor%minorPerShilling == 0 }

// Shillings returns the number of whole shillings, or ErrNotWholeShillings if there are cents.
func (m Money) Shillings() (int64, error) {
	if !m.WholeShillings() {
		return 0, ErrNotWholeShillings
	}
	return m.minor / minorPerShilling, nil
}

func (m Money) same(o Money) error {
	if !known(m.currency) || !known(o.currency) {
		return ErrUnknownCurrency
	}
	if m.currency != o.currency {
		return ErrCurrencyMismatch
	}
	return nil
}

// Add returns m + o. Confirmed payment amounts add up (decision PM4).
func (m Money) Add(o Money) (Money, error) {
	if err := m.same(o); err != nil {
		return Money{}, err
	}
	if m.minor > math.MaxInt64-o.minor {
		return Money{}, ErrOverflow
	}
	return Money{minor: m.minor + o.minor, currency: m.currency}, nil
}

// Sub returns m - o, or ErrNegative if o is larger. To find an overpayment, compare first with
// Cmp and subtract the smaller from the larger.
func (m Money) Sub(o Money) (Money, error) {
	if err := m.same(o); err != nil {
		return Money{}, err
	}
	if o.minor > m.minor {
		return Money{}, ErrNegative
	}
	return Money{minor: m.minor - o.minor, currency: m.currency}, nil
}

// Cmp returns -1, 0 or +1 as m is less than, equal to or greater than o.
func (m Money) Cmp(o Money) (int, error) {
	if err := m.same(o); err != nil {
		return 0, err
	}
	switch {
	case m.minor < o.minor:
		return -1, nil
	case m.minor > o.minor:
		return 1, nil
	}
	return 0, nil
}

// Decimal returns the amount as plain decimal shillings with two decimals, for example
// "1500.00" or "1500.50". ParseKES reads it back exactly.
func (m Money) Decimal() string {
	cents := m.minor % minorPerShilling
	return strconv.FormatInt(m.minor/minorPerShilling, 10) + "." + twoDigits(cents)
}

// String is for people: "KES 1,500", or "KES 1,500.50" when there are cents.
func (m Money) String() string {
	out := string(m.currency) + " " + group(strconv.FormatInt(m.minor/minorPerShilling, 10))
	if cents := m.minor % minorPerShilling; cents != 0 {
		out += "." + twoDigits(cents)
	}
	return out
}

func twoDigits(n int64) string {
	if n < 10 {
		return "0" + strconv.FormatInt(n, 10)
	}
	return strconv.FormatInt(n, 10)
}

// group inserts a comma every three digits: "1500000" becomes "1,500,000".
func group(digits string) string {
	if len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	lead := len(digits) % 3
	if lead > 0 {
		b.WriteString(digits[:lead])
	}
	for i := lead; i < len(digits); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}
