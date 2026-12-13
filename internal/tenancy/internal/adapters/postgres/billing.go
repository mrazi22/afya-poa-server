package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Billing is the console's side of billing. Its pool connects as the console's role.
type Billing struct {
	Pool   *pgxpool.Pool
	Outbox *outbox.Writer
}

var _ ports.BillingStore = (*Billing)(nil)

func (b *Billing) raise(ctx context.Context, tx pgx.Tx, clinic ids.ID, typ string, payload any) error {
	if b.Outbox == nil {
		return errors.New("tenancy: the outbox writer is not set")
	}
	_, err := b.Outbox.Add(ctx, tx, outbox.Event{ClinicID: clinic, Type: typ, Payload: payload})
	return err
}

func pgCode(err error) (code, constraint string) {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code, pg.ConstraintName
	}
	return "", ""
}

func wrap(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("tenancy: %s: %w", what, err)
}

// --- Plans ------------------------------------------------------------------------------------

// Plans implements ports.BillingStore.
func (b *Billing) Plans(ctx context.Context) ([]domain.Plan, error) {
	rows, err := b.Pool.Query(ctx, `SELECT plan_id, name, kind, period, price_minor, coalesce(sms_credits, 0), active FROM tenancy.plan ORDER BY name, plan_id`)
	if err != nil {
		return nil, wrap("list the plans", err)
	}
	defer rows.Close()
	var out []domain.Plan
	for rows.Next() {
		var p domain.Plan
		if err := rows.Scan(&p.ID, &p.Name, &p.Kind, &p.Period, &p.PriceMinor, &p.SMSCredits, &p.Active); err != nil {
			return nil, wrap("list the plans", err)
		}
		out = append(out, p)
	}
	return out, wrap("list the plans", rows.Err())
}

// UpsertPlan implements ports.BillingStore.
func (b *Billing) UpsertPlan(ctx context.Context, p domain.Plan, by ids.ID, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		var credits any
		if p.SMSCredits > 0 {
			credits = p.SMSCredits
		}
		// A plan's kind and period are fixed once made: items and invoices refer to what it was.
		tag, err := tx.Exec(ctx, `
			INSERT INTO tenancy.plan (plan_id, name, kind, period, price_minor, sms_credits, active, changed_by, changed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (plan_id) DO UPDATE
			   SET name = EXCLUDED.name, price_minor = EXCLUDED.price_minor, sms_credits = EXCLUDED.sms_credits,
			       active = EXCLUDED.active, changed_by = EXCLUDED.changed_by, changed_at = EXCLUDED.changed_at
			 WHERE tenancy.plan.kind = EXCLUDED.kind AND tenancy.plan.period = EXCLUDED.period`,
			p.ID, p.Name, p.Kind, p.Period, p.PriceMinor, credits, p.Active, by, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ports.ErrPlanKindFixed
		}
		return record(ctx, tx)
	})
	if errors.Is(err, ports.ErrPlanKindFixed) {
		return err
	}
	return wrap("save the plan", err)
}

// --- A clinic's subscription ------------------------------------------------------------------

// Account implements ports.BillingStore.
func (b *Billing) Account(ctx context.Context, clinic ids.ID) (domain.BillingAccount, error) {
	return readAccount(ctx, b.Pool, clinic, false)
}

type queryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func readAccount(ctx context.Context, q queryer, clinic ids.ID, lock bool) (domain.BillingAccount, error) {
	acc := domain.BillingAccount{Clinic: clinic}
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	var day int16
	err := q.QueryRow(ctx, `SELECT billing_day FROM tenancy.billing_account WHERE clinic_id = $1`+suffix, clinic).Scan(&day)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return acc, wrap("read the billing day", err)
	default:
		acc.BillingDay = int(day)
	}
	itemLock := ""
	if lock {
		itemLock = " FOR UPDATE OF i"
	}
	rows, err := q.Query(ctx, `
		SELECT i.item_id, i.plan_id, i.price_override_minor, i.starts_on, i.ends_on, i.billed_through,
		       p.name, p.kind, p.period, p.price_minor, coalesce(p.sms_credits, 0), p.active
		  FROM tenancy.subscription_item i JOIN tenancy.plan p ON p.plan_id = i.plan_id
		 WHERE i.clinic_id = $1
		 ORDER BY i.starts_on, i.created_at, i.item_id`+itemLock, clinic)
	if err != nil {
		return acc, wrap("read the subscription", err)
	}
	defer rows.Close()
	for rows.Next() {
		ip := domain.ItemPlan{Item: domain.SubscriptionItem{Clinic: clinic}}
		if err := rows.Scan(&ip.Item.ID, &ip.Item.PlanID, &ip.Item.Override, &ip.Item.StartsOn, &ip.Item.EndsOn, &ip.Item.BilledThrough,
			&ip.Plan.Name, &ip.Plan.Kind, &ip.Plan.Period, &ip.Plan.PriceMinor, &ip.Plan.SMSCredits, &ip.Plan.Active); err != nil {
			return acc, wrap("read the subscription", err)
		}
		ip.Plan.ID = ip.Item.PlanID
		acc.Items = append(acc.Items, ip)
	}
	return acc, wrap("read the subscription", rows.Err())
}

// SetBillingDay implements ports.BillingStore.
func (b *Billing) SetBillingDay(ctx context.Context, clinic ids.ID, day int, by ids.ID, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.billing_account (clinic_id, billing_day, set_by, set_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (clinic_id) DO UPDATE SET billing_day = EXCLUDED.billing_day, set_by = EXCLUDED.set_by, set_at = EXCLUDED.set_at`,
			clinic, day, by, now); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	if code, _ := pgCode(err); code == "23503" {
		return ports.ErrNoClinic
	}
	return wrap("set the billing day", err)
}

// UpsertItem implements ports.BillingStore.
func (b *Billing) UpsertItem(ctx context.Context, it domain.SubscriptionItem, defaultDay int, by ids.ID, now time.Time, record func(ctx context.Context, tx db.DBTX) error) error {
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.billing_account (clinic_id, billing_day, set_by, set_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (clinic_id) DO NOTHING`, it.Clinic, defaultDay, by, now); err != nil {
			return err
		}
		// An item belongs to the clinic it was made for; another clinic's id is not its to change.
		tag, err := tx.Exec(ctx, `
			INSERT INTO tenancy.subscription_item (item_id, clinic_id, plan_id, price_override_minor, starts_on, ends_on, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (item_id) DO UPDATE
			   SET plan_id = EXCLUDED.plan_id, price_override_minor = EXCLUDED.price_override_minor,
			       starts_on = EXCLUDED.starts_on, ends_on = EXCLUDED.ends_on
			 WHERE tenancy.subscription_item.clinic_id = EXCLUDED.clinic_id`,
			it.ID, it.Clinic, it.PlanID, it.Override, it.StartsOn, it.EndsOn, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ports.ErrItemElsewhere
		}
		if err := b.raise(ctx, tx, it.Clinic, domain.EventPlanChanged, domain.PlanChangedEvent{ClinicID: it.Clinic, ItemID: it.ID, PlanID: it.PlanID}); err != nil {
			return err
		}
		return record(ctx, tx)
	})
	if errors.Is(err, ports.ErrItemElsewhere) {
		return err
	}
	if code, c := pgCode(err); code == "23503" {
		if c == "subscription_item_plan_id_fkey" {
			return ports.ErrNoPlan
		}
		return ports.ErrNoClinic
	}
	return wrap("save the subscription item", err)
}

// --- Drafting ---------------------------------------------------------------------------------

// BillableClinics implements ports.BillingStore.
func (b *Billing) BillableClinics(ctx context.Context) ([]ids.ID, error) {
	return idList(ctx, b.Pool, `
		SELECT c.clinic_id FROM tenancy.clinic c JOIN tenancy.billing_account a ON a.clinic_id = c.clinic_id
		 WHERE c.kind = 'REAL' AND c.status IN ('PENDING_SETUP', 'ACTIVE', 'PAST_DUE', 'SUSPENDED') ORDER BY c.created_at, c.clinic_id`)
}

func idList(ctx context.Context, q queryer, sql string, args ...any) ([]ids.ID, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, wrap("list clinics", err)
	}
	defer rows.Close()
	var out []ids.ID
	for rows.Next() {
		var id ids.ID
		if err := rows.Scan(&id); err != nil {
			return nil, wrap("list clinics", err)
		}
		out = append(out, id)
	}
	return out, wrap("list clinics", rows.Err())
}

// Draft implements ports.BillingStore.
func (b *Billing) Draft(ctx context.Context, clinic ids.ID, on, now time.Time) (domain.Invoice, bool, error) {
	var inv domain.Invoice
	created := false
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		acc, err := readAccount(ctx, tx, clinic, true)
		if err != nil {
			return err
		}
		var kind string
		if err := tx.QueryRow(ctx, `SELECT kind FROM tenancy.clinic WHERE clinic_id = $1`, clinic).Scan(&kind); err != nil {
			return err
		}
		if acc.BillingDay == 0 || domain.Kind(kind) != domain.Real {
			return nil
		}
		start, end, lines := domain.PlanDraft(acc.BillingDay, acc.Items, on)
		if len(lines) == 0 {
			return nil
		}
		var total int64
		for _, l := range lines {
			total += l.AmountMinor
		}
		inv = domain.Invoice{ID: ids.New(), Clinic: clinic, PeriodStart: start, PeriodEnd: end, Status: domain.InvoiceDraft, Currency: "KES", TotalMinor: total, CreatedAt: now}
		tag, err := tx.Exec(ctx, `
			INSERT INTO tenancy.invoice (invoice_id, clinic_id, period_start, period_end, status, total_minor, created_at)
			VALUES ($1, $2, $3, $4, 'DRAFT', $5, $6) ON CONFLICT DO NOTHING`, inv.ID, clinic, start, end, total, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			inv = domain.Invoice{} // the cycle has its invoice already
			return nil
		}
		for i, l := range lines {
			line := domain.InvoiceLine{ID: ids.New(), Kind: l.Kind, Description: l.Description, Quantity: l.Quantity, UnitMinor: l.UnitMinor, AmountMinor: l.AmountMinor, SMSCredits: l.SMSCredits}
			var credits any
			if l.SMSCredits > 0 {
				credits = l.SMSCredits
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tenancy.invoice_line (line_id, invoice_id, clinic_id, position, kind, description, quantity, unit_minor, amount_minor, sms_credits, item_id, prev_billed_through, new_billed_through)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
				line.ID, inv.ID, clinic, i, l.Kind, l.Description, l.Quantity, l.UnitMinor, l.AmountMinor, credits, l.ItemID, l.PrevBilledThrough, l.NewBilledThrough); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE tenancy.subscription_item SET billed_through = $2 WHERE item_id = $1`, l.ItemID, l.NewBilledThrough); err != nil {
				return err
			}
			inv.Lines = append(inv.Lines, line)
		}
		created = true
		return nil
	})
	if err != nil {
		return domain.Invoice{}, false, wrap("draft the invoice", err)
	}
	return inv, created, nil
}

// --- Reading invoices -------------------------------------------------------------------------

// Invoice implements ports.BillingStore.
func (b *Billing) Invoice(ctx context.Context, id ids.ID) (domain.Invoice, error) {
	return readInvoice(ctx, b.Pool, id, false)
}

func readInvoice(ctx context.Context, q queryer, id ids.ID, lock bool) (domain.Invoice, error) {
	suffix := ""
	if lock {
		suffix = " FOR UPDATE"
	}
	inv := domain.Invoice{ID: id}
	var number *string
	err := q.QueryRow(ctx, `
		SELECT clinic_id, period_start, period_end, number, status, currency, total_minor, issue_date, due_date, created_at
		  FROM tenancy.invoice WHERE invoice_id = $1`+suffix, id).
		Scan(&inv.Clinic, &inv.PeriodStart, &inv.PeriodEnd, &number, &inv.Status, &inv.Currency, &inv.TotalMinor, &inv.IssueDate, &inv.DueDate, &inv.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Invoice{}, ports.ErrNoInvoice
	}
	if err != nil {
		return domain.Invoice{}, wrap("read the invoice", err)
	}
	if number != nil {
		inv.Number = *number
	}

	lines, err := q.Query(ctx, `SELECT line_id, kind, description, quantity, unit_minor, amount_minor, coalesce(sms_credits, 0) FROM tenancy.invoice_line WHERE invoice_id = $1 ORDER BY position`, id)
	if err != nil {
		return domain.Invoice{}, wrap("read the invoice's lines", err)
	}
	for lines.Next() {
		var l domain.InvoiceLine
		if err := lines.Scan(&l.ID, &l.Kind, &l.Description, &l.Quantity, &l.UnitMinor, &l.AmountMinor, &l.SMSCredits); err != nil {
			lines.Close()
			return domain.Invoice{}, wrap("read the invoice's lines", err)
		}
		inv.Lines = append(inv.Lines, l)
	}
	lines.Close()
	if err := lines.Err(); err != nil {
		return domain.Invoice{}, wrap("read the invoice's lines", err)
	}

	pays, err := q.Query(ctx, `SELECT payment_id, amount_minor, method, reference, received_on, recorded_by, recorded_at FROM tenancy.invoice_payment WHERE invoice_id = $1 ORDER BY recorded_at, payment_id`, id)
	if err != nil {
		return domain.Invoice{}, wrap("read the invoice's payments", err)
	}
	for pays.Next() {
		p := domain.Payment{Invoice: id}
		if err := pays.Scan(&p.ID, &p.AmountMinor, &p.Method, &p.Reference, &p.ReceivedOn, &p.By, &p.At); err != nil {
			pays.Close()
			return domain.Invoice{}, wrap("read the invoice's payments", err)
		}
		inv.Payments = append(inv.Payments, p)
	}
	pays.Close()
	if err := pays.Err(); err != nil {
		return domain.Invoice{}, wrap("read the invoice's payments", err)
	}

	cns, err := q.Query(ctx, `SELECT credit_id, number, amount_minor, reason, issued_on, issued_by, issued_at FROM tenancy.credit_note WHERE invoice_id = $1 ORDER BY issued_at, credit_id`, id)
	if err != nil {
		return domain.Invoice{}, wrap("read the invoice's credit notes", err)
	}
	defer cns.Close()
	for cns.Next() {
		c := domain.CreditNote{Invoice: id}
		if err := cns.Scan(&c.ID, &c.Number, &c.AmountMinor, &c.Reason, &c.IssuedOn, &c.By, &c.At); err != nil {
			return domain.Invoice{}, wrap("read the invoice's credit notes", err)
		}
		inv.Credits = append(inv.Credits, c)
	}
	return inv, wrap("read the invoice's credit notes", cns.Err())
}

// Invoices implements ports.BillingStore.
func (b *Billing) Invoices(ctx context.Context, f domain.InvoiceFilter) ([]domain.InvoiceSummary, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var clinic any
	if !f.Clinic.IsZero() {
		clinic = f.Clinic
	}
	var status any
	if f.Status != "" {
		status = string(f.Status)
	}
	today := domain.Day(f.Today)
	rows, err := b.Pool.Query(ctx, `
		SELECT i.invoice_id, i.clinic_id, c.slug, i.period_start, i.period_end, coalesce(i.number, ''), i.status, i.total_minor,
		       greatest(i.total_minor - coalesce(p.s, 0) - coalesce(n.s, 0), 0), i.due_date, i.created_at
		  FROM tenancy.invoice i
		  JOIN tenancy.clinic c ON c.clinic_id = i.clinic_id
		  LEFT JOIN LATERAL (SELECT sum(amount_minor) s FROM tenancy.invoice_payment WHERE invoice_id = i.invoice_id) p ON true
		  LEFT JOIN LATERAL (SELECT sum(amount_minor) s FROM tenancy.credit_note WHERE invoice_id = i.invoice_id) n ON true
		 WHERE ($1::uuid IS NULL OR i.clinic_id = $1) AND ($2::text IS NULL OR i.status = $2)
		   AND (NOT $3::boolean OR (i.status = 'ISSUED' AND i.due_date < $4::date))
		 ORDER BY i.created_at DESC, i.invoice_id DESC LIMIT $5`, clinic, status, f.Overdue, today, limit)
	if err != nil {
		return nil, wrap("list the invoices", err)
	}
	defer rows.Close()
	var out []domain.InvoiceSummary
	for rows.Next() {
		var s domain.InvoiceSummary
		if err := rows.Scan(&s.ID, &s.Clinic, &s.Slug, &s.PeriodStart, &s.PeriodEnd, &s.Number, &s.Status, &s.TotalMinor, &s.BalanceMinor, &s.DueDate, &s.CreatedAt); err != nil {
			return nil, wrap("list the invoices", err)
		}
		out = append(out, s)
	}
	return out, wrap("list the invoices", rows.Err())
}

// --- Changing a draft -------------------------------------------------------------------------

// ReplaceDraftLines implements ports.BillingStore.
func (b *Billing) ReplaceDraftLines(ctx context.Context, id ids.ID, lines []domain.InvoiceLine, total int64, record ports.RecordInvoice) (domain.Invoice, error) {
	var out domain.Invoice
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		inv, err := readInvoice(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if inv.Status != domain.InvoiceDraft {
			return ports.ErrNotDraft
		}
		// The lines the draft was made with say which items they bill. A line kept at its place keeps
		// its item; a line taken out leaves its item billed, which is how a charge is waived.
		type link struct {
			kind       string
			item       *ids.ID
			prev, next *time.Time
		}
		links := map[int]link{}
		old, err := tx.Query(ctx, `SELECT position, kind, item_id, prev_billed_through, new_billed_through FROM tenancy.invoice_line WHERE invoice_id = $1`, id)
		if err != nil {
			return err
		}
		for old.Next() {
			var pos int
			var l link
			if err := old.Scan(&pos, &l.kind, &l.item, &l.prev, &l.next); err != nil {
				old.Close()
				return err
			}
			links[pos] = l
		}
		old.Close()
		if err := old.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tenancy.invoice_line WHERE invoice_id = $1`, id); err != nil {
			return err
		}
		for i, l := range lines {
			var credits any
			if l.SMSCredits > 0 {
				credits = l.SMSCredits
			}
			lk := links[i]
			var item *ids.ID
			var prev, next *time.Time
			if lk.item != nil && lk.kind == string(l.Kind) {
				item, prev, next = lk.item, lk.prev, lk.next
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO tenancy.invoice_line (line_id, invoice_id, clinic_id, position, kind, description, quantity, unit_minor, amount_minor, sms_credits, item_id, prev_billed_through, new_billed_through)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
				ids.New(), id, inv.Clinic, i, l.Kind, l.Description, l.Quantity, l.UnitMinor, l.AmountMinor, credits, item, prev, next); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.invoice SET total_minor = $2 WHERE invoice_id = $1`, id, total); err != nil {
			return err
		}
		if err := record(ctx, tx, id); err != nil {
			return err
		}
		out, err = readInvoice(ctx, tx, id, false)
		return err
	})
	if errors.Is(err, ports.ErrNoInvoice) || errors.Is(err, ports.ErrNotDraft) {
		return domain.Invoice{}, err
	}
	return out, wrap("change the draft", err)
}

// VoidDraft implements ports.BillingStore.
func (b *Billing) VoidDraft(ctx context.Context, id ids.ID, record ports.RecordInvoice) error {
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		inv, err := readInvoice(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if inv.Status != domain.InvoiceDraft {
			return ports.ErrNotDraft
		}
		// Put every item the draft billed back where it was, so the next run drafts it again.
		if _, err := tx.Exec(ctx, `
			UPDATE tenancy.subscription_item i SET billed_through = l.prev_billed_through
			  FROM tenancy.invoice_line l
			 WHERE l.invoice_id = $1 AND l.item_id = i.item_id`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.invoice SET status = 'VOID' WHERE invoice_id = $1`, id); err != nil {
			return err
		}
		return record(ctx, tx, id)
	})
	if errors.Is(err, ports.ErrNoInvoice) || errors.Is(err, ports.ErrNotDraft) {
		return err
	}
	return wrap("void the draft", err)
}

// --- Numbers and issuing ----------------------------------------------------------------------

// NextNumber implements ports.BillingStore.
func (b *Billing) NextNumber(ctx context.Context, today time.Time) (string, error) {
	year := domain.Day(today).Year()
	var last int
	err := b.Pool.QueryRow(ctx, `SELECT last FROM tenancy.invoice_counter WHERE series = $1 AND year = $2`, domain.SeriesInvoice, year).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", wrap("read the next number", err)
	}
	return domain.Number(domain.SeriesInvoice, year, last+1), nil
}

// takeNumbers locks the series' counter for the year and returns the last number used. The lock is held
// to the end of the transaction, so issuers take turns and a rollback gives the numbers back.
func takeNumbers(ctx context.Context, tx pgx.Tx, series string, year int) (int, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO tenancy.invoice_counter (series, year, last) VALUES ($1, $2, 0) ON CONFLICT DO NOTHING`, series, year); err != nil {
		return 0, err
	}
	var last int
	err := tx.QueryRow(ctx, `SELECT last FROM tenancy.invoice_counter WHERE series = $1 AND year = $2 FOR UPDATE`, series, year).Scan(&last)
	return last, err
}

// Issue implements ports.BillingStore.
func (b *Billing) Issue(ctx context.Context, drafts []ids.ID, firstNumber string, by ids.ID, now time.Time, dueDays int, record ports.RecordInvoice) ([]domain.Invoice, error) {
	var out []domain.Invoice
	today := domain.Day(now)
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		last, err := takeNumbers(ctx, tx, domain.SeriesInvoice, today.Year())
		if err != nil {
			return err
		}
		if firstNumber != "" && firstNumber != domain.Number(domain.SeriesInvoice, today.Year(), last+1) {
			return ports.ErrNumberStale
		}
		due := today.AddDate(0, 0, dueDays)
		for _, id := range drafts {
			inv, err := readInvoice(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if inv.Status != domain.InvoiceDraft {
				return ports.ErrNotDraft
			}
			if len(inv.Lines) == 0 || inv.TotalMinor <= 0 {
				return domain.ErrNothingToBill
			}
			last++
			number := domain.Number(domain.SeriesInvoice, today.Year(), last)
			if _, err := tx.Exec(ctx, `
				UPDATE tenancy.invoice SET status = 'ISSUED', number = $2, issue_date = $3, due_date = $4, issued_by = $5 WHERE invoice_id = $1`,
				id, number, today, due, by); err != nil {
				return err
			}
			if err := b.raise(ctx, tx, inv.Clinic, domain.EventInvoiceIssued, domain.InvoiceIssuedEvent{
				InvoiceID: id, ClinicID: inv.Clinic, Number: number, TotalMinor: inv.TotalMinor, Currency: inv.Currency, DueDate: due.Format("2006-01-02"),
			}); err != nil {
				return err
			}
			if err := record(ctx, tx, id); err != nil {
				return err
			}
			issued, due := today, due
			inv.Number, inv.Status, inv.IssueDate, inv.DueDate = number, domain.InvoiceIssued, &issued, &due
			out = append(out, inv)
		}
		_, err = tx.Exec(ctx, `UPDATE tenancy.invoice_counter SET last = $3 WHERE series = $1 AND year = $2`, domain.SeriesInvoice, today.Year(), last)
		return err
	})
	switch {
	case errors.Is(err, ports.ErrNoInvoice), errors.Is(err, ports.ErrNotDraft), errors.Is(err, ports.ErrNumberStale), errors.Is(err, domain.ErrNothingToBill):
		return nil, err
	}
	return out, wrap("issue the invoices", err)
}

// --- Payments, credit notes and the clock -----------------------------------------------------

// RecordPayment implements ports.BillingStore.
func (b *Billing) RecordPayment(ctx context.Context, p domain.Payment, now time.Time, record ports.RecordInvoice) (ports.PaymentResult, error) {
	var res ports.PaymentResult
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		inv, err := readInvoice(ctx, tx, p.Invoice, true)
		if err != nil {
			return err
		}
		if inv.Status != domain.InvoiceIssued {
			return ports.ErrNotPayable
		}
		if p.AmountMinor > inv.Balance() {
			return ports.ErrOverBalance
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.invoice_payment (payment_id, invoice_id, clinic_id, amount_minor, method, reference, received_on, recorded_by, recorded_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			p.ID, p.Invoice, inv.Clinic, p.AmountMinor, p.Method, p.Reference, p.ReceivedOn, p.By, p.At); err != nil {
			return err
		}
		inv.Payments = append(inv.Payments, p)
		if err := settle(ctx, tx, b, &inv); err != nil {
			return err
		}
		if res.Clinic, err = reconcile(ctx, tx, b, inv.Clinic, now, "platform:"+p.By.String()); err != nil {
			return err
		}
		if err := record(ctx, tx, p.Invoice); err != nil {
			return err
		}
		res.Invoice = inv
		return nil
	})
	if code, c := pgCode(err); code == "23505" && c == "invoice_payment_method_reference_key" {
		return ports.PaymentResult{}, ports.ErrDuplicateReference
	}
	switch {
	case errors.Is(err, ports.ErrNoInvoice), errors.Is(err, ports.ErrNotPayable), errors.Is(err, ports.ErrOverBalance):
		return ports.PaymentResult{}, err
	}
	return res, wrap("record the payment", err)
}

// settle moves the invoice to the status its payments and credit notes call for, and raises
// invoice.paid when it becomes PAID.
func settle(ctx context.Context, tx pgx.Tx, b *Billing, inv *domain.Invoice) error {
	to := domain.Settle(inv.TotalMinor, inv.Paid(), inv.Credited())
	if to == inv.Status {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE tenancy.invoice SET status = $2 WHERE invoice_id = $1`, inv.ID, string(to)); err != nil {
		return err
	}
	inv.Status = to
	if to == domain.InvoicePaid {
		return b.raise(ctx, tx, inv.Clinic, domain.EventInvoicePaid, domain.InvoicePaidEvent{
			InvoiceID: inv.ID, ClinicID: inv.Clinic, Number: inv.Number, SMSLines: domain.SMSLinesOf(inv.Lines),
		})
	}
	return nil
}

// AddCredit implements ports.BillingStore.
func (b *Billing) AddCredit(ctx context.Context, c domain.CreditNote, now time.Time, record ports.RecordInvoice) (ports.CreditResult, error) {
	var res ports.CreditResult
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		inv, err := readInvoice(ctx, tx, c.Invoice, true)
		if err != nil {
			return err
		}
		if inv.Status != domain.InvoiceIssued && inv.Status != domain.InvoicePaid {
			return ports.ErrNotPayable
		}
		if inv.Credited()+c.AmountMinor > inv.TotalMinor {
			return ports.ErrCreditTooLarge
		}
		today := domain.Day(now)
		last, err := takeNumbers(ctx, tx, domain.SeriesCreditNote, today.Year())
		if err != nil {
			return err
		}
		c.Number = domain.Number(domain.SeriesCreditNote, today.Year(), last+1)
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.credit_note (credit_id, invoice_id, clinic_id, number, amount_minor, reason, issued_on, issued_by, issued_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			c.ID, c.Invoice, inv.Clinic, c.Number, c.AmountMinor, c.Reason, c.IssuedOn, c.By, c.At); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tenancy.invoice_counter SET last = $3 WHERE series = $1 AND year = $2`, domain.SeriesCreditNote, today.Year(), last+1); err != nil {
			return err
		}
		inv.Credits = append(inv.Credits, c)
		if err := settle(ctx, tx, b, &inv); err != nil {
			return err
		}
		if res.Clinic, err = reconcile(ctx, tx, b, inv.Clinic, now, "platform:"+c.By.String()); err != nil {
			return err
		}
		if err := record(ctx, tx, c.Invoice); err != nil {
			return err
		}
		res.Invoice, res.Credit = inv, c
		return nil
	})
	switch {
	case errors.Is(err, ports.ErrNoInvoice), errors.Is(err, ports.ErrNotPayable), errors.Is(err, ports.ErrCreditTooLarge):
		return ports.CreditResult{}, err
	}
	return res, wrap("record the credit note", err)
}

// ClockClinics implements ports.BillingStore.
func (b *Billing) ClockClinics(ctx context.Context, today time.Time) ([]ids.ID, error) {
	return idList(ctx, b.Pool, `
		SELECT c.clinic_id FROM tenancy.clinic c
		 WHERE c.kind = 'REAL' AND (
		       (c.status = 'PAST_DUE') OR (c.status = 'SUSPENDED' AND c.status_reason = 'NONPAYMENT')
		    OR (c.status = 'ACTIVE' AND EXISTS (SELECT 1 FROM tenancy.invoice i WHERE i.clinic_id = c.clinic_id AND i.status = 'ISSUED' AND i.due_date < $1::date)))
		 ORDER BY c.clinic_id`, domain.Day(today))
}

// Reconcile implements ports.BillingStore.
func (b *Billing) Reconcile(ctx context.Context, clinic ids.ID, now time.Time, actor string) (domain.ClockOutcome, error) {
	var out domain.ClockOutcome
	err := db.InTx(ctx, b.Pool, func(tx pgx.Tx) error {
		var err error
		out, err = reconcile(ctx, tx, b, clinic, now, actor)
		return err
	})
	if errors.Is(err, ports.ErrNoClinic) {
		return domain.ClockOutcome{}, err
	}
	return out, wrap("run the clock for the clinic", err)
}

// reconcile is the clock for one clinic, inside the caller's transaction: the clinic's row is locked,
// its status follows its late invoices (domain.ClockStep), and each reminder newly reached is raised
// once.
func reconcile(ctx context.Context, tx pgx.Tx, b *Billing, clinic ids.ID, now time.Time, actor string) (domain.ClockOutcome, error) {
	today := domain.Day(now)
	var kind, status string
	var reason *string
	err := tx.QueryRow(ctx, `SELECT kind, status::text, status_reason FROM tenancy.clinic WHERE clinic_id = $1 FOR UPDATE`, clinic).Scan(&kind, &status, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ClockOutcome{}, ports.ErrNoClinic
	}
	if err != nil {
		return domain.ClockOutcome{}, err
	}
	out := domain.ClockOutcome{Clinic: clinic, From: domain.Status(status), To: domain.Status(status)}
	if domain.Kind(kind) != domain.Real {
		return out, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT i.invoice_id, i.number, i.due_date, greatest(i.total_minor - coalesce(p.s, 0) - coalesce(n.s, 0), 0)
		  FROM tenancy.invoice i
		  LEFT JOIN LATERAL (SELECT sum(amount_minor) s FROM tenancy.invoice_payment WHERE invoice_id = i.invoice_id) p ON true
		  LEFT JOIN LATERAL (SELECT sum(amount_minor) s FROM tenancy.credit_note WHERE invoice_id = i.invoice_id) n ON true
		 WHERE i.clinic_id = $1 AND i.status = 'ISSUED' AND i.due_date < $2::date
		 ORDER BY i.due_date, i.invoice_id`, clinic, today)
	if err != nil {
		return out, err
	}
	type late struct {
		id       ids.ID
		number   string
		due      time.Time
		balance  int64
		daysLate int
	}
	var overdue []late
	maxLate := 0
	for rows.Next() {
		var l late
		if err := rows.Scan(&l.id, &l.number, &l.due, &l.balance); err != nil {
			rows.Close()
			return out, err
		}
		if l.balance <= 0 {
			continue
		}
		l.daysLate = int(today.Sub(l.due).Hours() / 24)
		maxLate = max(maxLate, l.daysLate)
		overdue = append(overdue, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	var why domain.Reason
	if reason != nil {
		why = domain.Reason(*reason)
	}
	to, newReason, changed := domain.ClockStep(domain.Kind(kind), domain.Status(status), why, maxLate)
	if changed {
		mode, _ := domain.ModeOf(to, newReason)
		var reasonArg any
		if newReason != "" {
			reasonArg = string(newReason)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = $3,
			       suspended_at = CASE WHEN $2 = 'SUSPENDED' THEN $4::timestamptz ELSE NULL END
			 WHERE clinic_id = $1`, clinic, string(to), reasonArg, now); err != nil {
			return out, err
		}
		history := map[domain.Status]string{domain.PastDue: "OVERDUE", domain.Suspended: "NONPAYMENT", domain.Active: "PAID"}[to]
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenancy.status_history (clinic_id, from_status, to_status, reason, actor, at)
			VALUES ($1, $2::tenancy.clinic_status, $3::tenancy.clinic_status, $4, $5, $6)`, clinic, status, string(to), history, actor, now); err != nil {
			return out, err
		}
		if err := b.raise(ctx, tx, clinic, domain.EventFor(to), domain.StatusChangedEvent{ClinicID: clinic, From: domain.Status(status), To: to, Reason: newReason, Mode: mode}); err != nil {
			return out, err
		}
		out.To = to
	}

	// Reminders: at 1, 3 and 7 days late, each once. A clock that was not running for a few days finds
	// several reached at once; every one is marked, and the clinic is told only the latest, not "1 day
	// late" and "7 days late" in the same minute.
	for _, l := range overdue {
		newest := 0
		for _, d := range domain.DueMilestones(l.daysLate) {
			tag, err := tx.Exec(ctx, `
				INSERT INTO tenancy.invoice_milestone (invoice_id, clinic_id, days_late, raised_at) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
				l.id, clinic, d, now)
			if err != nil {
				return out, err
			}
			if tag.RowsAffected() == 1 {
				newest = d
			}
		}
		if newest == 0 {
			continue
		}
		if err := b.raise(ctx, tx, clinic, domain.EventInvoiceOverdue, domain.InvoiceOverdueEvent{
			InvoiceID: l.id, ClinicID: clinic, Number: l.number, DaysLate: newest, BalanceMinor: l.balance, DueDate: l.due.Format("2006-01-02"),
		}); err != nil {
			return out, err
		}
		out.Reminders = append(out.Reminders, domain.Reminder{Invoice: l.id, DaysLate: newest})
	}
	slices.SortFunc(out.Reminders, func(a, b domain.Reminder) int { return a.DaysLate - b.DaysLate })
	return out, nil
}
