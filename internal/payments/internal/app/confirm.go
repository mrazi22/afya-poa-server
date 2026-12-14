package app

import (
	"context"
	"fmt"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

// ConfirmInput is a success to apply: the money that really arrived on one attempt, and the code of it if the
// route knows it. Who confirms comes from the context.
type ConfirmInput struct {
	PaymentID ids.ID
	AttemptID ids.ID
	Amount    money.Money
	// Code is the M-Pesa code. Empty leaves the attempt's own, or none: a payment the query proved paid but whose
	// callback has not come is confirmed with the code pending (decision PM7) and filled in later.
	Code string
}

// ConfirmResult says what Confirm did.
type ConfirmResult struct {
	Outcome domain.Outcome
	// Receipt is set when the payment became confirmed and a receipt was numbered for it.
	Receipt *domain.Receipt
}

// Confirm is the one function that makes a payment real. Every route to "paid" ends here: the verified M-Pesa
// prompt, an admin's confirmation, the automatic check of a typed code. One transaction takes the payment's row
// lock (so every confirmation of one payment queues up), decides with domain.Decide, and writes the money, the
// receipt, the history, the audit entry, the events and the Consultation module's "mark paid", or none of them.
//
// It is safe to repeat: an attempt that already succeeded is a repeat and nothing happens, and fifty
// simultaneous confirmations of one payment make exactly one success.
func (s *Service) Confirm(ctx context.Context, in ConfirmInput) (ConfirmResult, error) {
	var res ConfirmResult
	err := s.inTxWithRetry(ctx, func(tx ports.Tx) error {
		var err error
		res, err = s.confirm(ctx, tx, in)
		return err
	})
	if err != nil {
		return ConfirmResult{}, err
	}
	return res, nil
}

func (s *Service) confirm(ctx context.Context, tx ports.Tx, in ConfirmInput) (ConfirmResult, error) {
	who, err := actorOf(ctx)
	if err != nil {
		return ConfirmResult{}, err
	}
	if !who.mayDecide() {
		return ConfirmResult{}, ErrNoActor
	}
	// Lock order: the payment, then the attempt, then (in IssueReceipt) the clinic's receipt counter.
	p, err := tx.PaymentForUpdate(ctx, in.PaymentID)
	if err != nil {
		return ConfirmResult{}, err
	}
	a, err := tx.AttemptForUpdate(ctx, in.AttemptID)
	if err != nil {
		return ConfirmResult{}, err
	}
	if a.PaymentID != p.ID {
		return ConfirmResult{}, ports.ErrNotFound // another payment's attempt is not this payment's
	}
	code := ""
	if in.Code != "" {
		if code, err = domain.NormalizeCode(in.Code); err != nil {
			return ConfirmResult{}, err
		}
	}
	if code != "" && a.Code != "" && code != a.Code {
		return ConfirmResult{}, domain.ErrCodeMismatch
	}

	d, err := domain.Decide(p, a, in.Amount)
	if err != nil {
		return ConfirmResult{}, err
	}
	if d.Outcome == domain.OutcomeRepeat {
		return ConfirmResult{Outcome: domain.OutcomeRepeat}, nil
	}
	now := s.now()
	np, na, err := d.Apply(p, a, code, now)
	if err != nil {
		return ConfirmResult{}, err
	}
	if !who.staff.IsZero() {
		na.DecidedBy = who.staff
		decidedAt := now
		na.DecidedAt = &decidedAt
	}
	if err := tx.SaveAttempt(ctx, &na); err != nil {
		return ConfirmResult{}, err // a reused code is ErrCodeInUse: the unique index refuses it
	}
	waived := na.Method == domain.Waived
	res := ConfirmResult{Outcome: d.Outcome}
	data := map[string]any{"amount_minor": in.Amount.Minor(), "outcome": string(d.Outcome)}
	if na.Code != "" {
		data["code"] = na.Code
	}

	switch d.Outcome {
	case domain.OutcomeDuplicate:
		// Money for a consult that is already paid: it is owed back, and the admin is told.
		refund, err := s.requestRefund(ctx, tx, np, na.ID, in.Amount, domain.ReasonDuplicate)
		if err != nil {
			return ConfirmResult{}, err
		}
		if err := tx.AddEvent(ctx, ports.Event{ClinicID: np.ClinicID, PaymentID: np.ID, AttemptID: na.ID, Type: "duplicate_detected", Actor: who.label, Data: data}); err != nil {
			return ConfirmResult{}, err
		}
		if err := s.emit(ctx, tx, np.ClinicID, domain.EventDuplicateDetected, domain.DuplicateDetectedEvent{
			PaymentID: np.ID, ConsultID: np.ConsultID, AttemptID: na.ID, RefundID: refund, AmountMinor: in.Amount.Minor(),
		}); err != nil {
			return ConfirmResult{}, err
		}
		return res, nil // the payment itself is untouched

	case domain.OutcomePartial:
		if err := tx.SavePayment(ctx, &np); err != nil {
			return ConfirmResult{}, err
		}
		if err := tx.AddEvent(ctx, ports.Event{ClinicID: np.ClinicID, PaymentID: np.ID, AttemptID: na.ID, Type: "succeeded", Actor: who.label, Data: data}); err != nil {
			return ConfirmResult{}, err
		}
		if err := s.emit(ctx, tx, np.ClinicID, domain.EventPaymentPartial, domain.PaymentPartialEvent{
			PaymentID: np.ID, ConsultID: np.ConsultID, AttemptID: na.ID, AmountPaidMinor: np.Paid.Minor(), AmountDueMinor: np.Due.Minor(),
		}); err != nil {
			return ConfirmResult{}, err
		}
		return res, nil
	}

	// Confirmed: the money covers the fee.
	if err := tx.SavePayment(ctx, &np); err != nil {
		return ConfirmResult{}, err
	}
	confirmed := domain.ConfirmedPayment{PaymentID: np.ID, ClinicID: np.ClinicID, ConsultID: np.ConsultID, Paid: np.Paid, Waived: waived, At: now}
	var receipt domain.Receipt
	if !waived { // a waiver takes no money, so there is nothing to give a receipt for
		if receipt, err = tx.IssueReceipt(ctx, np, now); err != nil {
			return ConfirmResult{}, err
		}
		confirmed.Receipt = receipt.Number
		res.Receipt = &receipt
	}
	if h := s.handler(); h != nil {
		// Consult PAID, in this transaction. If it fails, the money, the receipt and everything else roll back.
		if err := h(ctx, tx.DB(), confirmed); err != nil {
			return ConfirmResult{}, fmt.Errorf("payments: the consult could not be marked paid: %w", err)
		}
	}
	if d.Surplus.Minor() > 0 {
		if _, err := s.requestRefund(ctx, tx, np, ids.ID{}, d.Surplus, domain.ReasonOverpayment); err != nil {
			return ConfirmResult{}, err
		}
	}
	if err := tx.AddEvent(ctx, ports.Event{ClinicID: np.ClinicID, PaymentID: np.ID, AttemptID: na.ID, Type: "succeeded", Actor: who.label, Data: data}); err != nil {
		return ConfirmResult{}, err
	}
	if waived {
		err = s.Facts.PaymentWaived(ctx, tx.DB(), np.ID)
	} else {
		err = s.Facts.PaymentConfirmed(ctx, tx.DB(), np.ID)
	}
	if err != nil {
		return ConfirmResult{}, fmt.Errorf("payments: record the confirmation: %w", err)
	}
	if err := s.emit(ctx, tx, np.ClinicID, domain.EventPaymentConfirmed, domain.PaymentConfirmedEvent{
		PaymentID: np.ID, ConsultID: np.ConsultID, AttemptID: na.ID, AmountPaidMinor: np.Paid.Minor(), AmountDueMinor: np.Due.Minor(), Waived: waived, At: now,
	}); err != nil {
		return ConfirmResult{}, err
	}
	if !waived {
		if err := s.emit(ctx, tx, np.ClinicID, domain.EventReceiptIssued, domain.ReceiptIssuedEvent{
			PaymentID: np.ID, ReceiptID: receipt.ID, Number: receipt.Number, At: now,
		}); err != nil {
			return ConfirmResult{}, err
		}
	}
	return res, nil
}

// requestRefund records that money is owed back, under the payment's row lock (the caller holds it), checks the
// limit "refunds never exceed what was paid" for the reasons that return part of the payment, and announces it.
func (s *Service) requestRefund(ctx context.Context, tx ports.Tx, p domain.Payment, attempt ids.ID, amount money.Money, reason domain.RefundReason) (ids.ID, error) {
	if reason != domain.ReasonDuplicate { // a duplicate returns money that was never counted as paid
		live, err := tx.LiveRefundTotal(ctx, p.ID)
		if err != nil {
			return ids.ID{}, err
		}
		if err := domain.CheckRefundLimit(p.Paid, live, amount); err != nil {
			return ids.ID{}, err
		}
	}
	r := domain.Refund{
		ID: ids.New(), PaymentID: p.ID, ClinicID: p.ClinicID, AttemptID: attempt, Amount: amount,
		Reason: reason, Status: domain.RefundRequested, RequestedBy: "system", CreatedAt: s.now(),
	}
	if err := tx.InsertRefund(ctx, r); err != nil {
		return ids.ID{}, err
	}
	if err := s.Facts.RefundRequested(ctx, tx.DB(), r.ID); err != nil {
		return ids.ID{}, fmt.Errorf("payments: record the refund request: %w", err)
	}
	if err := s.emit(ctx, tx, p.ClinicID, domain.EventRefundRequested, domain.RefundRequestedEvent{
		RefundID: r.ID, PaymentID: p.ID, ConsultID: p.ConsultID, Reason: string(reason), AmountMinor: amount.Minor(),
	}); err != nil {
		return ids.ID{}, err
	}
	return r.ID, nil
}

// Waive settles a payment with nothing due: the follow-up that costs nothing goes through the same confirmation
// as every other payment, so the consult flow stays uniform (decision PM1). It runs in the caller's transaction,
// like CreateForConsult. A payment that is already confirmed is left alone.
func (s *Service) Waive(ctx context.Context, q db.DBTX, payment ids.ID) (ConfirmResult, error) {
	who, err := actorOf(ctx)
	if err != nil {
		return ConfirmResult{}, err
	}
	if !who.mayDecide() {
		return ConfirmResult{}, ErrNoActor
	}
	tx := s.Store.Bind(q)
	p, err := tx.PaymentForUpdate(ctx, payment)
	if err != nil {
		return ConfirmResult{}, err
	}
	if p.Status == domain.PaymentConfirmed {
		return ConfirmResult{Outcome: domain.OutcomeRepeat}, nil
	}
	if !p.Due.IsZero() {
		return ConfirmResult{}, domain.ErrNotZeroFee
	}
	if p.Status == domain.PaymentCancelled {
		return ConfirmResult{}, domain.ErrPaymentCancelled
	}
	zero, err := money.New(0, money.KES)
	if err != nil {
		return ConfirmResult{}, err
	}
	now := s.now()
	a := domain.Attempt{
		ID: ids.New(), PaymentID: p.ID, ClinicID: p.ClinicID, Method: domain.Waived, Status: domain.AttemptCreated,
		Amount: zero, CreatedAt: now, UpdatedAt: now, Version: 1,
	}
	if err := tx.InsertAttempt(ctx, a); err != nil {
		return ConfirmResult{}, err
	}
	return s.confirm(ctx, tx, ConfirmInput{PaymentID: p.ID, AttemptID: a.ID, Amount: zero})
}
