package wiring_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// newBillingEnv is the console process with the clock in a year no real invoice is in (the numbers are
// per year, so the test owns the counter of that year and leaves it as it found it).
func newBillingEnv(t *testing.T, clk *clock.Fake) *consoleEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	testkit.Exclusive(t, owner, "tenancy.billing") // the batch looks at every clinic: no other package's billing test at the same time
	reset := func() {
		_, _ = owner.Exec(context.Background(), `DELETE FROM tenancy.invoice_counter WHERE year = 2160`)
		_, _ = owner.Exec(context.Background(), `DELETE FROM tenancy.plan WHERE name LIKE 'test-wiring-%'`)
	}
	reset()
	t.Cleanup(reset)

	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{9}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	pool := asRole(t, "console_role")
	trail, err := audit.New(audit.Deps{Pool: pool, Hasher: hasher})
	if err != nil {
		t.Fatal(err)
	}
	e := &consoleEnv{t: t, owner: owner, kc: &stubKeycloak{}, ident: &recordingIdentity{}, now: clk.Now}
	e.mod, err = wiring.Tenancy(wiring.TenancyDeps{
		Clock: clk, Vault: &memVault{},
		Console: &tenancy.ConsoleDeps{
			Pool: pool, Identity: e.ident,
			SignIn: &tenancy.SignInDeps{OIDC: wiring.ConsoleOIDC(consoleOIDCAdapter{e.kc}), Facts: wiring.ConsoleFacts(trail.Audit()), Hasher: hasher, WebBase: consoleWeb},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.h = wiring.ConsoleHandler(nil, e.mod)
	return e
}

func (e *consoleEnv) status(id ids.ID) (status, reason string) {
	e.t.Helper()
	var r *string
	if err := e.owner.QueryRow(context.Background(), `SELECT status::text, status_reason::text FROM tenancy.clinic WHERE clinic_id = $1`, id).Scan(&status, &r); err != nil {
		e.t.Fatal(err)
	}
	if r != nil {
		reason = *r
	}
	return status, reason
}

func (e *consoleEnv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.owner.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestFromAPlanToAnInvoiceToAPaymentOnTheRealDatabaseAndTheClockInBetween(t *testing.T) {
	clk := clock.NewFake(time.Date(2160, 3, 10, 9, 0, 0, 0, time.UTC))
	e := newBillingEnv(t, clk)
	subject := newSubject()
	op := e.addOperator(subject)
	cookie, problem := e.signIn(subject, clk.Now(), true)
	if cookie == "" {
		t.Fatalf("sign-in refused: %q", problem)
	}

	id := ids.New()
	t.Cleanup(func() { (&tenancyEnv{t: t, owner: e.owner}).remove(id) })
	created := e.do("POST", "/v1/platform/clinics", cookie, map[string]any{
		"id": id.String(), "slug": "bill-" + id.String()[24:], "kind": "REAL", "legal_name": "Mercy Medical Services Ltd",
		"display_name": "Mercy Clinic", "owner_email": "owner@mercy.example",
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	(&tenancyEnv{t: t, owner: e.owner}).setStatus(id, "ACTIVE") // opening a clinic is S3's story, not this one's
	base := "/v1/platform/clinics/" + id.String()

	fee, sms := ids.New(), ids.New()
	for _, p := range []struct {
		id    ids.ID
		body  map[string]any
		check string
	}{
		{fee, map[string]any{"name": "test-wiring-fee", "kind": "PLATFORM", "period": "MONTHLY", "price_minor": 5_000_00, "active": true}, "fee"},
		{sms, map[string]any{"name": "test-wiring-sms", "kind": "SMS", "period": "MONTHLY", "price_minor": 1_500_00, "sms_credits": 1000, "active": true}, "sms"},
	} {
		if w := e.do("PUT", "/v1/platform/plans/"+p.id.String(), cookie, p.body); w.Code != 200 {
			t.Fatalf("plan %s: %d %s", p.check, w.Code, w.Body.String())
		}
	}
	for _, p := range []ids.ID{fee, sms} {
		w := e.do("PUT", base+"/subscription/"+ids.New().String(), cookie, map[string]any{"plan_id": p.String(), "starts_on": "2160-02-01"})
		if w.Code != 200 {
			t.Fatalf("subscribe: %d %s", w.Code, w.Body.String())
		}
	}
	if w := e.do("GET", base+"/billing", cookie, nil); w.Code != 200 || w.json(t)["billing_day"] != float64(10) {
		t.Fatalf("billing: %d %s", w.Code, w.Body.String())
	}

	// The jobs, as the console process runs them with no operator, draft the day's invoice once.
	jobs := e.mod.BillingJobs()
	rep, err := jobs.RunJobs(context.Background())
	if err != nil || rep.Drafted != 1 || rep.Failures != 0 {
		t.Fatalf("the jobs: %+v, %v", rep, err)
	}
	if rep, err = jobs.RunJobs(context.Background()); err != nil || rep.Drafted != 0 {
		t.Fatalf("the jobs again: %+v, %v", rep, err)
	}
	list := e.do("GET", "/v1/platform/invoices?clinic="+id.String(), cookie, nil).json(t)["invoices"].([]any)
	if len(list) != 1 {
		t.Fatalf("invoices: %v", list)
	}
	inv := list[0].(map[string]any)["id"].(string)

	next := e.do("GET", "/v1/platform/invoices/next-number", cookie, nil).json(t)["next_number"]
	if next != "AP-INV-2160-000001" {
		t.Fatalf("the first number of the year: %v", next)
	}
	w := e.do("POST", "/v1/platform/invoices/issue", cookie, map[string]any{"ids": []string{inv}, "expected_first": next})
	if w.Code != 200 {
		t.Fatalf("issue: %d %s", w.Code, w.Body.String())
	}
	d := e.do("GET", "/v1/platform/invoices/"+inv, cookie, nil).json(t)
	if d["status"] != "ISSUED" || d["number"] != "AP-INV-2160-000001" || d["total_minor"] != float64(6_500_00) || d["due_date"] != "2160-03-17" {
		t.Fatalf("the invoice: %v", d)
	}

	// The invoice cannot be rewritten by the console's own role, whatever the code above it says.
	if _, err := e.owner.Exec(context.Background(), `UPDATE tenancy.invoice SET total_minor = 1 WHERE invoice_id = $1`, inv); err == nil {
		t.Error("an issued invoice's total was rewritten")
	}

	// Eight days after the due date the clinic is past due, and the clinic is told once.
	clk.Set(time.Date(2160, 3, 18, 9, 0, 0, 0, time.UTC))
	if rep, err = jobs.RunJobs(context.Background()); err != nil || len(rep.Changed) != 1 || rep.Reminders != 1 {
		t.Fatalf("a day late: %+v, %v", rep, err)
	}
	if st, _ := e.status(id); st != "PAST_DUE" {
		t.Errorf("status %s", st)
	}
	clk.Set(time.Date(2160, 3, 31, 9, 0, 0, 0, time.UTC))
	if rep, err = jobs.RunJobs(context.Background()); err != nil || len(rep.Changed) != 1 {
		t.Fatalf("fourteen days late: %+v, %v", rep, err)
	}
	if st, why := e.status(id); st != "SUSPENDED" || why != "NONPAYMENT" {
		t.Errorf("status %s for %s", st, why)
	}
	if n := e.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'invoice.overdue'`, id); n != 2 {
		t.Errorf("%d reminders in the outbox, want the 1-day one and then the latest (7-day) one, not the 3-day one it skipped", n)
	}

	// The operator records the payment; the clinic is back in the same step, and the money is on the trail.
	cookie, problem = e.signIn(subject, clk.Now(), true) // the session of the 10th has long since ended
	if cookie == "" {
		t.Fatalf("sign-in refused: %q", problem)
	}
	pay := map[string]any{"amount_minor": 6_500_00, "method": "MPESA", "reference": "SLK3J7H2QX", "received_on": "2160-03-31"}
	if w := e.do("POST", "/v1/platform/invoices/"+inv+"/payments", cookie, pay); w.Code != http.StatusCreated {
		t.Fatalf("payment: %d %s", w.Code, w.Body.String())
	}
	if w := e.do("POST", "/v1/platform/invoices/"+inv+"/payments", cookie, pay); w.Code != 409 {
		t.Errorf("the same payment twice: %d %s", w.Code, w.Body.String())
	}
	if st, _ := e.status(id); st != "ACTIVE" {
		t.Errorf("status %s after paying", st)
	}
	if n := e.count(`SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'invoice.paid' AND payload->'sms_lines' IS NOT NULL`, id); n != 1 {
		t.Errorf("%d invoice.paid events", n)
	}
	reasons := e.count(`SELECT count(*) FROM tenancy.status_history WHERE clinic_id = $1 AND reason IN ('OVERDUE', 'NONPAYMENT', 'PAID')`, id)
	if reasons != 3 {
		t.Errorf("%d clock transitions in the history", reasons)
	}

	var actions []string
	for _, r := range e.platformTrail(op) {
		actions = append(actions, r.Action)
	}
	want := []string{"tenancy.console.login.succeeded", "tenancy.clinic.create_requested", "tenancy.plan.changed", "tenancy.plan.changed",
		"tenancy.clinic.subscription_changed", "tenancy.clinic.subscription_changed", "tenancy.invoice.issued", "tenancy.console.login.succeeded", "tenancy.invoice.payment_recorded"}
	if strings.Join(actions, ",") != strings.Join(want, ",") {
		t.Errorf("the platform's trail:\n got %v\nwant %v", actions, want)
	}
}

func TestTheClinicSideOfTheDatabaseSeesBillingOnlyThroughItsColumnsAndItsOwnClinic(t *testing.T) {
	clk := clock.NewFake(time.Date(2160, 4, 10, 9, 0, 0, 0, time.UTC))
	e := newBillingEnv(t, clk)
	subject := newSubject()
	e.addOperator(subject)
	cookie, _ := e.signIn(subject, clk.Now(), true)
	id := ids.New()
	t.Cleanup(func() { (&tenancyEnv{t: t, owner: e.owner}).remove(id) })
	if w := e.do("POST", "/v1/platform/clinics", cookie, map[string]any{
		"id": id.String(), "slug": "side-" + id.String()[24:], "kind": "REAL", "legal_name": "L", "display_name": "D", "owner_email": "o@side.example",
	}); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	app := asRole(t, "app_role")
	for _, q := range []string{
		`SELECT pdf_object_key FROM tenancy.invoice`, `SELECT recorded_by FROM tenancy.invoice_payment`, `SELECT issued_by FROM tenancy.credit_note`,
		`SELECT price_minor FROM tenancy.plan`, `SELECT next FROM tenancy.invoice_counter`, `UPDATE tenancy.invoice SET total_minor = 0`,
	} {
		if _, err := app.Exec(context.Background(), q); err == nil {
			t.Errorf("the clinic side could run %q", q)
		}
	}
}
