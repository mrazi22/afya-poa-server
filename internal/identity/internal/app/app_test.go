package app_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func hasher(t *testing.T) *crypto.KeyedHasher {
	t.Helper()
	h, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{7}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestNewCodeIsSixDigitsAndKeepsLeadingZeros(t *testing.T) {
	s := app.Secrets{Hasher: hasher(t)}
	seen := map[string]bool{}
	for range 500 {
		c, err := s.NewCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(c) != 6 || strings.Trim(c, "0123456789") != "" {
			t.Fatalf("code %q is not six digits", c)
		}
		seen[c] = true
	}
	if len(seen) < 450 {
		t.Errorf("500 codes gave only %d different ones; the source is not random", len(seen))
	}
	// A reader of zeros is the lowest code, which must still be six characters long.
	zero := app.Secrets{Hasher: hasher(t), Random: bytes.NewReader(make([]byte, 64))}
	if c, err := zero.NewCode(); err != nil || c != "000000" {
		t.Errorf("lowest code = %q, %v; want 000000", c, err)
	}
	// A source that runs dry is an error, not a predictable code.
	dry := app.Secrets{Hasher: hasher(t), Random: bytes.NewReader(nil)}
	if c, err := dry.NewCode(); err == nil {
		t.Errorf("an empty random source gave the code %q", c)
	}
}

func TestNewTokenIsLongUniqueAndURLSafe(t *testing.T) {
	s := app.Secrets{Hasher: hasher(t)}
	seen := map[string]bool{}
	for range 200 {
		tok, err := s.NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if len(tok) != 43 || strings.Trim(tok, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
			t.Fatalf("token %q is not 43 URL-safe characters (256 bits)", tok)
		}
		if seen[tok] {
			t.Fatalf("token %q repeated", tok)
		}
		seen[tok] = true
	}
	dry := app.Secrets{Hasher: hasher(t), Random: bytes.NewReader(make([]byte, 10))}
	if _, err := dry.NewToken(); err == nil {
		t.Error("a random source that ran dry must be an error")
	}
}

func TestHashesAreKeyedSeparatedAndStable(t *testing.T) {
	s := app.Secrets{Hasher: hasher(t)}
	other, _ := crypto.NewKeyedHasher(bytes.Repeat([]byte{8}, crypto.MinKeyBytes))
	o := app.Secrets{Hasher: other}

	phone, _ := domain.NormalisePhone("0712 345 678")
	same, _ := domain.NormalisePhone("+254-712-345-678")
	if !app.Equal(s.HashPhone(phone), s.HashPhone(same)) {
		t.Error("two spellings of one number must hash alike, or a limit can be dodged by retyping the number")
	}
	if app.Equal(s.HashPhone(phone), o.HashPhone(phone)) {
		t.Error("a different key must give a different hash: without the key nothing can be matched")
	}
	if len(s.HashPhone(phone)) != 32 {
		t.Error("hashes are 32 bytes; the database checks it")
	}

	// The same text for different purposes is unrelated.
	text := "abc"
	hashes := [][]byte{s.HashSessionToken(text), s.HashInvitationToken(text), s.RateKey(domain.ScopeOTPIP, text), s.RateKey(domain.ScopeLoginIP, text), s.HashCode(ids.ID{}, text)}
	for i := range hashes {
		for j := i + 1; j < len(hashes); j++ {
			if app.Equal(hashes[i], hashes[j]) {
				t.Errorf("hashes %d and %d of the same text are equal: the purposes do not separate them", i, j)
			}
		}
	}
	// And it is not the audit trail's hash of the same address either.
	if app.Equal(s.RateKey(domain.ScopeOTPIP, "10.0.0.1"), hasher(t).Hash("audit.ip", "10.0.0.1")) {
		t.Error("a rate key must not equal the audit trail's hash of the same address")
	}
}

func TestHashCodeIsBoundToItsChallenge(t *testing.T) {
	s := app.Secrets{Hasher: hasher(t)}
	a, b := ids.New(), ids.New()
	if !app.Equal(s.HashCode(a, "123456"), s.HashCode(a, "123456")) {
		t.Error("the same challenge and code must hash the same")
	}
	if app.Equal(s.HashCode(a, "123456"), s.HashCode(b, "123456")) {
		t.Error("the same code in two challenges must hash differently")
	}
	if app.Equal(s.HashCode(a, "123456"), s.HashCode(a, "123457")) {
		t.Error("different codes must hash differently")
	}
}

func TestHashEmail(t *testing.T) {
	s := app.Secrets{Hasher: hasher(t)}
	a, err := s.HashEmail("  Dr.Wanjiru@Clinic.example ")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.HashEmail("dr.wanjiru@clinic.example")
	if !app.Equal(a, b) {
		t.Error("an address must hash the same however it was typed")
	}
	for _, bad := range []string{"", "nobody", "@clinic.example", "dr@", "a@b@c", "dr wanjiru@clinic.example"} {
		if _, err := s.HashEmail(bad); !errors.Is(err, app.ErrBadEmail) {
			t.Errorf("HashEmail(%q) = %v, want ErrBadEmail", bad, err)
		}
	}
}

func TestEqual(t *testing.T) {
	if !app.Equal([]byte{1, 2}, []byte{1, 2}) || app.Equal([]byte{1, 2}, []byte{1, 3}) || app.Equal([]byte{1}, []byte{1, 2}) {
		t.Error("Equal is wrong")
	}
	if app.Equal(nil, []byte{}) {
		t.Error("two empty values must not count as a matching hash")
	}
}

// --- the limiter ---------------------------------------------------------------------------

func newLimiter(t *testing.T) (*app.Limiter, *fake.RateStore, *clock.Fake) {
	t.Helper()
	store := fake.NewRateStore()
	clk := clock.NewFake(time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC))
	return &app.Limiter{Store: store, Secrets: app.Secrets{Hasher: hasher(t)}, Clock: clk}, store, clk
}

// codesPerPhone is the design's rule: 5 an hour, 10 a day, and 30 seconds between two.
func codesPerPhone(phone string) domain.Bucket {
	return domain.Bucket{Scope: domain.ScopeOTPPhone, Key: phone, Limits: []domain.Limit{
		{Window: 30 * time.Second, Max: 1}, {Window: time.Hour, Max: 5}, {Window: 24 * time.Hour, Max: 10},
	}}
}

func TestLimiterAppliesThePauseTheHourAndTheDay(t *testing.T) {
	ctx := context.Background()
	l, _, clk := newLimiter(t)
	b := codesPerPhone("+254712345678")

	// Five codes, 31 seconds apart: allowed. The sixth within the hour is refused.
	for i := range 5 {
		v, err := l.Take(ctx, b)
		if err != nil || !v.Allowed {
			t.Fatalf("code %d: %+v, %v; want it allowed", i+1, v, err)
		}
		clk.Advance(31 * time.Second)
	}
	v, _ := l.Take(ctx, b)
	if v.Allowed || len(v.Trips) != 1 || v.Trips[0].Limit.Window != time.Hour {
		t.Fatalf("sixth code in the hour: %+v, want one trip of the hourly limit", v)
	}
	// The first code was 155 seconds ago, so the hourly limit lets another through in 3600-155 seconds.
	if want := time.Hour - 155*time.Second; v.RetryAfter() != want {
		t.Errorf("RetryAfter = %s, want %s", v.RetryAfter(), want)
	}

	// An hour after the first, another is allowed; the refused attempt used nothing up.
	clk.Advance(v.RetryAfter())
	if v, _ := l.Take(ctx, b); !v.Allowed {
		t.Fatalf("after the wait: %+v, want it allowed", v)
	}
}

func TestLimiterResendPause(t *testing.T) {
	ctx := context.Background()
	l, _, clk := newLimiter(t)
	b := codesPerPhone("+254712345678")
	if v, _ := l.Take(ctx, b); !v.Allowed {
		t.Fatal("the first code must be allowed")
	}
	clk.Advance(29 * time.Second)
	v, _ := l.Take(ctx, b)
	if v.Allowed || v.RetryAfter() != time.Second || v.Trips[0].Limit.Window != 30*time.Second {
		t.Fatalf("a resend after 29s: %+v, want a refusal with 1s to wait", v)
	}
	clk.Advance(time.Second)
	if v, _ := l.Take(ctx, b); !v.Allowed {
		t.Fatalf("a resend after 30s: %+v, want it allowed", v)
	}
}

func TestLimiterDailyLimitHoldsAcrossHours(t *testing.T) {
	ctx := context.Background()
	l, _, clk := newLimiter(t)
	b := codesPerPhone("+254712345678")
	// Four codes an hour for three hours is twelve; the day allows ten.
	allowed := 0
	for hour := range 3 {
		for range 4 {
			v, _ := l.Take(ctx, b)
			if v.Allowed {
				allowed++
			} else if hour < 2 {
				t.Fatalf("hour %d: refused too early: %+v", hour, v)
			}
			clk.Advance(2 * time.Minute)
		}
		clk.Advance(52 * time.Minute)
	}
	if allowed != 10 {
		t.Errorf("%d codes allowed in the day, want exactly 10", allowed)
	}
}

func TestLimiterRefusalOnOneKeyUsesUpNothingOnTheOthers(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLimiter(t)
	ip := domain.Bucket{Scope: domain.ScopeOTPIP, Key: "10.1.2.3", Limits: []domain.Limit{{Window: time.Hour, Max: 2}}}
	phone := func(p string) domain.Bucket {
		return domain.Bucket{Scope: domain.ScopeOTPPhone, Key: p, Limits: []domain.Limit{{Window: time.Hour, Max: 1}}}
	}

	// One address asks for codes for three phones: the third is refused because of the address.
	for _, p := range []string{"+254711000001", "+254711000002"} {
		if v, _ := l.Take(ctx, ip, phone(p)); !v.Allowed {
			t.Fatalf("%s should be allowed", p)
		}
	}
	v, _ := l.Take(ctx, ip, phone("+254711000003"))
	if v.Allowed || len(v.Trips) != 1 || v.Trips[0].Scope != domain.ScopeOTPIP {
		t.Fatalf("third phone from one address: %+v, want a trip of the address limit only", v)
	}
	// The third phone was not charged: it can still be asked for from another address.
	other := domain.Bucket{Scope: domain.ScopeOTPIP, Key: "10.9.9.9", Limits: []domain.Limit{{Window: time.Hour, Max: 2}}}
	if v, _ := l.Take(ctx, other, phone("+254711000003")); !v.Allowed {
		t.Errorf("the refused attempt used up the phone's allowance: %+v", v)
	}
}

func TestLimiterReportsEveryTripAndTheUsage(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLimiter(t)
	clinicDay := domain.Bucket{Scope: domain.ScopeOTPClinic, Key: ids.New().String(), Limits: []domain.Limit{{Window: 24 * time.Hour, Max: 10}}}
	for i := range 10 {
		v, err := l.Take(ctx, clinicDay)
		if err != nil || !v.Allowed {
			t.Fatalf("attempt %d: %+v, %v", i+1, v, err)
		}
		if got := v.Usage[0].Used; got != i+1 {
			t.Errorf("attempt %d: usage = %d, want %d (counting this attempt, for the 80 percent alert)", i+1, got, i+1)
		}
	}
	v, _ := l.Take(ctx, clinicDay)
	if v.Allowed || v.Usage[0].Used != 10 {
		t.Errorf("the eleventh: %+v, want a refusal with usage 10 (a refusal records nothing)", v)
	}

	// Two limits both full: both are named.
	both := domain.Bucket{Scope: domain.ScopeDOBPhone, Key: "+254712345678", Limits: []domain.Limit{{Window: time.Hour, Max: 1}, {Window: 24 * time.Hour, Max: 1}}}
	l.Take(ctx, both)
	if v, _ := l.Take(ctx, both); v.Allowed || len(v.Trips) != 2 {
		t.Errorf("both limits are full, got %+v", v)
	}
}

func TestLimiterNeverShowsTheStoreARawKey(t *testing.T) {
	ctx := context.Background()
	l, store, _ := newLimiter(t)
	l.Take(ctx, codesPerPhone("+254712345678"),
		domain.Bucket{Scope: domain.ScopeOTPIP, Key: "203.0.113.9", Limits: []domain.Limit{{Window: time.Hour, Max: 5}}})
	if len(store.Keys) != 2 {
		t.Fatalf("store saw %d keys, want 2", len(store.Keys))
	}
	for _, k := range store.Keys {
		if len(k) != 32 || bytes.Contains(k, []byte("254712345678")) || bytes.Contains(k, []byte("203.0.113.9")) {
			t.Errorf("the store was given %q, want only keyed hashes", k)
		}
	}
}

func TestLimiterRefusesBadCalls(t *testing.T) {
	ctx := context.Background()
	l, store, _ := newLimiter(t)
	good := domain.Limit{Window: time.Hour, Max: 5}
	cases := map[string][]domain.Bucket{
		"none":               nil,
		"unknown scope":      {{Scope: "otp", Key: "k", Limits: []domain.Limit{good}}},
		"empty key":          {{Scope: domain.ScopeOTPIP, Key: "", Limits: []domain.Limit{good}}},
		"no limits":          {{Scope: domain.ScopeOTPIP, Key: "k"}},
		"a limit of zero":    {{Scope: domain.ScopeOTPIP, Key: "k", Limits: []domain.Limit{{Window: time.Hour, Max: 0}}}},
		"the same key twice": {{Scope: domain.ScopeOTPIP, Key: "k", Limits: []domain.Limit{good}}, {Scope: domain.ScopeOTPIP, Key: "k", Limits: []domain.Limit{good}}},
	}
	for name, buckets := range cases {
		if _, err := l.Take(ctx, buckets...); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if len(store.Keys) != 0 {
		t.Error("a bad call must not reach the store")
	}
	// The same key in two scopes is fine: they are different counters.
	ok := []domain.Bucket{{Scope: domain.ScopeOTPIP, Key: "k", Limits: []domain.Limit{good}}, {Scope: domain.ScopeLoginIP, Key: "k", Limits: []domain.Limit{good}}}
	if v, err := l.Take(ctx, ok...); err != nil || !v.Allowed {
		t.Errorf("the same key in two scopes: %+v, %v", v, err)
	}
}

func TestLimiterIsAtomicUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLimiter(t)
	b := domain.Bucket{Scope: domain.ScopeDOBPhone, Key: "+254712345678", Limits: []domain.Limit{{Window: time.Hour, Max: 5}}}
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := l.Take(ctx, b); err == nil && v.Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 5 {
		t.Errorf("%d of 40 racing attempts were allowed, want exactly 5", allowed)
	}
}

func TestPruneRemovesOnlyOldAttempts(t *testing.T) {
	ctx := context.Background()
	l, store, clk := newLimiter(t)
	b := domain.Bucket{Scope: domain.ScopeLoginIP, Key: "k", Limits: []domain.Limit{{Window: time.Hour, Max: 100}}}
	for range 3 {
		l.Take(ctx, b)
	}
	clk.Advance(48 * time.Hour)
	l.Take(ctx, b)
	n, err := store.Prune(ctx, clk.Now().Add(-24*time.Hour))
	if err != nil || n != 3 {
		t.Errorf("Prune = %d, %v; want 3 old attempts removed", n, err)
	}
	if v, _ := l.Take(ctx, b); v.Usage[0].Used != 2 {
		t.Errorf("after pruning the recent attempt must remain: %+v", v)
	}
}
