package domain

import (
	"crypto/sha256"
	"errors"
	"time"
)

// A CodeBudget is how many codes a clinic may have sent in one day, which is what stands between a
// pumping attack and the clinic's SMS credit (design decision ID3). A share of it is held back for
// patients who have a booking, so that an attack on the general share cannot lock out a patient
// whose call is in an hour (UX-P2-7).
type CodeBudget struct {
	// Daily is the most codes sent for the clinic in one day (Nairobi time).
	Daily int
	// ReservedPercent is the share of Daily that only patients with an open consult or an
	// appointment in the next 24 hours may use. The design says about 20 percent, to confirm.
	ReservedPercent int
}

// DefaultCodeBudget is what a clinic has until someone sets another. The numbers are proposals to
// tune with the pilot clinic's real volume.
var DefaultCodeBudget = CodeBudget{Daily: 200, ReservedPercent: 20}

// ErrBadBudget is returned for a budget that cannot work.
var ErrBadBudget = errors.New("identity: a code budget needs a daily number of at least one and a reserved share from 0 to 50 percent")

// Validate reports whether the budget makes sense.
func (b CodeBudget) Validate() error {
	if b.Daily < 1 || b.ReservedPercent < 0 || b.ReservedPercent > 50 {
		return ErrBadBudget
	}
	return nil
}

// Reserved is how many of the day's codes are held back for patients with a booking.
func (b CodeBudget) Reserved() int { return b.Daily * b.ReservedPercent / 100 }

// GeneralMax is how many codes the day may hold before a patient with no booking is turned away.
// It is at least one, so a tiny budget never locks everyone out.
func (b CodeBudget) GeneralMax() int { return max(b.Daily-b.Reserved(), 1) }

// AlertAt is the number of codes at which the clinic is told it has used 80 percent of what its
// patients can use. The percentages are of GeneralMax, because that is the number that matters to
// the admin: when it is reached, patients without a booking are turned away. It is never more than
// GeneralMax.
func (b CodeBudget) AlertAt() int { return (b.GeneralMax()*80 + 99) / 100 }

// eastAfrica is Nairobi time. A fixed zone because Kenya has no daylight saving, and because it
// avoids needing the time zone database on the server.
var eastAfrica = time.FixedZone("EAT", 3*60*60)

// BudgetDay names the day a budget counts in, so that "try again tomorrow" is true: the count
// starts again at midnight in Nairobi.
func BudgetDay(t time.Time) string { return t.In(eastAfrica).Format("2006-01-02") }

// LeadingZeroBits counts the zero bits at the start of sum.
func LeadingZeroBits(sum [sha256.Size]byte) int {
	n := 0
	for _, b := range sum {
		if b == 0 {
			n += 8
			continue
		}
		for mask := byte(0x80); mask != 0 && b&mask == 0; mask >>= 1 {
			n++
		}
		break
	}
	return n
}

// SolvesWork reports whether solution is an answer to the proof-of-work challenge token: the
// SHA-256 of token, a colon and the solution begins with at least bits zero bits. Finding one takes
// about 2^bits tries; checking one takes a single hash. The browser runs the search, so a script that
// asks for codes in bulk pays for each one (UX-P2-6).
func SolvesWork(token, solution string, bits int) bool {
	if bits < 1 || solution == "" || len(solution) > 32 {
		return false
	}
	return LeadingZeroBits(sha256.Sum256([]byte(token+":"+solution))) >= bits
}
