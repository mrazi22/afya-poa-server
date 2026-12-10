package postgres_test

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests run the rate store against the real migrated database, as the API's own database
// role. They skip without TEST_DATABASE_URL. The rows they leave are removed when each test ends.

var (
	migrateOnce sync.Once
	migrateErr  error
)

type env struct {
	owner *pgxpool.Pool // the database owner, to clean up
	app   *pgxpool.Pool // logged in as app_role
	store *postgres.RateStore
}

func newEnv(t *testing.T) env {
	t.Helper()
	owner, _ := testkit.Postgres(t) // skips when there is no test database
	dsn := os.Getenv("TEST_DATABASE_URL")
	migrateOnce.Do(func() { migrateErr = db.Migrate(context.Background(), dsn, wiring.Migrations()) })
	if migrateErr != nil {
		t.Fatalf("apply the migrations: %v", migrateErr)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 20
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE app_role`)
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return env{owner: owner, app: app, store: &postgres.RateStore{Pool: app}}
}

// key returns a fresh 32-byte key and removes everything stored under it when the test ends.
func (e env) key(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := crand.Read(k); err != nil { // two calls in one clock tick must not give one key
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.owner.Exec(context.Background(), `DELETE FROM identity.rate_event WHERE key_hash = $1`, k)
	})
	return k
}

func (e env) count(t *testing.T, key []byte) int {
	t.Helper()
	var n int
	if err := e.owner.QueryRow(context.Background(), `SELECT count(*) FROM identity.rate_event WHERE key_hash = $1`, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var t0 = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

func bucket(scope domain.Scope, key []byte, limits ...domain.Limit) ports.HashedBucket {
	return ports.HashedBucket{Scope: scope, Key: key, Limits: limits}
}

func TestTakeRecordsAllowedAttemptsAndRefusesTheOneOverTheLimit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	k := e.key(t)
	b := bucket(domain.ScopeOTPPhone, k, domain.Limit{Window: time.Hour, Max: 3})

	for i := range 3 {
		out, err := e.store.Take(ctx, t0.Add(time.Duration(i)*time.Minute), []ports.HashedBucket{b})
		if err != nil || !out.Allowed {
			t.Fatalf("attempt %d: %+v, %v", i+1, out, err)
		}
		if got := out.Readings[0][0].Used; got != i {
			t.Errorf("attempt %d read %d used before it, want %d", i+1, got, i)
		}
	}
	out, err := e.store.Take(ctx, t0.Add(10*time.Minute), []ports.HashedBucket{b})
	if err != nil || out.Allowed {
		t.Fatalf("fourth attempt: %+v, %v; want it refused", out, err)
	}
	if got := out.Readings[0][0].RetryAfter; got != 50*time.Minute { // the first attempt leaves the hour at t0+60m
		t.Errorf("RetryAfter = %s, want 50m", got)
	}
	if n := e.count(t, k); n != 3 {
		t.Errorf("%d rows stored, want 3: a refused attempt records nothing", n)
	}
	// After the first has aged out, one more fits.
	out, _ = e.store.Take(ctx, t0.Add(60*time.Minute+time.Second), []ports.HashedBucket{b})
	if !out.Allowed {
		t.Errorf("after the oldest left the window: %+v", out)
	}
}

func TestTakeIsAtomicAcrossKeys(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	phone, addr := e.key(t), e.key(t)
	pb := bucket(domain.ScopeOTPPhone, phone, domain.Limit{Window: time.Hour, Max: 5})
	ab := bucket(domain.ScopeOTPIP, addr, domain.Limit{Window: time.Hour, Max: 1})

	if out, _ := e.store.Take(ctx, t0, []ports.HashedBucket{pb, ab}); !out.Allowed {
		t.Fatal("the first attempt must pass")
	}
	// The address is now full: the second attempt is refused and must not spend the phone's allowance.
	out, err := e.store.Take(ctx, t0.Add(time.Minute), []ports.HashedBucket{pb, ab})
	if err != nil || out.Allowed {
		t.Fatalf("second attempt: %+v, %v", out, err)
	}
	if e.count(t, phone) != 1 || e.count(t, addr) != 1 {
		t.Errorf("rows: phone %d, address %d; want 1 and 1 after a refusal", e.count(t, phone), e.count(t, addr))
	}
	if !out.Readings[1][0].Exceeded() || out.Readings[0][0].Exceeded() {
		t.Errorf("readings = %+v; want only the address limit exceeded", out.Readings)
	}
}

func TestTakeAllowsExactlyTheLimitUnderRace(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	k := e.key(t)
	b := bucket(domain.ScopeDOBPhone, k, domain.Limit{Window: time.Hour, Max: 5})

	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed, failed := 0, 0
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := e.store.Take(ctx, t0, []ports.HashedBucket{b})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				failed++
			case out.Allowed:
				allowed++
			}
		}()
	}
	wg.Wait()
	if failed != 0 {
		t.Errorf("%d calls failed", failed)
	}
	if allowed != 5 {
		t.Errorf("%d of 40 racing attempts were allowed, want exactly 5", allowed)
	}
	if n := e.count(t, k); n != 5 {
		t.Errorf("%d rows stored, want 5", n)
	}
}

func TestTakeDoesNotDeadlockWhenKeysAreAskedForInOppositeOrders(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, b := e.key(t), e.key(t)
	ba := bucket(domain.ScopeOTPPhone, a, domain.Limit{Window: time.Hour, Max: 1000})
	bb := bucket(domain.ScopeOTPIP, b, domain.Limit{Window: time.Hour, Max: 1000})

	var wg sync.WaitGroup
	errs := make(chan error, 60)
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			order := []ports.HashedBucket{ba, bb}
			if i%2 == 1 {
				order = []ports.HashedBucket{bb, ba}
			}
			if _, err := e.store.Take(ctx, t0, order); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("a call failed (a deadlock would show here): %v", err)
	}
	if e.count(t, a) != 60 || e.count(t, b) != 60 {
		t.Errorf("rows: %d and %d, want 60 each", e.count(t, a), e.count(t, b))
	}
}

func TestTheSameKeyInTwoScopesIsTwoCounters(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	k := e.key(t)
	one := domain.Limit{Window: time.Hour, Max: 1}
	for _, s := range []domain.Scope{domain.ScopeOTPIP, domain.ScopeLoginIP} {
		if out, _ := e.store.Take(ctx, t0, []ports.HashedBucket{bucket(s, k, one)}); !out.Allowed {
			t.Errorf("scope %s: the first attempt must pass", s)
		}
	}
	if out, _ := e.store.Take(ctx, t0, []ports.HashedBucket{bucket(domain.ScopeOTPIP, k, one)}); out.Allowed {
		t.Error("the second attempt in one scope must be refused")
	}
}

func TestTheAttemptStaysOnRecordWhenTheCallersRequestRollsBack(t *testing.T) {
	// The store opens its own transaction on its own connection, so an attempt counted for a request
	// that is then refused and rolled back is still counted: otherwise a wrong date of birth could be
	// retried for free by anything that ends in an error.
	e := newEnv(t)
	ctx := context.Background()
	k := e.key(t)
	b := bucket(domain.ScopeDOBPhone, k, domain.Limit{Window: time.Hour, Max: 5})

	err := db.InTx(ctx, e.app, func(tx pgx.Tx) error {
		// No t.Fatal in here: it would leave the transaction open and the pool unable to close.
		if out, err := e.store.Take(ctx, t0, []ports.HashedBucket{b}); err != nil || !out.Allowed {
			t.Errorf("take: %+v, %v", out, err)
		}
		return context.Canceled // the request fails after the attempt was counted
	})
	if err == nil {
		t.Fatal("the surrounding transaction was meant to fail")
	}
	if n := e.count(t, k); n != 1 {
		t.Errorf("%d rows after the caller rolled back, want 1", n)
	}
}

func TestStoredKeysAreExactlyWhatWasGiven(t *testing.T) {
	e := newEnv(t)
	k := e.key(t)
	if _, err := e.store.Take(context.Background(), t0, []ports.HashedBucket{bucket(domain.ScopeLoginIP, k, domain.Limit{Window: time.Hour, Max: 5})}); err != nil {
		t.Fatal(err)
	}
	var scope string
	var stored []byte
	var at time.Time
	if err := e.owner.QueryRow(context.Background(), `SELECT scope, key_hash, at FROM identity.rate_event WHERE key_hash = $1`, k).Scan(&scope, &stored, &at); err != nil {
		t.Fatal(err)
	}
	if scope != "login_ip" || !bytes.Equal(stored, k) || !at.Equal(t0) {
		t.Errorf("stored %q %x %v", scope, stored, at)
	}
}

func TestPruneRemovesOnlyOldAttempts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	k := e.key(t)
	b := bucket(domain.ScopeLoginIP, k, domain.Limit{Window: time.Hour, Max: 100})
	for _, at := range []time.Time{t0.Add(-72 * time.Hour), t0.Add(-49 * time.Hour), t0.Add(-time.Hour), t0} {
		if _, err := e.store.Take(ctx, at, []ports.HashedBucket{b}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := e.store.Prune(ctx, t0.Add(-48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n < 2 { // other tests' rows may also be older than the cut-off, never fewer than ours
		t.Errorf("Prune removed %d, want at least our 2", n)
	}
	if got := e.count(t, k); got != 2 {
		t.Errorf("%d of our rows remain, want the 2 recent ones", got)
	}
}

// TestTheDatabaseAndTheFakeAgree runs the same random sequence of attempts through both stores and
// requires identical answers every time: the fake that the use-case tests rely on must behave like
// the database, including windows, several limits on a key and several keys in a call.
func TestTheDatabaseAndTheFakeAgree(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	fk := fake.NewRateStore()
	rng := rand.New(rand.NewSource(42))

	keys := [][]byte{e.key(t), e.key(t), e.key(t)}
	scopes := []domain.Scope{domain.ScopeOTPPhone, domain.ScopeOTPIP, domain.ScopeOTPClinic}
	limits := [][]domain.Limit{
		{{Window: 30 * time.Second, Max: 1}, {Window: time.Hour, Max: 5}, {Window: 24 * time.Hour, Max: 10}},
		{{Window: time.Hour, Max: 4}},
		{{Window: 24 * time.Hour, Max: 12}},
	}
	now := t0
	allowed := 0
	for step := range 150 {
		now = now.Add(time.Duration(rng.Intn(900)) * time.Second) // up to 15 minutes between calls
		var call []ports.HashedBucket
		for _, i := range rng.Perm(3)[:1+rng.Intn(3)] {
			call = append(call, bucket(scopes[i], keys[i], limits[i]...))
		}
		want, err := fk.Take(ctx, now, call)
		if err != nil {
			t.Fatal(err)
		}
		got, err := e.store.Take(ctx, now, call)
		if err != nil {
			t.Fatal(err)
		}
		if got.Allowed != want.Allowed {
			t.Fatalf("step %d: database allowed=%v, fake allowed=%v", step, got.Allowed, want.Allowed)
		}
		for i := range call {
			for j := range call[i].Limits {
				if got.Readings[i][j] != want.Readings[i][j] {
					t.Fatalf("step %d, bucket %d, limit %d: database %+v, fake %+v", step, i, j, got.Readings[i][j], want.Readings[i][j])
				}
			}
		}
		if got.Allowed {
			allowed++
		}
	}
	if allowed < 20 || allowed > 140 {
		t.Errorf("%d of 150 calls were allowed; the sequence does not exercise both answers", allowed)
	}
}
