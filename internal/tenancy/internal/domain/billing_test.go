package domain_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

func d(y int, m time.Month, day int) time.Time { return time.Date(y, m, day, 0, 0, 0, 0, time.UTC) }

func TestTheDayIsTheDateInKenyaNotInUTC(t *testing.T) {
	// 22:30 UTC on the 31st is 01:30 on the 1st at Nairobi.
	got := domain.Day(time.Date(2026, 12, 31, 22, 30, 0, 0, time.UTC))
	if !got.Equal(d(2027, 1, 1)) {
		t.Errorf("Day = %v", got)
	}
	// 20:59 UTC is still the same day there.
	if got := domain.Day(time.Date(2026, 12, 31, 20, 59, 0, 0, time.UTC)); !got.Equal(d(2026, 12, 31)) {
		t.Errorf("Day = %v", got)
	}
	// A time given in another zone is read as the instant it is.
	if got := domain.Day(time.Date(2026, 3, 1, 0, 30, 0, 0, time.FixedZone("x", 3600))); !got.Equal(d(2026, 3, 1)) {
		t.Errorf("Day = %v", got)
	}
}

func TestParseDayTakesOnlyARealDate(t *testing.T) {
	for in, ok := range map[string]bool{"2026-12-01": true, "2026-02-29": false, "2026-13-01": false, "01/12/2026": false, "": false, "2026-12-01T00:00:00Z": false} {
		if _, got := domain.ParseDay(in); got != ok {
			t.Errorf("ParseDay(%q) = %v", in, got)
		}
	}
}

func TestACycleStartsOnTheBillingDayAndRunsToTheNextOne(t *testing.T) {
	for _, tc := range []struct {
		day   int
		on    time.Time
		start time.Time
	}{
		{5, d(2026, 12, 12), d(2026, 12, 5)},
		{5, d(2026, 12, 5), d(2026, 12, 5)},
		{5, d(2026, 12, 4), d(2026, 11, 5)},
		{1, d(2026, 12, 1), d(2026, 12, 1)},
		{28, d(2026, 3, 1), d(2026, 2, 28)},
		{28, d(2027, 1, 10), d(2026, 12, 28)},
		// The end of a year, and a time late in the evening that is already tomorrow in Kenya.
		{15, time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC), d(2026, 12, 15)},
		{1, time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC), d(2027, 1, 1)},
	} {
		got := domain.CycleStart(tc.day, tc.on)
		if !got.Equal(tc.start) {
			t.Errorf("CycleStart(%d, %v) = %v, want %v", tc.day, tc.on, got, tc.start)
		}
		if end := domain.CycleEnd(got); end.Day() != tc.day || !end.After(got) {
			t.Errorf("CycleEnd(%v) = %v", got, end)
		}
	}
}

func TestOnlyDaysOneToTwentyEightAreBillingDays(t *testing.T) {
	for day, ok := range map[int]bool{-1: false, 0: false, 1: true, 15: true, 28: true, 29: false, 31: false} {
		if domain.ValidBillingDay(day) != ok {
			t.Errorf("ValidBillingDay(%d) = %v", day, !ok)
		}
	}
}

var (
	platformPlan = domain.Plan{ID: ids.New(), Name: "Platform fee", Kind: domain.PlanPlatform, Period: domain.Monthly, PriceMinor: 5_000_00, Active: true}
	yearlyPlan   = domain.Plan{ID: ids.New(), Name: "Platform fee, yearly", Kind: domain.PlanPlatform, Period: domain.Yearly, PriceMinor: 50_000_00, Active: true}
	setupPlan    = domain.Plan{ID: ids.New(), Name: "Setup fee", Kind: domain.PlanSetup, Period: domain.Once, PriceMinor: 20_000_00, Active: true}
	smsPlan      = domain.Plan{ID: ids.New(), Name: "SMS 1000", Kind: domain.PlanSMS, Period: domain.Monthly, PriceMinor: 1_500_00, SMSCredits: 1000, Active: true}
)

func item(p domain.Plan, starts time.Time) domain.ItemPlan {
	return domain.ItemPlan{Item: domain.SubscriptionItem{ID: ids.New(), PlanID: p.ID, StartsOn: starts}, Plan: p}
}

func TestTheBatchDraftsWhatIsDueInTheCycleAndNothingTwice(t *testing.T) {
	monthly, setup, sms := item(platformPlan, d(2026, 11, 1)), item(setupPlan, d(2026, 11, 1)), item(smsPlan, d(2026, 11, 1))
	items := []domain.ItemPlan{monthly, setup, sms}

	start, end, lines := domain.PlanDraft(5, items, d(2026, 12, 12))
	if !start.Equal(d(2026, 12, 5)) || !end.Equal(d(2027, 1, 5)) {
		t.Fatalf("period %v to %v", start, end)
	}
	if len(lines) != 3 {
		t.Fatalf("%d lines: %+v", len(lines), lines)
	}
	kinds := []domain.LineKind{lines[0].Kind, lines[1].Kind, lines[2].Kind}
	if !slices.Equal(kinds, []domain.LineKind{domain.LinePlatform, domain.LineSetup, domain.LineSMSPlan}) {
		t.Errorf("kinds %v", kinds)
	}
	if lines[0].AmountMinor != 5_000_00 || lines[1].AmountMinor != 20_000_00 || lines[2].SMSCredits != 1000 {
		t.Errorf("lines %+v", lines)
	}
	if lines[0].Description != "Platform fee, 5 Dec 2026 to 4 Jan 2027" {
		t.Errorf("description %q", lines[0].Description)
	}
	if !lines[0].NewBilledThrough.Equal(d(2027, 1, 5)) || lines[0].PrevBilledThrough != nil {
		t.Errorf("billed through %+v", lines[0])
	}

	// The same cycle, once the items remember what was billed: nothing is due, apart from nothing at all.
	for i := range items {
		through := lines[i].NewBilledThrough
		items[i].Item.BilledThrough = &through
	}
	if _, _, again := domain.PlanDraft(5, items, d(2026, 12, 20)); len(again) != 0 {
		t.Errorf("the same cycle billed again: %+v", again)
	}
	// The next cycle bills the recurring fees but never the setup fee again.
	_, _, next := domain.PlanDraft(5, items, d(2027, 1, 6))
	if len(next) != 2 || next[0].Kind != domain.LinePlatform || next[1].Kind != domain.LineSMSPlan {
		t.Errorf("next cycle: %+v", next)
	}
	if next[0].PrevBilledThrough == nil || !next[0].PrevBilledThrough.Equal(d(2027, 1, 5)) {
		t.Errorf("prev %+v", next[0].PrevBilledThrough)
	}
}

func TestAnItemIsBilledOnlyWhileItRunsAndAtItsOwnPrice(t *testing.T) {
	notYet := item(platformPlan, d(2027, 1, 5)) // starts in the next cycle
	over := item(platformPlan, d(2026, 6, 1))
	end := d(2026, 12, 4) // ended the day before the cycle began
	over.Item.EndsOn = &end
	lastDay := item(platformPlan, d(2026, 6, 1))
	until := d(2026, 12, 5) // its last day is the cycle's first
	lastDay.Item.EndsOn = &until
	special := item(platformPlan, d(2026, 6, 1))
	price := int64(3_000_00)
	special.Item.Override = &price
	free := item(platformPlan, d(2026, 6, 1))
	zero := int64(0)
	free.Item.Override = &zero

	_, _, lines := domain.PlanDraft(5, []domain.ItemPlan{notYet, over, lastDay, special, free}, d(2026, 12, 12))
	if len(lines) != 3 {
		t.Fatalf("%d lines: %+v", len(lines), lines)
	}
	if lines[0].ItemID != lastDay.Item.ID || lines[1].UnitMinor != 3_000_00 || lines[2].AmountMinor != 0 {
		t.Errorf("lines %+v", lines)
	}
}

func TestAClinicTakenOnMidCycleStartsPayingWithTheNextCycleAndAYearIsBilledWhole(t *testing.T) {
	joined := item(platformPlan, d(2026, 12, 8))
	if _, _, lines := domain.PlanDraft(5, []domain.ItemPlan{joined}, d(2026, 12, 12)); len(lines) != 0 {
		t.Errorf("a monthly fee billed for the part of the month before the clinic started: %+v", lines)
	}
	if _, _, lines := domain.PlanDraft(5, []domain.ItemPlan{joined}, d(2027, 1, 5)); len(lines) != 1 {
		t.Errorf("the first full cycle: %+v", lines)
	}
	// A one-off fee is billed in the cycle it falls in, mid-cycle or not.
	if _, _, lines := domain.PlanDraft(5, []domain.ItemPlan{item(setupPlan, d(2026, 12, 8))}, d(2026, 12, 12)); len(lines) != 1 {
		t.Errorf("setup fee: %+v", lines)
	}
	// Not before it exists.
	if _, _, lines := domain.PlanDraft(5, []domain.ItemPlan{item(setupPlan, d(2027, 1, 5))}, d(2026, 12, 12)); len(lines) != 0 {
		t.Errorf("a setup fee billed ahead of its day: %+v", lines)
	}

	y := item(yearlyPlan, d(2026, 6, 1))
	_, _, lines := domain.PlanDraft(5, []domain.ItemPlan{y}, d(2026, 12, 12))
	if len(lines) != 1 || !lines[0].NewBilledThrough.Equal(d(2027, 12, 5)) || lines[0].Description != "Platform fee, yearly, 5 Dec 2026 to 4 Dec 2027" {
		t.Fatalf("yearly: %+v", lines)
	}
	through := lines[0].NewBilledThrough
	y.Item.BilledThrough = &through
	// Eleven cycles later nothing is due; the twelfth bills again.
	if _, _, got := domain.PlanDraft(5, []domain.ItemPlan{y}, d(2027, 11, 20)); len(got) != 0 {
		t.Errorf("a yearly fee billed inside its year: %+v", got)
	}
	if _, _, got := domain.PlanDraft(5, []domain.ItemPlan{y}, d(2027, 12, 6)); len(got) != 1 {
		t.Errorf("a yearly fee not billed when the year is up: %+v", got)
	}
}

func TestWhatAClinicOwesIsNeverBelowZero(t *testing.T) {
	for _, tc := range []struct {
		total, paid, credited, balance int64
		status                         domain.InvoiceStatus
	}{
		{1000, 0, 0, 1000, domain.InvoiceIssued},
		{1000, 400, 0, 600, domain.InvoiceIssued},
		{1000, 400, 100, 500, domain.InvoiceIssued},
		{1000, 1000, 0, 0, domain.InvoicePaid},
		{1000, 600, 400, 0, domain.InvoicePaid},
		// Paid and later wiped out by a credit note: the money was paid, so the invoice stays paid.
		{1000, 1000, 1000, 0, domain.InvoicePaid},
		// Credited in full before anything was paid: cancelled.
		{1000, 0, 1000, 0, domain.InvoiceVoid},
		{0, 0, 0, 0, domain.InvoiceVoid},
	} {
		if got := domain.Balance(tc.total, tc.paid, tc.credited); got != tc.balance {
			t.Errorf("Balance(%d, %d, %d) = %d", tc.total, tc.paid, tc.credited, got)
		}
		if got := domain.Settle(tc.total, tc.paid, tc.credited); got != tc.status {
			t.Errorf("Settle(%d, %d, %d) = %s, want %s", tc.total, tc.paid, tc.credited, got, tc.status)
		}
	}
}

func TestAnInvoiceKnowsWhatIsOwedAndHowLateItIs(t *testing.T) {
	due := d(2026, 12, 12)
	inv := domain.Invoice{Status: domain.InvoiceIssued, TotalMinor: 1000, DueDate: &due,
		Payments: []domain.Payment{{AmountMinor: 300}, {AmountMinor: 200}}, Credits: []domain.CreditNote{{AmountMinor: 100}}}
	if inv.Paid() != 500 || inv.Credited() != 100 || inv.Balance() != 400 || !inv.Owing() {
		t.Errorf("paid %d credited %d balance %d", inv.Paid(), inv.Credited(), inv.Balance())
	}
	for today, want := range map[time.Time]int{d(2026, 12, 11): 0, d(2026, 12, 12): 0, d(2026, 12, 13): 1, d(2026, 12, 26): 14} {
		if got := inv.DaysLate(today); got != want {
			t.Errorf("DaysLate(%v) = %d, want %d", today, got, want)
		}
	}
	// Only an issued invoice with something owing can be late.
	paid := inv
	paid.Status = domain.InvoicePaid
	settled := inv
	settled.Payments = []domain.Payment{{AmountMinor: 900}}
	draft := inv
	draft.Status, draft.DueDate = domain.InvoiceDraft, nil
	for name, x := range map[string]domain.Invoice{"paid": paid, "settled": settled, "draft": draft} {
		if x.DaysLate(d(2027, 1, 1)) != 0 || x.Owing() && name != "settled" && name != "paid" {
			t.Errorf("%s invoice is late or owing", name)
		}
	}
}

func TestInvoiceNumbersAreFixedWidthPerSeriesAndYear(t *testing.T) {
	if got := domain.Number(domain.SeriesInvoice, 2026, 1); got != "AP-INV-2026-000001" {
		t.Errorf("%q", got)
	}
	if got := domain.Number(domain.SeriesCreditNote, 2027, 123456); got != "AP-CN-2027-123456" {
		t.Errorf("%q", got)
	}
}

func TestThePlanFormSaysEverythingThatIsWrong(t *testing.T) {
	ok := domain.PlanInput{ID: ids.New(), Name: "  Platform fee  ", Kind: "PLATFORM", Period: "YEARLY", PriceMinor: 100, Active: true}
	if p, err := ok.Clean(); err != nil || p.Name != "Platform fee" || p.Kind != domain.PlanPlatform || p.Period != domain.Yearly {
		t.Fatalf("a good plan: %+v, %v", p, err)
	}
	if p, err := (domain.PlanInput{ID: ids.New(), Name: "SMS", Kind: "SMS", Period: "MONTHLY", PriceMinor: 0, SMSCredits: 500}).Clean(); err != nil || p.SMSCredits != 500 || p.Active {
		t.Errorf("a free SMS plan: %+v, %v", p, err)
	}
	for name, tc := range map[string]struct {
		in     domain.PlanInput
		fields []string
	}{
		"nothing":             {domain.PlanInput{}, []string{"id", "name", "kind"}},
		"setup monthly":       {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "SETUP", Period: "MONTHLY"}, []string{"period"}},
		"platform once":       {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "PLATFORM", Period: "ONCE"}, []string{"period"}},
		"sms yearly":          {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "SMS", Period: "YEARLY", SMSCredits: 1}, []string{"period"}},
		"negative price":      {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "SETUP", Period: "ONCE", PriceMinor: -1}, []string{"price_minor"}},
		"absurd price":        {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "SETUP", Period: "ONCE", PriceMinor: domain.MaxPriceMinor + 1}, []string{"price_minor"}},
		"sms without credits": {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "SMS", Period: "MONTHLY"}, []string{"sms_credits"}},
		"credits on setup":    {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "SETUP", Period: "ONCE", SMSCredits: 5}, []string{"sms_credits"}},
		"unknown kind":        {domain.PlanInput{ID: ids.New(), Name: "x", Kind: "GOLD", Period: "ONCE"}, []string{"kind"}},
	} {
		_, err := tc.in.Clean()
		got := fieldsOf(t, err)
		for _, f := range tc.fields {
			if !slices.Contains(got, f) {
				t.Errorf("%s: %v does not name %q", name, got, f)
			}
		}
	}
}

func fieldsOf(t *testing.T, err error) []string {
	t.Helper()
	var v *domain.ValidationError
	if !errors.As(err, &v) || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("want a validation error, got %v", err)
	}
	var out []string
	for _, f := range v.Fields {
		out = append(out, f.Field)
	}
	return out
}

func TestTheSubscriptionFormChecksPriceAndDates(t *testing.T) {
	clinic, plan := ids.New(), ids.New()
	it, err := domain.SubscriptionInput{ID: ids.New(), PlanID: plan, StartsOn: "2026-12-01", EndsOn: "2027-12-01"}.Clean(clinic)
	if err != nil || it.Clinic != clinic || it.PlanID != plan || !it.StartsOn.Equal(d(2026, 12, 1)) || it.EndsOn == nil || it.Override != nil {
		t.Fatalf("%+v, %v", it, err)
	}
	if it.Price(domain.Plan{PriceMinor: 700}) != 700 {
		t.Error("the plan's price is the price")
	}
	own := int64(0)
	if it, _ := (domain.SubscriptionInput{ID: ids.New(), PlanID: plan, Override: &own, StartsOn: "2026-12-01"}).Clean(clinic); it.Price(domain.Plan{PriceMinor: 700}) != 0 {
		t.Error("a price of nothing agreed for the clinic is still its price")
	}
	neg, huge := int64(-1), int64(domain.MaxPriceMinor+1)
	for name, tc := range map[string]struct {
		in    domain.SubscriptionInput
		field string
	}{
		"no id":     {domain.SubscriptionInput{PlanID: plan, StartsOn: "2026-12-01"}, "id"},
		"no plan":   {domain.SubscriptionInput{ID: ids.New(), StartsOn: "2026-12-01"}, "plan_id"},
		"bad start": {domain.SubscriptionInput{ID: ids.New(), PlanID: plan, StartsOn: "1 Dec"}, "starts_on"},
		"bad end":   {domain.SubscriptionInput{ID: ids.New(), PlanID: plan, StartsOn: "2026-12-01", EndsOn: "soon"}, "ends_on"},
		"end first": {domain.SubscriptionInput{ID: ids.New(), PlanID: plan, StartsOn: "2026-12-01", EndsOn: "2026-11-30"}, "ends_on"},
		"negative":  {domain.SubscriptionInput{ID: ids.New(), PlanID: plan, StartsOn: "2026-12-01", Override: &neg}, "price_override_minor"},
		"too large": {domain.SubscriptionInput{ID: ids.New(), PlanID: plan, StartsOn: "2026-12-01", Override: &huge}, "price_override_minor"},
	} {
		if _, err := tc.in.Clean(clinic); !slices.Contains(fieldsOf(t, err), tc.field) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDraftLinesAreCheckedAndTheirAmountsWorkedOut(t *testing.T) {
	lines, total, err := domain.CleanLines([]domain.LineInput{
		{Kind: "PLATFORM", Description: " Platform fee ", Quantity: 1, UnitMinor: 5_000_00},
		{Kind: "ADJUSTMENT", Description: "Goodwill", Quantity: 2, UnitMinor: 250},
		{Kind: "SMS_PLAN", Description: "SMS", Quantity: 1, UnitMinor: 100, SMSCredits: 1000},
	})
	if err != nil || total != 5_000_00+500+100 || lines[0].Description != "Platform fee" || lines[1].AmountMinor != 500 || lines[2].SMSCredits != 1000 {
		t.Fatalf("%+v, %d, %v", lines, total, err)
	}
	if got, total, err := domain.CleanLines(nil); err != nil || len(got) != 0 || total != 0 {
		t.Errorf("no lines: %v %d %v", got, total, err)
	}
	_, _, err = domain.CleanLines([]domain.LineInput{
		{Kind: "PLATFORM", Description: "", Quantity: 1, UnitMinor: 1},
		{Kind: "FREE", Description: "x", Quantity: 1, UnitMinor: 1},
		{Kind: "PLATFORM", Description: "x", Quantity: 0, UnitMinor: 1},
		{Kind: "PLATFORM", Description: "x", Quantity: 1, UnitMinor: -5},
		{Kind: "PLATFORM", Description: "x", Quantity: 1, UnitMinor: 5, SMSCredits: 10},
	})
	got := fieldsOf(t, err)
	for _, want := range []string{"lines.0.description", "lines.1.kind", "lines.2.quantity", "lines.3.unit_minor", "lines.4.sms_credits"} {
		if !slices.Contains(got, want) {
			t.Errorf("%v does not name %s", got, want)
		}
	}
	tooMany := make([]domain.LineInput, domain.MaxLines+1)
	if _, _, err := domain.CleanLines(tooMany); !slices.Contains(fieldsOf(t, err), "lines") {
		t.Errorf("too many lines: %v", err)
	}
	big := []domain.LineInput{{Kind: "ADJUSTMENT", Description: "x", Quantity: 10000, UnitMinor: domain.MaxPriceMinor}}
	if _, _, err := domain.CleanLines(big); err == nil {
		t.Error("a total of a hundred billion shillings was accepted")
	}
}

func TestAPaymentIsCheckedAgainstTodayAndItsReference(t *testing.T) {
	today := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	amount, method, ref, on, err := domain.PaymentInput{AmountMinor: 500, Method: "MPESA", Reference: "  SLK3J7H2QX  ", ReceivedOn: "2026-12-11"}.Clean(today)
	if err != nil || amount != 500 || method != domain.PayMpesa || ref != "SLK3J7H2QX" || !on.Equal(d(2026, 12, 11)) {
		t.Fatalf("%d %s %q %v %v", amount, method, ref, on, err)
	}
	// The same day, and the oldest day allowed.
	for _, day := range []string{"2026-12-12", "2025-12-12"} {
		if _, _, _, _, err := (domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "RTGS 0001/2026", ReceivedOn: day}).Clean(today); err != nil {
			t.Errorf("%s: %v", day, err)
		}
	}
	for name, tc := range map[string]struct {
		in    domain.PaymentInput
		field string
	}{
		"method":     {domain.PaymentInput{AmountMinor: 1, Method: "CASH", Reference: "abc123", ReceivedOn: "2026-12-12"}, "method"},
		"no amount":  {domain.PaymentInput{Method: "BANK", Reference: "abc123", ReceivedOn: "2026-12-12"}, "amount_minor"},
		"negative":   {domain.PaymentInput{AmountMinor: -5, Method: "BANK", Reference: "abc123", ReceivedOn: "2026-12-12"}, "amount_minor"},
		"huge":       {domain.PaymentInput{AmountMinor: domain.MaxPriceMinor + 1, Method: "BANK", Reference: "abc123", ReceivedOn: "2026-12-12"}, "amount_minor"},
		"short ref":  {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "ab", ReceivedOn: "2026-12-12"}, "reference"},
		"empty ref":  {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "   ", ReceivedOn: "2026-12-12"}, "reference"},
		"odd ref":    {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "abc;DROP TABLE", ReceivedOn: "2026-12-12"}, "reference"},
		"long ref":   {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "a" + string(make([]byte, 70)), ReceivedOn: "2026-12-12"}, "reference"},
		"tomorrow":   {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "abc123", ReceivedOn: "2026-12-13"}, "received_on"},
		"too old":    {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "abc123", ReceivedOn: "2025-12-11"}, "received_on"},
		"not a date": {domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "abc123", ReceivedOn: "yesterday"}, "received_on"},
	} {
		_, _, _, _, err := tc.in.Clean(today)
		if !slices.Contains(fieldsOf(t, err), tc.field) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Kenya's tomorrow is not allowed either: 22:00 UTC on the 12th is already the 13th there.
	late := time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)
	if _, _, _, _, err := (domain.PaymentInput{AmountMinor: 1, Method: "BANK", Reference: "abc123", ReceivedOn: "2026-12-13"}).Clean(late); err != nil {
		t.Errorf("the 13th, which it is in Nairobi: %v", err)
	}
}

func TestACreditNoteNeedsAReasonAndAnAmount(t *testing.T) {
	if r, err := domain.CleanCreditReason(100, "  paid twice  "); err != nil || r != "paid twice" {
		t.Errorf("%q, %v", r, err)
	}
	if _, err := domain.CleanCreditReason(0, "x"); !slices.Contains(fieldsOf(t, err), "amount_minor") {
		t.Errorf("no amount: %v", err)
	}
	if _, err := domain.CleanCreditReason(5, " "); !slices.Contains(fieldsOf(t, err), "reason") {
		t.Errorf("no reason: %v", err)
	}
}

func TestTheClockMovesOnlyAClinicThatHasToMove(t *testing.T) {
	type want struct {
		to      domain.Status
		reason  domain.Reason
		changed bool
	}
	for _, tc := range []struct {
		name   string
		kind   domain.Kind
		status domain.Status
		reason domain.Reason
		late   int
		want   want
	}{
		{"on time", domain.Real, domain.Active, "", 0, want{domain.Active, "", false}},
		{"one day late", domain.Real, domain.Active, "", 1, want{domain.PastDue, "", true}},
		{"thirteen days late", domain.Real, domain.Active, "", 13, want{domain.PastDue, "", true}},
		{"fourteen days late", domain.Real, domain.Active, "", 14, want{domain.Suspended, domain.Nonpayment, true}},
		{"a month late", domain.Real, domain.Active, "", 40, want{domain.Suspended, domain.Nonpayment, true}},
		{"past due still late", domain.Real, domain.PastDue, "", 5, want{domain.PastDue, "", false}},
		{"past due, nothing late", domain.Real, domain.PastDue, "", 0, want{domain.Active, "", true}},
		{"past due, fourteen", domain.Real, domain.PastDue, "", 14, want{domain.Suspended, domain.Nonpayment, true}},
		{"suspended, still late", domain.Real, domain.Suspended, domain.Nonpayment, 20, want{domain.Suspended, domain.Nonpayment, false}},
		{"suspended, paid up", domain.Real, domain.Suspended, domain.Nonpayment, 0, want{domain.Active, "", true}},
		// Suspended for another reason stays: paying an invoice does not lift a suspension for cause.
		{"suspended for cause, paid up", domain.Real, domain.Suspended, domain.Cause, 0, want{domain.Suspended, domain.Cause, false}},
		{"suspended for closure", domain.Real, domain.Suspended, domain.Closure, 20, want{domain.Suspended, domain.Closure, false}},
		{"setup", domain.Real, domain.PendingSetup, "", 30, want{domain.PendingSetup, "", false}},
		{"archived", domain.Real, domain.Archived, "", 30, want{domain.Archived, "", false}},
		{"demo", domain.Demo, domain.Active, "", 30, want{domain.Active, "", false}},
	} {
		to, why, changed := domain.ClockStep(tc.kind, tc.status, tc.reason, tc.late)
		if (want{to, why, changed}) != tc.want {
			t.Errorf("%s: got %s %q %v, want %+v", tc.name, to, why, changed, tc.want)
		}
	}
}

func TestRemindersAreDueAtOneThreeAndSevenDaysLate(t *testing.T) {
	for late, want := range map[int][]int{0: nil, 1: {1}, 2: {1}, 3: {1, 3}, 6: {1, 3}, 7: {1, 3, 7}, 30: {1, 3, 7}} {
		if got := domain.DueMilestones(late); !slices.Equal(got, want) {
			t.Errorf("DueMilestones(%d) = %v, want %v", late, got, want)
		}
	}
}

func TestTheTermsAreAWeekToPayAndTwoWeeksLate(t *testing.T) {
	if domain.DueDays != 7 || domain.SuspendAfterDays != 14 {
		t.Errorf("terms %d and %d", domain.DueDays, domain.SuspendAfterDays)
	}
}

func TestStatusEventsAreNamedForTheirMove(t *testing.T) {
	for to, want := range map[domain.Status]string{domain.PastDue: "clinic.past_due", domain.Suspended: "clinic.suspended", domain.Active: "clinic.reinstated"} {
		if got := domain.EventFor(to); got != want {
			t.Errorf("EventFor(%s) = %s", to, got)
		}
	}
}

func TestOnlyTheLinesThatAddCreditsAreListedForMessaging(t *testing.T) {
	a, b := ids.New(), ids.New()
	got := domain.SMSLinesOf([]domain.InvoiceLine{{ID: ids.New(), Kind: domain.LinePlatform}, {ID: a, Kind: domain.LineSMSPlan, SMSCredits: 1000}, {ID: b, Kind: domain.LineSMSPlan, SMSCredits: 50}})
	if len(got) != 2 || got[0].LineID != a || got[0].Credits != 1000 || got[1].LineID != b {
		t.Errorf("%+v", got)
	}
	if got := domain.SMSLinesOf(nil); got != nil {
		t.Errorf("%+v", got)
	}
}

func TestInvoicesAreListedNewestFirstWithTheIdAsTheTieBreak(t *testing.T) {
	older, newer := domain.InvoiceSummary{ID: ids.New(), CreatedAt: d(2026, 12, 1)}, domain.InvoiceSummary{ID: ids.New(), CreatedAt: d(2026, 12, 2)}
	tieA, tieB := domain.InvoiceSummary{ID: ids.New(), CreatedAt: d(2026, 12, 2)}, domain.InvoiceSummary{ID: ids.New(), CreatedAt: d(2026, 12, 2)}
	in := []domain.InvoiceSummary{older, tieA, newer, tieB}
	domain.SortInvoices(in)
	if in[3].ID != older.ID {
		t.Errorf("the oldest is not last: %+v", in)
	}
	if in[0].ID.String() < in[1].ID.String() || in[1].ID.String() < in[2].ID.String() {
		t.Errorf("ties are not ordered by id, newest id first: %+v", in)
	}
	if !domain.InvoiceStatus("ISSUED").Valid() || domain.InvoiceStatus("OPEN").Valid() || domain.InvoiceStatus("").Valid() {
		t.Error("InvoiceStatus.Valid")
	}
}
