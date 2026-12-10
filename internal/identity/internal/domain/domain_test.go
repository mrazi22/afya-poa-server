package domain_test

import (
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
)

func TestNormalisePhone(t *testing.T) {
	const want = domain.Phone("+254712345678")
	good := []string{
		"+254712345678", "254712345678", "00254712345678", "0712345678", "712345678",
		"+254 712 345 678", "0712-345-678", "0712.345.678", "(0712) 345 678", " 0712345678",
	}
	for _, in := range good {
		if got, ok := domain.NormalisePhone(in); !ok || got != want {
			t.Errorf("NormalisePhone(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	// The newer 01 range is a mobile range too.
	if got, ok := domain.NormalisePhone("0112345678"); !ok || got != "+254112345678" {
		t.Errorf("0112345678 = %q, %v", got, ok)
	}

	bad := []string{
		"", "0", "+", "0712", "07123456789", "+2547123456789", "+25471234567",
		"0212345678",      // a Nairobi landline
		"+255712345678",   // Tanzania
		"+1 415 555 0100", // not Kenya
		"0712 345 67a",    // a letter
		"+254712345678+",  // a plus that is not first
		"07１２345678",      // full-width digits are not digits here
		"٠٧١٢٣٤٥٦٧٨",      // Arabic-Indic digits
		"0712345678 ext 5",
		"+254-+712345678",
		"0712345678\x00",
		"0712345678\n",
		"                         0712345678", // longer than any real number
	}
	for _, in := range bad {
		if got, ok := domain.NormalisePhone(in); ok {
			t.Errorf("NormalisePhone(%q) = %q, true; want a refusal", in, got)
		}
	}
}

func TestRolesAreOrderedAndValidated(t *testing.T) {
	for _, r := range domain.Roles {
		if !r.Valid() {
			t.Errorf("%q is listed but not valid", r)
		}
	}
	if domain.Role("").Valid() || domain.Role("OWNER").Valid() || domain.Role("superuser").Valid() {
		t.Error("an unknown role must not be valid; roles are lowercase codes")
	}
	cases := []struct {
		in   []domain.Role
		want domain.Role
		ok   bool
	}{
		{[]domain.Role{domain.Doctor, domain.Owner, domain.Admin}, domain.Owner, true}, // the solo doctor
		{[]domain.Role{domain.Reception, domain.Nurse}, domain.Nurse, true},
		{[]domain.Role{domain.Doctor}, domain.Doctor, true},
		{nil, "", false},
		{[]domain.Role{domain.Doctor, "wizard"}, "", false},
	}
	for _, c := range cases {
		got, ok := domain.Highest(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("Highest(%v) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// The first five are the design's list (section 5); trip_note is S1's own, for noting once an hour that a limit ran out.
func TestScopesMatchTheDesign(t *testing.T) {
	want := []domain.Scope{"otp_phone", "otp_ip", "otp_clinic", "dob_phone", "login_ip", "trip_note"}
	if len(domain.Scopes) != len(want) {
		t.Fatalf("scopes = %v, want %v", domain.Scopes, want)
	}
	for i, s := range want {
		if domain.Scopes[i] != s || !s.Valid() {
			t.Errorf("scope %d = %q, want %q", i, domain.Scopes[i], s)
		}
	}
	if domain.Scope("otp").Valid() || domain.Scope("").Valid() {
		t.Error("an unknown scope must not be valid")
	}
}

func TestLimitValidate(t *testing.T) {
	for _, l := range []domain.Limit{{0, 1}, {-time.Second, 1}, {time.Hour, 0}, {time.Hour, -3}} {
		if l.Validate() == nil {
			t.Errorf("%+v should be refused", l)
		}
	}
	if err := (domain.Limit{Window: time.Hour, Max: 5}).Validate(); err != nil {
		t.Errorf("a sound limit was refused: %v", err)
	}
}

func TestReadCountsTheWindowAndNamesWhenRoomOpens(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	hour := domain.Limit{Window: time.Hour, Max: 3}
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	t.Run("room left", func(t *testing.T) {
		r := domain.Read(now, []time.Time{ago(10 * time.Minute), ago(20 * time.Minute)}, []domain.Limit{hour})[0]
		if r.Used != 2 || r.Exceeded() || r.RetryAfter != 0 {
			t.Errorf("got %+v, want 2 used and room", r)
		}
	})
	t.Run("full: wait for the oldest that matters", func(t *testing.T) {
		events := []time.Time{ago(50 * time.Minute), ago(30 * time.Minute), ago(5 * time.Minute)}
		r := domain.Read(now, events, []domain.Limit{hour})[0]
		// Three are inside, the limit is three, so one more is allowed once the oldest leaves, in 10 minutes.
		if r.Used != 3 || !r.Exceeded() || r.RetryAfter != 10*time.Minute {
			t.Errorf("got %+v, want 3 used and a wait of 10m", r)
		}
	})
	t.Run("over the limit by several: wait for enough to leave", func(t *testing.T) {
		// Five inside a limit of three (possible after the limit was lowered): two must leave before one more fits.
		events := []time.Time{ago(55 * time.Minute), ago(50 * time.Minute), ago(40 * time.Minute), ago(20 * time.Minute), ago(5 * time.Minute)}
		r := domain.Read(now, events, []domain.Limit{hour})[0]
		if r.Used != 5 || r.RetryAfter != 20*time.Minute { // the third-oldest leaves at 40m old -> in 20 minutes
			t.Errorf("got %+v, want 5 used and a wait of 20m", r)
		}
	})
	t.Run("the window edge: exactly one window old no longer counts", func(t *testing.T) {
		events := []time.Time{ago(time.Hour), ago(30 * time.Minute), ago(5 * time.Minute)}
		r := domain.Read(now, events, []domain.Limit{hour})[0]
		if r.Used != 2 || r.Exceeded() {
			t.Errorf("got %+v, want the hour-old attempt to have aged out", r)
		}
		justInside := []time.Time{ago(time.Hour - time.Nanosecond), ago(30 * time.Minute), ago(5 * time.Minute)}
		r = domain.Read(now, justInside, []domain.Limit{hour})[0]
		if r.Used != 3 || !r.Exceeded() || r.RetryAfter != time.Nanosecond {
			t.Errorf("got %+v, want one nanosecond left to wait", r)
		}
	})
	t.Run("a clock that went backwards never loosens a limit", func(t *testing.T) {
		events := []time.Time{now.Add(2 * time.Hour), ago(30 * time.Minute), ago(5 * time.Minute)}
		r := domain.Read(now, events, []domain.Limit{hour})[0]
		if r.Used != 3 || !r.Exceeded() {
			t.Errorf("got %+v, want the future-stamped attempt to count", r)
		}
	})
	t.Run("several limits on one key are read independently", func(t *testing.T) {
		pause := domain.Limit{Window: 30 * time.Second, Max: 1}
		day := domain.Limit{Window: 24 * time.Hour, Max: 10}
		events := []time.Time{ago(10 * time.Second), ago(3 * time.Hour)}
		rs := domain.Read(now, events, []domain.Limit{pause, hour, day})
		if !rs[0].Exceeded() || rs[0].RetryAfter != 20*time.Second {
			t.Errorf("pause = %+v, want a wait of 20s", rs[0])
		}
		if rs[1].Used != 1 || rs[1].Exceeded() {
			t.Errorf("hour = %+v", rs[1])
		}
		if rs[2].Used != 2 || rs[2].Exceeded() {
			t.Errorf("day = %+v", rs[2])
		}
	})
	t.Run("order of the events does not matter", func(t *testing.T) {
		a := []time.Time{ago(50 * time.Minute), ago(30 * time.Minute), ago(5 * time.Minute)}
		b := []time.Time{ago(5 * time.Minute), ago(50 * time.Minute), ago(30 * time.Minute)}
		if ra, rb := domain.Read(now, a, []domain.Limit{hour})[0], domain.Read(now, b, []domain.Limit{hour})[0]; ra != rb {
			t.Errorf("%+v != %+v", ra, rb)
		}
	})
	t.Run("no events", func(t *testing.T) {
		if r := domain.Read(now, nil, []domain.Limit{hour})[0]; r.Used != 0 || r.Exceeded() {
			t.Errorf("got %+v", r)
		}
	})
}
