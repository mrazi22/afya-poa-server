package money_test

import (
	"errors"
	"math"
	"testing"
	"testing/quick"

	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

func kes(t testing.TB, s string) money.Money {
	t.Helper()
	m, err := money.ParseKES(s)
	if err != nil {
		t.Fatalf("ParseKES(%q): %v", s, err)
	}
	return m
}

func TestNew(t *testing.T) {
	if _, err := money.New(-1, money.KES); !errors.Is(err, money.ErrNegative) {
		t.Errorf("negative: got %v", err)
	}
	if _, err := money.New(1, "USD"); !errors.Is(err, money.ErrUnknownCurrency) {
		t.Errorf("unknown currency: got %v", err)
	}
	if m, err := money.New(150050, money.KES); err != nil || m.Minor() != 150050 || m.Currency() != money.KES {
		t.Errorf("New(150050): %v %v", m, err)
	}
}

func TestShillings(t *testing.T) {
	m, err := money.Shillings(1500)
	if err != nil || m.Minor() != 150000 {
		t.Fatalf("Shillings(1500) = %v, %v", m, err)
	}
	if _, err := money.Shillings(-1); !errors.Is(err, money.ErrNegative) {
		t.Errorf("negative: got %v", err)
	}
	if _, err := money.Shillings(math.MaxInt64/100 + 1); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("overflow: got %v", err)
	}
	if _, err := money.Shillings(math.MaxInt64 / 100); err != nil {
		t.Errorf("largest whole value should work: %v", err)
	}
}

func TestParseKES(t *testing.T) {
	good := map[string]int64{
		"0": 0, "1": 100, "1500": 150000, "1500.5": 150050, "1500.50": 150050, "1500.05": 150005,
		"0.01": 1, "007": 700, "1.00": 100,
		"92233720368547758.07": math.MaxInt64, // the largest amount there is
	}
	for in, want := range good {
		m, err := money.ParseKES(in)
		if err != nil || m.Minor() != want {
			t.Errorf("ParseKES(%q) = %d, %v; want %d", in, m.Minor(), err, want)
		}
	}
	invalid := []string{
		"", ".", ".5", "5.", "1.234", "-1", "+1", "1,500", "1 500", " 1", "1 ", "1e3", "0x10", "KES 5", "1_000",
		"１２", "5..0", "1.2.3",
	}
	for _, in := range invalid {
		if _, err := money.ParseKES(in); !errors.Is(err, money.ErrInvalid) {
			t.Errorf("ParseKES(%q): want ErrInvalid, got %v", in, err)
		}
	}
	for _, in := range []string{"92233720368547758.08", "92233720368547759", "99999999999999999999999"} {
		if _, err := money.ParseKES(in); !errors.Is(err, money.ErrOverflow) {
			t.Errorf("ParseKES(%q): want ErrOverflow, got %v", in, err)
		}
	}
}

func TestWholeShillings(t *testing.T) {
	if !kes(t, "1500").WholeShillings() || kes(t, "1500.50").WholeShillings() {
		t.Error("WholeShillings is wrong")
	}
	if n, err := kes(t, "1500").Shillings(); err != nil || n != 1500 {
		t.Errorf("Shillings = %d, %v", n, err)
	}
	if _, err := kes(t, "1500.50").Shillings(); !errors.Is(err, money.ErrNotWholeShillings) {
		t.Errorf("fractional: got %v", err)
	}
}

func TestArithmetic(t *testing.T) {
	a, b := kes(t, "1000"), kes(t, "250.50")
	sum, err := a.Add(b)
	if err != nil || sum.Decimal() != "1250.50" {
		t.Fatalf("Add = %v, %v", sum, err)
	}
	diff, err := sum.Sub(a)
	if err != nil || diff != b {
		t.Fatalf("Sub = %v, %v", diff, err)
	}
	if _, err := b.Sub(a); !errors.Is(err, money.ErrNegative) {
		t.Errorf("Sub below zero: got %v", err)
	}
	max, _ := money.New(math.MaxInt64, money.KES)
	if _, err := max.Add(kes(t, "0.01")); !errors.Is(err, money.ErrOverflow) {
		t.Errorf("Add overflow: got %v", err)
	}
	if c, err := a.Cmp(b); err != nil || c != 1 {
		t.Errorf("Cmp = %d, %v", c, err)
	}
}

func TestZeroValueAndMixedCurrenciesAreRefused(t *testing.T) {
	var zero money.Money
	a := kes(t, "1")
	if _, err := zero.Add(a); !errors.Is(err, money.ErrUnknownCurrency) {
		t.Errorf("zero value Add: got %v", err)
	}
	if _, err := a.Cmp(zero); !errors.Is(err, money.ErrUnknownCurrency) {
		t.Errorf("Cmp with zero value: got %v", err)
	}
}

func TestFormatting(t *testing.T) {
	cases := map[string][2]string{
		"0":          {"KES 0", "0.00"},
		"5":          {"KES 5", "5.00"},
		"999":        {"KES 999", "999.00"},
		"1000":       {"KES 1,000", "1000.00"},
		"1500.5":     {"KES 1,500.50", "1500.50"},
		"1234567.05": {"KES 1,234,567.05", "1234567.05"},
		"0.07":       {"KES 0.07", "0.07"},
	}
	for in, want := range cases {
		m := kes(t, in)
		if m.String() != want[0] || m.Decimal() != want[1] {
			t.Errorf("%s: String=%q Decimal=%q; want %q %q", in, m.String(), m.Decimal(), want[0], want[1])
		}
	}
}

// The properties below hold for any amounts; testing/quick tries many random ones.
func amount(x uint32) money.Money {
	m, _ := money.New(int64(x), money.KES)
	return m
}

func TestPropertiesOfAddition(t *testing.T) {
	commutative := func(a, b uint32) bool {
		x, _ := amount(a).Add(amount(b))
		y, _ := amount(b).Add(amount(a))
		return x == y
	}
	associative := func(a, b, c uint32) bool {
		ab, _ := amount(a).Add(amount(b))
		left, _ := ab.Add(amount(c))
		bc, _ := amount(b).Add(amount(c))
		right, _ := amount(a).Add(bc)
		return left == right
	}
	subtractUndoesAdd := func(a, b uint32) bool {
		sum, _ := amount(a).Add(amount(b))
		back, err := sum.Sub(amount(b))
		return err == nil && back == amount(a)
	}
	for name, f := range map[string]any{"commutative": commutative, "associative": associative, "sub undoes add": subtractUndoesAdd} {
		if err := quick.Check(f, nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDecimalRoundTrip(t *testing.T) {
	roundTrips := func(x uint64) bool {
		m, err := money.New(int64(x>>1), money.KES)
		if err != nil {
			return false
		}
		back, err := money.ParseKES(m.Decimal())
		return err == nil && back == m
	}
	if err := quick.Check(roundTrips, nil); err != nil {
		t.Error(err)
	}
}

func FuzzParseKES(f *testing.F) {
	for _, s := range []string{"", "0", "1500", "1500.5", "1500.50", "-1", "1e3", "92233720368547758.07", "92233720368547758.08", "1.234", "١٢٣"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		m, err := money.ParseKES(s)
		if err != nil {
			return
		}
		// Anything accepted must print and parse back to exactly the same amount.
		back, err := money.ParseKES(m.Decimal())
		if err != nil || back != m {
			t.Fatalf("ParseKES(%q) = %v, but ParseKES(%q) = %v, %v", s, m, m.Decimal(), back, err)
		}
	})
}
