package domain

import (
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// RefundStatus is where a refund is. A refund is a record that money is owed back; in v1 the clinic
// returns it outside the app and enters the reference (decision PM5). It never edits the payment.
type RefundStatus string

// The four states of a refund (design diagram D3).
const (
	RefundRequested RefundStatus = "REQUESTED"
	RefundApproved  RefundStatus = "APPROVED"
	RefundPaidOut   RefundStatus = "PAID_OUT"
	RefundRejected  RefundStatus = "REJECTED"
)

// RefundReason is why money is owed back.
type RefundReason string

// The six reasons the design allows (decisions Q8, Q34, Q44, P1).
const (
	ReasonDoctorCancel   RefundReason = "DOCTOR_CANCEL"
	ReasonTechFailure    RefundReason = "TECH_FAILURE"
	ReasonDuplicate      RefundReason = "DUPLICATE"
	ReasonOverpayment    RefundReason = "OVERPAYMENT"
	ReasonDoctorNoReview RefundReason = "DOCTOR_NO_REVIEW"
	ReasonFeeCredit      RefundReason = "FEE_CREDIT"
)

// CanMoveTo reports whether a refund may go from s to next.
func (s RefundStatus) CanMoveTo(next RefundStatus) bool {
	switch s {
	case RefundRequested:
		return next == RefundApproved || next == RefundRejected
	case RefundApproved:
		return next == RefundPaidOut
	}
	return false
}

// Live reports whether a refund still counts against what was paid: it is wanted, agreed or done.
func (s RefundStatus) Live() bool { return s != RefundRejected }

// Refund is a record that money is owed back on a confirmed payment.
type Refund struct {
	ID          ids.ID
	PaymentID   ids.ID
	ClinicID    ids.ID
	AttemptID   ids.ID // the duplicate attempt this refund returns; zero for the other reasons
	Amount      money.Money
	Reason      RefundReason
	Status      RefundStatus
	RequestedBy string // "system" or "admin:<id>"
	CreatedAt   time.Time
}

// CheckRefundLimit enforces "total refunds cannot exceed what was paid": live is what the payment's
// other live refunds already add up to (not counting duplicates, which return money that was never
// counted as paid), and asking is the new one. Call it under the payment's row lock.
func CheckRefundLimit(paid, live, asking money.Money) error {
	total, err := live.Add(asking)
	if err != nil {
		return err
	}
	c, err := total.Cmp(paid)
	if err != nil {
		return err
	}
	if c > 0 {
		return ErrRefundTooLarge
	}
	return nil
}
