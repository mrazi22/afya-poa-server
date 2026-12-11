package postgres_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
)

var consoleT0 = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)

func (e env) auth() *postgres.ConsoleAuth   { return &postgres.ConsoleAuth{Pool: e.console} }
func (e env) reads() *postgres.ConsoleReads { return &postgres.ConsoleReads{Pool: e.console} }

// operator lists a new active operator and removes them (and their sessions) when the test ends.
func (e env) operator(t *testing.T) domain.Operator {
	t.Helper()
	op := domain.Operator{ID: ids.New(), Subject: "kc-" + ids.New().String(), DisplayName: "Test Operator", Status: domain.OperatorActive, CreatedAt: consoleT0}
	if err := e.auth().AddOperator(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = e.owner.Exec(ctx, `DELETE FROM tenancy.console_session WHERE operator_id = $1`, op.ID)
		_, _ = e.owner.Exec(ctx, `DELETE FROM tenancy.operator WHERE operator_id = $1`, op.ID)
	})
	return op
}

func hash(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func randomHash(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func session(h []byte) domain.ConsoleSession {
	return domain.ConsoleSession{ID: ids.New(), TokenHash: h, AuthTime: consoleT0, CreatedAt: consoleT0, LastSeenAt: consoleT0, ExpiresAt: consoleT0.Add(domain.ConsoleAbsoluteLimit)}
}

func noRecord(context.Context, db.DBTX, domain.Operator) error { return nil }

func TestASignInVisitIsUsedOnceEvenWhenTwoBrowsersRaceForIt(t *testing.T) {
	e := newEnv(t)
	a, ctx := e.auth(), context.Background()
	l := domain.ConsoleLogin{StateHash: randomHash(t), Nonce: "n", Verifier: "v", CreatedAt: consoleT0, ExpiresAt: consoleT0.Add(domain.ConsoleLoginLifetime)}
	if err := a.InsertLogin(ctx, l); err != nil {
		t.Fatal(err)
	}
	var won atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, ok, err := a.TakeLogin(ctx, l.StateHash, consoleT0.Add(time.Minute)); err != nil {
				t.Error(err)
			} else if ok {
				won.Add(1)
				if got.Nonce != "n" || got.Verifier != "v" {
					t.Errorf("got %+v", got)
				}
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d browsers took one visit", won.Load())
	}

	l2 := l
	l2.StateHash = randomHash(t)
	if err := a.InsertLogin(ctx, l2); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := a.TakeLogin(ctx, l2.StateHash, l2.ExpiresAt); err != nil || ok {
		t.Errorf("a visit taken at its expiry: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := a.TakeLogin(ctx, l2.StateHash, consoleT0); ok {
		t.Error("an expired visit was left to be taken again")
	}
}

func TestASessionAndItsEntryAreWrittenTogetherOrNotAtAll(t *testing.T) {
	e := newEnv(t)
	a, ctx := e.auth(), context.Background()
	op := e.operator(t)

	var recorded domain.Operator
	h := hash(1)
	got, ok, err := a.StartSession(ctx, op.Subject, "New Name", session(h), consoleT0.Add(time.Minute),
		func(_ context.Context, tx db.DBTX, o domain.Operator) error {
			recorded = o
			var n int
			// The session is already visible in the same transaction the entry is written in, and
			// to nobody else yet.
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM tenancy.console_session WHERE operator_id = $1`, o.ID).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("the entry's transaction sees %d sessions, want its own 1", n)
			}
			return nil
		})
	if err != nil || !ok || got.ID != op.ID || got.DisplayName != "New Name" || recorded.ID != op.ID {
		t.Fatalf("StartSession = %+v, %v, %v", got, ok, err)
	}
	s, o, found, err := a.Session(ctx, h)
	if err != nil || !found || s.OperatorID != op.ID || o.DisplayName != "New Name" || o.Status != domain.OperatorActive || !o.LastLoginAt.Equal(consoleT0.Add(time.Minute)) {
		t.Fatalf("Session = %+v %+v %v %v", s, o, found, err)
	}

	// The entry fails: neither the session nor the new name is kept.
	h2 := hash(2)
	boom := errors.New("audit is down")
	_, ok, err = a.StartSession(ctx, op.Subject, "Other Name", session(h2), consoleT0.Add(2*time.Minute),
		func(context.Context, db.DBTX, domain.Operator) error { return boom })
	if !errors.Is(err, boom) || ok {
		t.Fatalf("a failing entry: ok=%v err=%v", ok, err)
	}
	if _, _, found, _ := a.Session(ctx, h2); found {
		t.Error("a session was kept without its entry")
	}
	if _, o, _, _ := a.Session(ctx, h); o.DisplayName != "New Name" || !o.LastLoginAt.Equal(consoleT0.Add(time.Minute)) {
		t.Errorf("the operator changed although the entry failed: %+v", o)
	}

	// A stranger and a disabled operator get nothing, and the entry is never asked for.
	called := false
	spy := func(context.Context, db.DBTX, domain.Operator) error { called = true; return nil }
	if _, ok, err := a.StartSession(ctx, "kc-nobody", "X", session(hash(3)), consoleT0, spy); ok || err != nil {
		t.Errorf("a stranger: ok=%v err=%v", ok, err)
	}
	if found, err := a.SetOperatorStatus(ctx, op.Subject, domain.OperatorDisabled, consoleT0.Add(3*time.Minute)); err != nil || !found {
		t.Fatalf("disable: %v %v", found, err)
	}
	if _, ok, err := a.StartSession(ctx, op.Subject, "X", session(hash(4)), consoleT0, spy); ok || err != nil {
		t.Errorf("a disabled operator: ok=%v err=%v", ok, err)
	}
	if called {
		t.Error("an entry was written for a sign-in that was refused")
	}
	// Disabling ended the session that was live.
	if s, o, found, _ := a.Session(ctx, h); !found || s.RevokedAt.IsZero() || o.Status != domain.OperatorDisabled {
		t.Errorf("the disabled operator's session: %+v %+v %v", s, o, found)
	}
	if found, _ := a.SetOperatorStatus(ctx, "kc-nobody", domain.OperatorDisabled, consoleT0); found {
		t.Error("disabled an operator who is not listed")
	}
}

func TestTouchOnlyMovesForwardAndRevokeOnlyOnce(t *testing.T) {
	e := newEnv(t)
	a, ctx := e.auth(), context.Background()
	op := e.operator(t)
	h := hash(5)
	sess := session(h)
	if _, ok, err := a.StartSession(ctx, op.Subject, "N", sess, consoleT0, noRecord); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := a.Touch(ctx, sess.ID, consoleT0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := a.Touch(ctx, sess.ID, consoleT0.Add(5*time.Minute)); err != nil { // an older request finishing late
		t.Fatal(err)
	}
	if s, _, _, _ := a.Session(ctx, h); !s.LastSeenAt.Equal(consoleT0.Add(10 * time.Minute)) {
		t.Errorf("last seen %v after a late touch", s.LastSeenAt)
	}
	if err := a.Revoke(ctx, sess.ID, consoleT0.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := a.Revoke(ctx, sess.ID, consoleT0.Add(12*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := a.Touch(ctx, sess.ID, consoleT0.Add(13*time.Minute)); err != nil {
		t.Fatal(err)
	}
	s, _, _, _ := a.Session(ctx, h)
	if !s.RevokedAt.Equal(consoleT0.Add(11*time.Minute)) || !s.LastSeenAt.Equal(consoleT0.Add(10*time.Minute)) {
		t.Errorf("revoked %v, last seen %v: a revoked session was changed again", s.RevokedAt, s.LastSeenAt)
	}
}

func TestOneAccountIsOneOperator(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	dup := op
	dup.ID = ids.New()
	if err := e.auth().AddOperator(context.Background(), dup); !errors.Is(err, postgres.ErrOperatorExists) {
		t.Errorf("a second row for one account: %v", err)
	}
}

func TestTheConsoleTablesAreForTheConsoleAlone(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	ctx := context.Background()
	for _, table := range []string{"operator", "console_session", "console_login"} {
		_, err := e.app.Exec(ctx, `SELECT count(*) FROM tenancy.`+table)
		refused(t, "the API role reading tenancy."+table, err)
		_, err = e.app.Exec(ctx, `INSERT INTO tenancy.`+table+` DEFAULT VALUES`)
		refused(t, "the API role writing tenancy."+table, err)
		_, err = e.console.Exec(ctx, `TRUNCATE tenancy.`+table+` CASCADE`)
		refused(t, "the console role truncating tenancy."+table, err)
	}
	// The database refuses what a bug could write: a cookie hash of the wrong length, a session that ends before it starts.
	_, err := e.console.Exec(ctx, `INSERT INTO tenancy.console_session (session_id, operator_id, token_hash, auth_time, created_at, last_seen_at, expires_at)
		VALUES ($1, $2, '\x01', now(), now(), now(), now() + interval '1 hour')`, ids.New(), op.ID)
	if pgError(err) == nil || pgError(err).Code != "23514" {
		t.Errorf("a short token hash: %v", err)
	}
	_, err = e.console.Exec(ctx, `INSERT INTO tenancy.console_session (session_id, operator_id, token_hash, auth_time, created_at, last_seen_at, expires_at)
		VALUES ($1, $2, $3, now(), now(), now(), now() - interval '1 hour')`, ids.New(), op.ID, hash(9))
	if pgError(err) == nil || pgError(err).Code != "23514" {
		t.Errorf("a session that ends before it starts: %v", err)
	}
	_, err = e.console.Exec(ctx, `INSERT INTO tenancy.operator (operator_id, subject, display_name, status, created_at) VALUES ($1, 'x', 'x', 'GOD', now())`, ids.New())
	if pgError(err) == nil || pgError(err).Code != "23514" {
		t.Errorf("an operator with another status: %v", err)
	}
}

// --- The reads --------------------------------------------------------------------------------

// seed creates a clinic for each creation time given, with the kind and status, and removes them when
// the test ends.
func (e env) seed(t *testing.T, prefix string, kind domain.Kind, status domain.Status, times ...time.Time) []domain.Clinic {
	t.Helper()
	var out []domain.Clinic
	console := e.consoleStore(t)
	for _, at := range times {
		c := clinic(t, prefix)
		c.Kind, c.CreatedAt = kind, at
		e.clean(t, c.ID)
		if _, err := console.Create(context.Background(), c, "platform:test"); err != nil {
			t.Fatal(err)
		}
		if status != domain.PendingSetup {
			if _, err := e.owner.Exec(context.Background(), `UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status WHERE clinic_id = $1`, c.ID, string(status)); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, c)
	}
	return out
}

func TestTheListPagesNewestFirstWithoutRepeatsOrGaps(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// Later than anything else in the table, so the first five clinics of the list are these.
	base := time.Date(2040, 6, 1, 0, 0, 0, 0, time.UTC)
	same := base.Add(time.Hour)
	cs := e.seed(t, "page", domain.Real, domain.Active, base, same, same, same, base.Add(2*time.Hour))
	ours := map[ids.ID]bool{}
	for _, c := range cs {
		ours[c.ID] = true
	}

	var seen []domain.ClinicSummary
	f := domain.ListFilter{Limit: 2}
	for pages := 0; len(seen) < 5 && pages < 10; pages++ {
		page, err := e.reads().List(ctx, f)
		if err != nil || len(page) == 0 {
			t.Fatalf("page %d: %v, %d rows", pages, err, len(page))
		}
		seen = append(seen, page...)
		last := page[len(page)-1]
		f.After = domain.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	seen = seen[:5]
	got := map[ids.ID]bool{}
	for i, s := range seen {
		if !ours[s.ID] || got[s.ID] {
			t.Fatalf("row %d is %s: not ours, or seen twice", i, s.ID)
		}
		got[s.ID] = true
		if i > 0 {
			p := seen[i-1]
			if s.CreatedAt.After(p.CreatedAt) || (s.CreatedAt.Equal(p.CreatedAt) && s.ID.String() > p.ID.String()) {
				t.Errorf("row %d (%v, %s) is newer than row %d (%v, %s)", i, s.CreatedAt, s.ID, i-1, p.CreatedAt, p.ID)
			}
		}
	}
	if seen[0].Status != domain.Active || seen[0].Slug == "" || seen[0].DisplayName == "" {
		t.Errorf("first row: %+v", seen[0])
	}
}

func TestTheListFiltersByStatusAndKindAndFlagsAFailedSetup(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	at := time.Date(2041, 6, 1, 0, 0, 0, 0, time.UTC)
	active := e.seed(t, "act", domain.Real, domain.Active, at)[0]
	pending := e.seed(t, "pen", domain.Real, domain.PendingSetup, at.Add(time.Minute))[0]
	demo := e.seed(t, "dem", domain.Demo, domain.Active, at.Add(2*time.Minute))[0]
	if err := e.consoleStore(t).Fail(ctx, pending.ID, domain.StepIdentity, "keycloak is down"); err != nil {
		t.Fatal(err)
	}
	find := func(f domain.ListFilter, id ids.ID) (domain.ClinicSummary, bool) {
		f.Limit = 200
		page, err := e.reads().List(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range page {
			if s.ID == id {
				return s, true
			}
		}
		return domain.ClinicSummary{}, false
	}
	if _, ok := find(domain.ListFilter{Status: domain.Active, Kind: domain.Real}, active.ID); !ok {
		t.Error("an active real clinic is not in the active real list")
	}
	if _, ok := find(domain.ListFilter{Status: domain.Active, Kind: domain.Real}, pending.ID); ok {
		t.Error("a pending clinic is in the active list")
	}
	if _, ok := find(domain.ListFilter{Status: domain.Active, Kind: domain.Real}, demo.ID); ok {
		t.Error("a demo clinic is in the real list")
	}
	if _, ok := find(domain.ListFilter{Kind: domain.Demo}, demo.ID); !ok {
		t.Error("a demo clinic is not in the demo list")
	}
	if s, ok := find(domain.ListFilter{Status: domain.PendingSetup}, pending.ID); !ok || !s.SetupFailed {
		t.Errorf("the pending clinic: %+v, found %v", s, ok)
	}
	if s, ok := find(domain.ListFilter{}, active.ID); !ok || s.SetupFailed {
		t.Errorf("the active clinic: %+v, found %v", s, ok)
	}
}

func TestOneClinicWithItsStepsHistoryAndKeyAndNeverTheOwnersAddress(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c := e.seed(t, "one", domain.Real, domain.PendingSetup, time.Now().UTC())[0]
	console := e.consoleStore(t)
	if err := console.EnsureSteps(ctx, c.ID, domain.Steps); err != nil {
		t.Fatal(err)
	}
	if err := console.FinishKey(ctx, c.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := console.Fail(ctx, c.ID, domain.StepIdentity, "keycloak is down"); err != nil {
		t.Fatal(err)
	}

	d, ok, err := e.reads().Detail(ctx, c.ID)
	if err != nil || !ok {
		t.Fatalf("Detail = %v, %v", ok, err)
	}
	if d.ID != c.ID || d.Slug != c.Slug || d.Timezone != "Africa/Nairobi" || d.PublicPhone != c.PublicPhone || d.Address != c.Address ||
		d.KeyVersion != 1 || !d.SetupFailed || len(d.History) != 1 || d.History[0].To != domain.PendingSetup || d.History[0].Actor != "platform:test" {
		t.Fatalf("detail: %+v", d)
	}
	// The steps are in the order they run.
	var names []domain.Step
	for _, s := range d.Steps {
		names = append(names, s.Step)
	}
	if len(names) != 4 || names[0] != domain.StepRegistry || names[1] != domain.StepKey || names[2] != domain.StepIdentity || names[3] != domain.StepAnnounce {
		t.Errorf("steps: %v", names)
	}
	if d.Steps[2].Status != domain.StepFailed || d.Steps[2].LastError != "keycloak is down" || d.Steps[2].Attempts != 1 {
		t.Errorf("the failed step: %+v", d.Steps[2])
	}
	if _, ok, err := e.reads().Detail(ctx, ids.New()); ok || err != nil {
		t.Errorf("a clinic that is not there: %v %v", ok, err)
	}
}

// healthRig counts and adds rows inside one repeatable-read transaction that is rolled back, so the
// figures are exact whatever else is using the database.
type healthRig struct {
	t   *testing.T
	tx  pgx.Tx
	e   env
	now time.Time
}

func newHealthRig(t *testing.T) *healthRig {
	t.Helper()
	e := newEnv(t)
	tx, err := e.console.BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return &healthRig{t: t, tx: tx, e: e, now: time.Now().UTC()}
}

func (h *healthRig) count() domain.Health {
	h.t.Helper()
	got, err := h.e.reads().HealthIn(context.Background(), h.tx, h.now)
	if err != nil {
		h.t.Fatal(err)
	}
	return got
}

func (h *healthRig) exec(sql string, args ...any) {
	h.t.Helper()
	if _, err := h.tx.Exec(context.Background(), sql, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *healthRig) clinic(kind domain.Kind, status domain.Status, created time.Time) ids.ID {
	h.t.Helper()
	id := ids.New()
	h.exec(`INSERT INTO tenancy.clinic (clinic_id, slug, kind, status, legal_name, display_name, created_at)
		VALUES ($1, $2, $3, $4::tenancy.clinic_status, 'x', 'x', $5)`, id, "hl-"+id.String()[24:], string(kind), string(status), created)
	return id
}

func TestHealthCountsRealClinicsApartFromDemoOnesAndSeesStuckAndFailedSetups(t *testing.T) {
	h := newHealthRig(t)
	before := h.count()
	h.clinic(domain.Real, domain.Active, h.now)
	h.clinic(domain.Real, domain.Active, h.now)
	h.clinic(domain.Demo, domain.Active, h.now)
	old := h.clinic(domain.Real, domain.PendingSetup, h.now.Add(-domain.PendingLimit-time.Hour))
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, last_error) VALUES ($1, 'key', 'FAILED', 'vault is down')`, old)
	// A setup whose step has waited longer than a day, and one that has waited less.
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, updated_at) VALUES ($1, 'identity', 'PENDING', $2)`, old, h.now.Add(-domain.StuckLimit-time.Hour))
	recent := h.clinic(domain.Real, domain.PendingSetup, h.now.Add(-time.Hour))
	h.exec(`INSERT INTO tenancy.provision_step (clinic_id, step, status, updated_at) VALUES ($1, 'identity', 'PENDING', $2)`, recent, h.now.Add(-time.Hour))
	after := h.count()

	for name, got := range map[string][2]int{
		"active real clinics (the demo one must not count)": {after.ByStatus[domain.Active] - before.ByStatus[domain.Active], 2},
		"pending real clinics":                              {after.ByStatus[domain.PendingSetup] - before.ByStatus[domain.PendingSetup], 2},
		"demo clinics":                                      {after.DemoClinics - before.DemoClinics, 1},
		"clinics pending over the limit":                    {after.PendingOverLimit - before.PendingOverLimit, 1},
		"failed steps":                                      {after.FailedSteps - before.FailedSteps, 1},
		"stuck setups":                                      {after.StuckSetups - before.StuckSetups, 1},
	} {
		if got[0] != got[1] {
			t.Errorf("%s grew by %d, want %d", name, got[0], got[1])
		}
	}
}

func TestHealthCountsOperatorsAndLiveSessions(t *testing.T) {
	h := newHealthRig(t)
	before := h.count()
	op, off := ids.New(), ids.New()
	h.exec(`INSERT INTO tenancy.operator (operator_id, subject, display_name, status, created_at) VALUES
		($1, $3, 'A', 'ACTIVE', $5), ($2, $4, 'B', 'DISABLED', $5)`, op, off, "kc-"+op.String(), "kc-"+off.String(), h.now)
	addSession := func(operator ids.ID, seen time.Time, expires time.Time, revoked *time.Time) {
		h.exec(`INSERT INTO tenancy.console_session (session_id, operator_id, token_hash, auth_time, created_at, last_seen_at, expires_at, revoked_at)
			VALUES ($1, $2, $3, $4, $8, $5, $6, $7)`, ids.New(), operator, randomHash(t), h.now.Add(-2*time.Hour), seen, expires, revoked, h.now.Add(-3*time.Hour))
	}
	revoked := h.now
	addSession(op, h.now, h.now.Add(time.Hour), nil)                 // live
	addSession(op, h.now.Add(-time.Hour), h.now.Add(time.Hour), nil) // idle too long
	addSession(op, h.now, h.now.Add(-time.Minute), nil)              // past its absolute limit
	addSession(op, h.now, h.now.Add(time.Hour), &revoked)            // signed out
	after := h.count()
	if d := after.Operators - before.Operators; d != 1 {
		t.Errorf("operators grew by %d, want 1 (the disabled one is not counted)", d)
	}
	if d := after.LiveSessions - before.LiveSessions; d != 1 {
		t.Errorf("live sessions grew by %d, want 1", d)
	}
}
