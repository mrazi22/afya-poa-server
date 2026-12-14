package domain

import (
	"regexp"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// Method is how an attempt tries to pay.
type Method string

// The four methods (design section 5). WAIVED is the attempt of a consult with nothing to pay.
const (
	MpesaSTK     Method = "MPESA_STK"
	MpesaPaybill Method = "MPESA_PAYBILL_MANUAL"
	BankPaybill  Method = "BANK_PAYBILL_MANUAL"
	Waived       Method = "WAIVED"
)

// Valid reports whether m is one of the four.
func (m Method) Valid() bool {
	switch m {
	case MpesaSTK, MpesaPaybill, BankPaybill, Waived:
		return true
	}
	return false
}

// Manual reports whether the patient types a code and the clinic's admin decides.
func (m Method) Manual() bool { return m == MpesaPaybill || m == BankPaybill }

// AttemptStatus is where an attempt is (design diagram D2).
type AttemptStatus string

// The nine states of an attempt. SUCCEEDED, FAILED, REJECTED, DUPLICATE and CANCELLED are final.
const (
	AttemptCreated    AttemptStatus = "CREATED"
	AttemptSent       AttemptStatus = "SENT"
	AttemptUnresolved AttemptStatus = "UNRESOLVED"
	AttemptInReview   AttemptStatus = "IN_REVIEW"
	AttemptSucceeded  AttemptStatus = "SUCCEEDED"
	AttemptFailed     AttemptStatus = "FAILED"
	AttemptRejected   AttemptStatus = "REJECTED"
	AttemptDuplicate  AttemptStatus = "DUPLICATE"
	AttemptCancelled  AttemptStatus = "CANCELLED"
)

// Valid reports whether s is one of the nine.
func (s AttemptStatus) Valid() bool {
	switch s {
	case AttemptCreated, AttemptSent, AttemptUnresolved, AttemptInReview, AttemptSucceeded,
		AttemptFailed, AttemptRejected, AttemptDuplicate, AttemptCancelled:
		return true
	}
	return false
}

// Final reports whether nothing moves an attempt out of this state.
func (s AttemptStatus) Final() bool {
	switch s {
	case AttemptSucceeded, AttemptFailed, AttemptRejected, AttemptDuplicate, AttemptCancelled:
		return true
	}
	return false
}

// Attempt is one try to pay a payment. A payment may have several, but only one can succeed.
type Attempt struct {
	ID         ids.ID
	PaymentID  ids.ID
	ClinicID   ids.ID
	Method     Method
	Status     AttemptStatus
	Amount     money.Money // what the attempt asked for, or what the patient says they paid
	Code       string      // the M-Pesa code; empty while "code pending"
	Key        string      // the caller's idempotency key
	DecidedBy  ids.ID      // the admin who confirmed or rejected; zero for the system
	DecidedAt  *time.Time
	Reason     string // why a rejection or a failure
	Version    int
	CreatedAt  time.Time
	UpdatedAt  time.Time
	ProviderID string // Daraja's CheckoutRequestID, for a prompt
}

// CanMoveTo reports whether the attempt may go to next, by the table of design section 4.3 and the
// method it was made with: only a prompt is SENT or UNRESOLVED, only a typed code is IN_REVIEW or
// REJECTED, and a waiver goes straight to SUCCEEDED. Moving to the state it is already in is not a move.
func (a Attempt) CanMoveTo(next AttemptStatus) bool {
	if !next.Valid() || a.Status.Final() {
		return false
	}
	switch a.Method {
	case Waived:
		return a.Status == AttemptCreated && (next == AttemptSucceeded || next == AttemptCancelled)
	case MpesaSTK:
		switch a.Status {
		case AttemptCreated:
			return next == AttemptSent || next == AttemptFailed || next == AttemptCancelled
		case AttemptSent:
			return next == AttemptSucceeded || next == AttemptFailed || next == AttemptUnresolved ||
				next == AttemptDuplicate || next == AttemptCancelled
		case AttemptUnresolved:
			return next == AttemptSucceeded || next == AttemptFailed || next == AttemptDuplicate
		}
	case MpesaPaybill, BankPaybill:
		switch a.Status {
		case AttemptCreated:
			return next == AttemptInReview || next == AttemptCancelled
		case AttemptInReview:
			return next == AttemptSucceeded || next == AttemptRejected || next == AttemptDuplicate || next == AttemptCancelled
		}
	}
	return false
}

// CanSucceed reports whether a success may be applied to the attempt now, by any route: the verified
// prompt, an admin's confirmation, the automatic check of a typed code, or a waiver. A prompt must have
// been sent first and a typed code must be in review; success is also possible from UNRESOLVED, when
// proof arrives late. A payment already confirmed takes the same states into DUPLICATE.
func (a Attempt) CanSucceed() bool { return a.CanMoveTo(AttemptSucceeded) }

// mpesaCode is the shape of an M-Pesa transaction code: ten letters and digits, upper case.
var mpesaCode = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// NormalizeCode upper-cases a typed code, removes the spaces around it, and refuses anything that is
// not the shape of an M-Pesa code. The same rule is a CHECK in the database.
func NormalizeCode(s string) (string, error) {
	c := strings.ToUpper(strings.TrimSpace(s))
	if !mpesaCode.MatchString(c) {
		return "", ErrBadCode
	}
	return c, nil
}
