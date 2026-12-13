package http

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

// BillingService is what the console's billing endpoints need. *app.Console is one.
type BillingService interface {
	SuspendClinic(ctx context.Context, clinic ids.ID, reason domain.Reason, note string) (domain.Transition, error)
	ReinstateClinic(ctx context.Context, clinic ids.ID, note string) (domain.Transition, error)
	Plans(ctx context.Context) ([]domain.Plan, error)
	SavePlan(ctx context.Context, in domain.PlanInput) (domain.Plan, error)
	ClinicBilling(ctx context.Context, clinic ids.ID) (app.ClinicBilling, error)
	SetBillingDay(ctx context.Context, clinic ids.ID, day int) error
	SaveItem(ctx context.Context, clinic ids.ID, in domain.SubscriptionInput) (domain.SubscriptionItem, error)
	Invoices(ctx context.Context, f domain.InvoiceFilter) ([]domain.InvoiceSummary, error)
	Invoice(ctx context.Context, id ids.ID) (domain.Invoice, string, error)
	GenerateInvoices(ctx context.Context, on time.Time) (app.DraftReport, error)
	EditDraft(ctx context.Context, id ids.ID, lines []domain.LineInput) (domain.Invoice, error)
	VoidDraft(ctx context.Context, id ids.ID) error
	NextInvoiceNumber(ctx context.Context) (string, error)
	IssueInvoices(ctx context.Context, drafts []ids.ID, expectedFirst string) ([]domain.Invoice, error)
	RecordPayment(ctx context.Context, invoice ids.ID, in domain.PaymentInput) (app.Settled, error)
	IssueCreditNote(ctx context.Context, invoice ids.ID, amountMinor int64, reason string) (app.Settled, error)
}

var _ BillingService = (*app.Console)(nil)

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }

func dayPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := day(*t)
	return &s
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type planJSON struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Period     string `json:"period"`
	PriceMinor int64  `json:"price_minor"`
	SMSCredits int64  `json:"sms_credits,omitempty"`
	Active     bool   `json:"active"`
}

func planOut(p domain.Plan) planJSON {
	return planJSON{p.ID.String(), p.Name, string(p.Kind), string(p.Period), p.PriceMinor, p.SMSCredits, p.Active}
}

func (h *console) plans(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	ps, err := h.svc.Plans(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]planJSON, 0, len(ps))
	for _, p := range ps {
		out = append(out, planOut(p))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"plans": out})
}

type planBody struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Period     string `json:"period"`
	PriceMinor int64  `json:"price_minor"`
	SMSCredits int64  `json:"sms_credits"`
	Active     bool   `json:"active"`
}

// savePlan creates or changes the plan whose id is in the path: the page makes the id, so a repeated
// request changes nothing twice.
func (h *console) savePlan(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b planBody
	if !decode(w, r, &b) {
		return
	}
	p, err := h.svc.SavePlan(r.Context(), domain.PlanInput{ID: id, Name: b.Name, Kind: b.Kind, Period: b.Period, PriceMinor: b.PriceMinor, SMSCredits: b.SMSCredits, Active: b.Active})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, planOut(p))
}

type itemJSON struct {
	ID            string  `json:"id"`
	PlanID        string  `json:"plan_id"`
	PlanName      string  `json:"plan_name"`
	Kind          string  `json:"kind"`
	Period        string  `json:"period"`
	PriceMinor    int64   `json:"price_minor"`
	OverrideMinor *int64  `json:"price_override_minor"`
	StartsOn      string  `json:"starts_on"`
	EndsOn        *string `json:"ends_on"`
	BilledThrough *string `json:"billed_through"`
}

type summaryJSON struct {
	ID           string  `json:"id"`
	Clinic       string  `json:"clinic_id"`
	Slug         string  `json:"slug"`
	PeriodStart  string  `json:"period_start"`
	PeriodEnd    string  `json:"period_end"`
	Number       string  `json:"number,omitempty"`
	Status       string  `json:"status"`
	TotalMinor   int64   `json:"total_minor"`
	BalanceMinor int64   `json:"balance_minor"`
	DueDate      *string `json:"due_date"`
	CreatedAt    string  `json:"created_at"`
}

func summaryOut(s domain.InvoiceSummary) summaryJSON {
	return summaryJSON{s.ID.String(), s.Clinic.String(), s.Slug, day(s.PeriodStart), day(s.PeriodEnd), s.Number, string(s.Status),
		s.TotalMinor, s.BalanceMinor, dayPtr(s.DueDate), stamp(s.CreatedAt)}
}

func (h *console) clinicBilling(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	cb, err := h.svc.ClinicBilling(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	items := make([]itemJSON, 0, len(cb.Account.Items))
	for _, ip := range cb.Account.Items {
		it := ip.Item
		items = append(items, itemJSON{it.ID.String(), it.PlanID.String(), ip.Plan.Name, string(ip.Plan.Kind), string(ip.Plan.Period), it.Price(ip.Plan),
			it.Override, day(it.StartsOn), dayPtr(it.EndsOn), dayPtr(it.BilledThrough)})
	}
	invoices := make([]summaryJSON, 0, len(cb.Invoices))
	for _, s := range cb.Invoices {
		invoices = append(invoices, summaryOut(s))
	}
	var billingDay any
	if cb.Account.BillingDay != 0 {
		billingDay = cb.Account.BillingDay
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{
		"clinic_id": cb.Clinic.String(), "slug": cb.Slug, "kind": string(cb.Kind), "status": string(cb.Status),
		"billing_day": billingDay, "items": items, "invoices": invoices, "owing_minor": cb.OwingMinor, "days_late": cb.LateDays,
	})
}

func (h *console) setBillingDay(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b struct {
		BillingDay int `json:"billing_day"`
	}
	if !decode(w, r, &b) {
		return
	}
	if err := h.svc.SetBillingDay(r.Context(), id, b.BillingDay); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]int{"billing_day": b.BillingDay})
}

type itemBody struct {
	PlanID        string `json:"plan_id"`
	OverrideMinor *int64 `json:"price_override_minor"`
	StartsOn      string `json:"starts_on"`
	EndsOn        string `json:"ends_on"`
}

func (h *console) saveItem(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	clinic, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	item, err := ids.Parse(r.PathValue("item"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b itemBody
	if !decode(w, r, &b) {
		return
	}
	plan, err := ids.Parse(b.PlanID)
	if err != nil {
		plan = ids.ID{} // the form's own validation says so with every other problem
	}
	it, err := h.svc.SaveItem(r.Context(), clinic, domain.SubscriptionInput{ID: item, PlanID: plan, Override: b.OverrideMinor, StartsOn: b.StartsOn, EndsOn: b.EndsOn})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"id": it.ID.String(), "plan_id": it.PlanID.String(), "starts_on": day(it.StartsOn), "ends_on": dayPtr(it.EndsOn)})
}

func (h *console) invoices(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	q := r.URL.Query()
	f := domain.InvoiceFilter{Status: domain.InvoiceStatus(q.Get("status")), Overdue: q.Get("overdue") == "1"}
	if v := q.Get("clinic"); v != "" {
		id, err := ids.Parse(v)
		if err != nil {
			httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
			return
		}
		f.Clinic = id
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
			return
		}
		f.Limit = n
	}
	list, err := h.svc.Invoices(r.Context(), f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]summaryJSON, 0, len(list))
	for _, s := range list {
		out = append(out, summaryOut(s))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"invoices": out})
}

type lineJSON struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	Quantity    int    `json:"quantity"`
	UnitMinor   int64  `json:"unit_minor"`
	AmountMinor int64  `json:"amount_minor"`
	SMSCredits  int64  `json:"sms_credits,omitempty"`
}

type paymentJSON struct {
	ID          string `json:"id"`
	AmountMinor int64  `json:"amount_minor"`
	Method      string `json:"method"`
	Reference   string `json:"reference"`
	ReceivedOn  string `json:"received_on"`
	RecordedAt  string `json:"recorded_at"`
}

type creditJSON struct {
	ID          string `json:"id"`
	Number      string `json:"number"`
	AmountMinor int64  `json:"amount_minor"`
	Reason      string `json:"reason"`
	IssuedOn    string `json:"issued_on"`
}

func invoiceOut(inv domain.Invoice, slug string) map[string]any {
	lines := make([]lineJSON, 0, len(inv.Lines))
	for _, l := range inv.Lines {
		lines = append(lines, lineJSON{l.ID.String(), string(l.Kind), l.Description, l.Quantity, l.UnitMinor, l.AmountMinor, l.SMSCredits})
	}
	pays := make([]paymentJSON, 0, len(inv.Payments))
	for _, p := range inv.Payments {
		pays = append(pays, paymentJSON{p.ID.String(), p.AmountMinor, string(p.Method), p.Reference, day(p.ReceivedOn), stamp(p.At)})
	}
	credits := make([]creditJSON, 0, len(inv.Credits))
	for _, c := range inv.Credits {
		credits = append(credits, creditJSON{c.ID.String(), c.Number, c.AmountMinor, c.Reason, day(c.IssuedOn)})
	}
	return map[string]any{
		"id": inv.ID.String(), "clinic_id": inv.Clinic.String(), "slug": slug, "number": inv.Number, "status": string(inv.Status),
		"currency": inv.Currency, "period_start": day(inv.PeriodStart), "period_end": day(inv.PeriodEnd),
		"issue_date": dayPtr(inv.IssueDate), "due_date": dayPtr(inv.DueDate), "total_minor": inv.TotalMinor,
		"paid_minor": inv.Paid(), "credited_minor": inv.Credited(), "balance_minor": inv.Balance(),
		"lines": lines, "payments": pays, "credit_notes": credits, "created_at": stamp(inv.CreatedAt),
	}
}

func (h *console) invoice(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	inv, slug, err := h.svc.Invoice(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, invoiceOut(inv, slug))
}

func (h *console) nextNumber(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	n, err := h.svc.NextInvoiceNumber(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]string{"next_number": n})
}

// generate runs the billing-day batch now. It makes drafts only; nothing is numbered or sent.
func (h *console) generate(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var b struct {
		On string `json:"on"`
	}
	if !decode(w, r, &b) {
		return
	}
	var on time.Time
	if b.On != "" {
		d, ok := domain.ParseDay(b.On)
		if !ok {
			httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
			return
		}
		on = d
	}
	rep, err := h.svc.GenerateInvoices(r.Context(), on)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	drafted := make([]string, 0, len(rep.Drafted))
	for _, inv := range rep.Drafted {
		drafted = append(drafted, inv.ID.String())
	}
	failed := make([]string, 0, len(rep.Failed))
	for _, f := range rep.Failed {
		failed = append(failed, f.Clinic.String())
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"on": day(rep.On), "drafted": drafted, "failed_clinics": failed})
}

type linesBody struct {
	Lines []struct {
		Kind        string `json:"kind"`
		Description string `json:"description"`
		Quantity    int    `json:"quantity"`
		UnitMinor   int64  `json:"unit_minor"`
		SMSCredits  int64  `json:"sms_credits"`
	} `json:"lines"`
}

func (h *console) editDraft(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b linesBody
	if !decode(w, r, &b) {
		return
	}
	in := make([]domain.LineInput, 0, len(b.Lines))
	for _, l := range b.Lines {
		in = append(in, domain.LineInput{Kind: l.Kind, Description: l.Description, Quantity: l.Quantity, UnitMinor: l.UnitMinor, SMSCredits: l.SMSCredits})
	}
	inv, err := h.svc.EditDraft(r.Context(), id, in)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, invoiceOut(inv, ""))
}

func (h *console) voidDraft(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	if err := h.svc.VoidDraft(r.Context(), id); err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": string(domain.InvoiceVoid)})
}

// issue numbers and issues a batch of drafts, all or none. expected_first is the number the page
// showed the operator; another issue in between makes it stale.
func (h *console) issue(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var b struct {
		IDs           []string `json:"ids"`
		ExpectedFirst string   `json:"expected_first"`
	}
	if !decode(w, r, &b) {
		return
	}
	drafts := make([]ids.ID, 0, len(b.IDs))
	for _, s := range b.IDs {
		id, err := ids.Parse(s)
		if err != nil {
			httpx.Error(w, r, http.StatusUnprocessableEntity, "invalid")
			return
		}
		drafts = append(drafts, id)
	}
	issued, err := h.svc.IssueInvoices(r.Context(), drafts, b.ExpectedFirst)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]map[string]string, 0, len(issued))
	for _, inv := range issued {
		out = append(out, map[string]string{"id": inv.ID.String(), "number": inv.Number})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"issued": out})
}

func settledOut(s app.Settled) map[string]any {
	out := map[string]any{"invoice": invoiceOut(s.Invoice, ""), "clinic_status": string(s.Clinic.To), "clinic_status_changed": s.Clinic.Changed()}
	if s.Credit != nil {
		out["credit_number"] = s.Credit.Number
	}
	return out
}

func (h *console) payment(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b struct {
		AmountMinor int64  `json:"amount_minor"`
		Method      string `json:"method"`
		Reference   string `json:"reference"`
		ReceivedOn  string `json:"received_on"`
	}
	if !decode(w, r, &b) {
		return
	}
	res, err := h.svc.RecordPayment(r.Context(), id, domain.PaymentInput{AmountMinor: b.AmountMinor, Method: b.Method, Reference: b.Reference, ReceivedOn: b.ReceivedOn})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, settledOut(res))
}

func (h *console) creditNote(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b struct {
		AmountMinor int64  `json:"amount_minor"`
		Reason      string `json:"reason"`
	}
	if !decode(w, r, &b) {
		return
	}
	res, err := h.svc.IssueCreditNote(r.Context(), id, b.AmountMinor, b.Reason)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, settledOut(res))
}

type lifecycleBody struct {
	Reason string `json:"reason"`
	Note   string `json:"note"`
}

func (h *console) lifecycleAnswer(w http.ResponseWriter, t domain.Transition) {
	httpx.JSON(w, http.StatusOK, map[string]any{"from": string(t.From), "status": string(t.To), "reason": string(t.Reason), "mode": string(t.Mode)})
}

// suspend suspends a clinic for cause or incident.
func (h *console) suspend(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b lifecycleBody
	if !decode(w, r, &b) {
		return
	}
	t, err := h.svc.SuspendClinic(r.Context(), id, domain.Reason(b.Reason), b.Note)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.lifecycleAnswer(w, t)
}

// reinstate brings a clinic suspended for cause or incident back.
func (h *console) reinstate(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	id, err := ids.Parse(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, r, http.StatusNotFound, "not_found")
		return
	}
	var b lifecycleBody
	if !decode(w, r, &b) {
		return
	}
	t, err := h.svc.ReinstateClinic(r.Context(), id, b.Note)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.lifecycleAnswer(w, t)
}
