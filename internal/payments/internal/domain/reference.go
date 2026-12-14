package domain

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// referenceAlphabet leaves out the characters people mistake for each other: 0 and O, 1 and I and L.
const referenceAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ"

// ReferenceLen is the length of a payment reference: "AP" and six characters, for example AP7K3QX2.
const ReferenceLen = 8

var referencePattern = regexp.MustCompile(`^AP[2-9A-HJKMNP-Z]{6}$`)

// ValidReference reports whether s has the shape NewReference makes.
func ValidReference(s string) bool { return referencePattern.MatchString(s) }

// NewReference makes a short code for a payment, read from r (crypto/rand in production). It is for
// humans and bank statements; it is never a secret and is unique only within a clinic, so the caller
// asks for another when the store says it is taken.
func NewReference(r io.Reader) (string, error) {
	const n = len(referenceAlphabet)
	// Reject bytes that would bias the choice: 255 - (256 % 31) is the last usable value.
	limit := byte(256 - 256%n)
	out := make([]byte, 0, ReferenceLen)
	out = append(out, 'A', 'P')
	buf := make([]byte, 16)
	for len(out) < ReferenceLen {
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", fmt.Errorf("payments: make a reference: %w", err)
		}
		for _, b := range buf {
			if b >= limit {
				continue
			}
			out = append(out, referenceAlphabet[int(b)%n])
			if len(out) == ReferenceLen {
				break
			}
		}
	}
	return string(out), nil
}

var receiptCodePattern = regexp.MustCompile(`^[A-Z0-9]{3,8}$`)

// ValidReceiptCode reports whether s may be the clinic's code in its receipt numbers.
func ValidReceiptCode(s string) bool { return receiptCodePattern.MatchString(s) }

// DefaultReceiptCode is the clinic's code until its settings say otherwise: a letter and the last four
// hex digits of its id (the random end of it: the start of an id is its time), so two clinics seldom share
// one and every clinic has one from its first receipt.
func DefaultReceiptCode(clinic ids.ID) string {
	s := strings.ToUpper(clinic.String())
	return "C" + s[len(s)-4:]
}

// eat is East Africa Time. Kenya has no daylight saving, so a fixed offset is exact, and it needs no
// time zone database on the machine.
var eat = time.FixedZone("EAT", 3*60*60)

// ReceiptNumber formats a receipt's number: AP, the clinic's code, the year in Kenya and a six-digit
// serial, for example AP-NBO01-2026-000123. Numbers are gapless per clinic (decision PM6): the serial
// comes from a counter row locked inside the confirming transaction, so a rollback gives it back.
func ReceiptNumber(code string, issued time.Time, serial int64) string {
	return fmt.Sprintf("AP-%s-%04d-%06d", code, issued.In(eat).Year(), serial)
}

// Receipt is the numbered proof of a confirmed payment. The PDF is rendered later by the Documents worker.
type Receipt struct {
	ID        ids.ID
	PaymentID ids.ID
	ClinicID  ids.ID
	Number    string
	IssuedAt  time.Time
}
