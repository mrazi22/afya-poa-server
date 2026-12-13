package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/outbox"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/postgres"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// goLiveSide is what one kind of store looks like to the go-live contract tests.
type goLiveSide struct {
	live    ports.GoLiveStore
	console ports.Console
	op      ids.ID // an operator who exists
	// setStatus changes a clinic's status behind the store's back, as another part of the platform would.
	setStatus func(clinic ids.ID, st domain.Status)
	// activated is how many clinic.activated events the clinic has, and history what was written to its
	// status history, as "FROM>TO by actor".
	activated func(clinic ids.ID) int
	history   func(clinic ids.ID) []string
	// activatedAt is when the clinic was taken live.
	activatedAt func(clinic ids.ID) time.Time
	clean       func(clinics ...ids.ID)
}

var t0 = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

func eachGoLiveStore(t *testing.T, run func(t *testing.T, s goLiveSide)) {
	t.Helper()
	t.Run("fake", func(t *testing.T) {
		f := fake.NewStore(func() time.Time { return t0 })
		run(t, goLiveSide{live: f, console: f, op: ids.New(), clean: func(...ids.ID) {}, activatedAt: f.ActivatedAt,
			setStatus: func(c ids.ID, st domain.Status) { f.SetStatus(c, st, "") },
			activated: func(c ids.ID) int {
				n := 0
				for _, ev := range f.Activated() {
					if ev.ClinicID == c {
						n++
					}
				}
				return n
			},
			history: func(c ids.ID) []string {
				var out []string
				for _, h := range f.History() {
					if h.Clinic == c && h.To == domain.Active {
						out = append(out, fmt.Sprintf("%s>%s by %s", h.From, h.To, h.Actor))
					}
				}
				return out
			}})
	})
	t.Run("postgres", func(t *testing.T) {
		e := newEnv(t)
		op := e.operator(t)
		e.gate(t)
		w, err := outbox.NewWriter("tenancy", clock.System{})
		if err != nil {
			t.Fatal(err)
		}
		run(t, goLiveSide{live: &postgres.GoLive{Pool: e.console, Outbox: w}, console: e.consoleStore(t), op: op.ID, clean: func(c ...ids.ID) { e.clean(t, c...) },
			activatedAt: func(c ids.ID) time.Time {
				var at time.Time
				if err := e.owner.QueryRow(context.Background(), `SELECT activated_at FROM tenancy.clinic WHERE clinic_id = $1`, c).Scan(&at); err != nil {
					t.Fatal(err)
				}
				return at
			},
			setStatus: func(c ids.ID, st domain.Status) {
				if _, err := e.owner.Exec(context.Background(), `UPDATE tenancy.clinic SET status = $2::tenancy.clinic_status, status_reason = CASE WHEN $2 = 'SUSPENDED' THEN 'CLOSURE' END WHERE clinic_id = $1`, c, string(st)); err != nil {
					t.Fatal(err)
				}
			},
			activated: func(c ids.ID) int {
				var n int
				if err := e.owner.QueryRow(context.Background(), `SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.activated'`, c).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			},
			history: func(c ids.ID) []string {
				rows, err := e.owner.Query(context.Background(), `SELECT from_status::text, to_status::text, actor FROM tenancy.status_history WHERE clinic_id = $1 AND to_status = 'ACTIVE' ORDER BY id`, c)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var out []string
				for rows.Next() {
					var from, to, actor string
					if err := rows.Scan(&from, &to, &actor); err != nil {
						t.Fatal(err)
					}
					out = append(out, fmt.Sprintf("%s>%s by %s", from, to, actor))
				}
				return out
			}})
	})
}

// gate takes the platform's one real-data gate for this test and leaves it as it was found: never
// touched. Tests in every package that change it take turns, so none sees another's gate.
func (e env) gate(t *testing.T) {
	t.Helper()
	testkit.Exclusive(t, e.owner, "tenancy.real_data_allowed")
	reset := func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			t.Errorf("reset the gate: %v", err)
			return
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		for _, sql := range []string{
			`SET LOCAL session_replication_role = replica`, // the history's triggers refuse a delete
			`DELETE FROM tenancy.platform_setting_history WHERE key = 'real_data_allowed'`,
			`DELETE FROM tenancy.platform_setting WHERE key = 'real_data_allowed'`,
		} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Errorf("reset the gate: %v", err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("reset the gate: %v", err)
		}
	}
	reset()
	t.Cleanup(reset)
}

func (s goLiveSide) newClinic(t *testing.T, name string, kind domain.Kind) domain.Clinic {
	t.Helper()
	c := clinic(t, name)
	c.Kind = kind
	s.clean(c.ID)
	if _, err := s.console.Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	return c
}

var (
	hosting = domain.Signoff{Signer: "Wanjiru Kamau", Role: "Advocate", Reference: "Opinion letter", SignedOn: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	consent = domain.Signoff{Signer: "Peter Otieno", Role: "Counsel", Reference: "Consent text v3", SignedOn: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	noEntry = func(context.Context, db.DBTX) error { return nil }
)

// setGate sets the gate for the clinics there are now. Clinics other tests create at the same moment
// change the count between reading it and the change, which the store refuses; asking again is what
// the operator's page does.
func (s goLiveSide) setGate(t *testing.T, open bool, record func(context.Context, db.DBTX) error) (domain.Gate, error) {
	t.Helper()
	for i := 0; i < 20; i++ {
		pending, err := s.live.PendingRealClinics(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		g, err := s.live.SetGate(context.Background(), open, hosting, consent, s.op, len(pending), t0, record)
		if !errors.Is(err, ports.ErrGateStale) {
			return g, err
		}
	}
	t.Fatal("the number of clinics waiting kept changing")
	return domain.Gate{}, nil
}

func TestAManualRecordIsTheCurrentOneAndIsAlsoInTheHistory(t *testing.T) {
	eachGoLiveStore(t, func(t *testing.T, s goLiveSide) {
		ctx := context.Background()
		c := s.newClinic(t, "papers", domain.Real)
		rec := func(key string, done bool, note string) domain.ManualCheck {
			return domain.ManualCheck{Clinic: c.ID, Key: key, Done: done, Note: note, Evidence: map[bool]string{true: "ref"}[done], By: s.op, At: t0}
		}
		if got, err := s.live.ManualChecks(ctx, c.ID); err != nil || len(got) != 0 {
			t.Fatalf("a new clinic has records: %v, %v", got, err)
		}
		called := 0
		count := func(context.Context, db.DBTX) error { called++; return nil }
		for _, m := range []domain.ManualCheck{rec("processor_agreement", true, "signed"), rec("public_phone", true, "rang it"), rec("processor_agreement", false, "wrong entity")} {
			if err := s.live.RecordManualCheck(ctx, m, count); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.live.ManualChecks(ctx, c.ID)
		if err != nil || len(got) != 2 || called != 3 {
			t.Fatalf("records %+v, %v, entries %d", got, err, called)
		}
		// Ordered by key; the latest record of an item counts.
		if got[0].Key != "processor_agreement" || got[0].Done || got[0].Note != "wrong entity" || got[0].By != s.op || got[1].Key != "public_phone" || !got[1].Done {
			t.Errorf("records %+v", got)
		}
		if !got[0].At.Equal(t0) {
			t.Errorf("recorded at %v", got[0].At)
		}

		// The entry and the record go together: when the entry fails, neither is kept.
		boom := errors.New("audit is down")
		if err := s.live.RecordManualCheck(ctx, rec("setup_invoice", true, "paid"), func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if got, _ := s.live.ManualChecks(ctx, c.ID); len(got) != 2 {
			t.Errorf("a record was kept without its entry: %+v", got)
		}
		// A clinic that is not there.
		if err := s.live.RecordManualCheck(ctx, domain.ManualCheck{Clinic: ids.New(), Key: "public_phone", Done: true, Note: "n", Evidence: "e", By: s.op, At: t0}, noEntry); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
	})
}

func TestTheRealDataGateStartsClosedAndEveryChangeIsAVersion(t *testing.T) {
	eachGoLiveStore(t, func(t *testing.T, s goLiveSide) {
		ctx := context.Background()
		s.newClinic(t, "waiting", domain.Real)
		if g, err := s.live.Gate(ctx); err != nil || g.Open || g.Version != 0 {
			t.Fatalf("the gate nobody touched: %+v, %v", g, err)
		}
		called := 0
		g, err := s.setGate(t, true, func(context.Context, db.DBTX) error { called++; return nil })
		if err != nil || !g.Open || g.Version != 1 || g.ChangedBy != s.op || called != 1 {
			t.Fatalf("open: %+v, %v, entries %d", g, err, called)
		}
		if got, _ := s.live.Gate(ctx); !got.Open || got.Version != 1 || got.ChangedBy != s.op || !got.ChangedAt.Equal(t0) {
			t.Errorf("read back: %+v", got)
		}
		// A stale count refuses an opening and changes nothing.
		if _, err := s.live.SetGate(ctx, true, hosting, consent, s.op, 100000, t0, noEntry); !errors.Is(err, ports.ErrGateStale) {
			t.Errorf("a wrong count: %v", err)
		}
		// Closing needs no count.
		if g, err := s.live.SetGate(ctx, false, domain.Signoff{}, domain.Signoff{}, s.op, 100000, t0, noEntry); err != nil || g.Open || g.Version != 2 {
			t.Errorf("close: %+v, %v", g, err)
		}
		// An entry that fails leaves the gate as it was.
		boom := errors.New("audit is down")
		if _, err := s.setGate(t, true, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("a failing entry: %v", err)
		}
		if got, _ := s.live.Gate(ctx); got.Open || got.Version != 2 {
			t.Errorf("the gate changed without its entry: %+v", got)
		}
	})
}

func TestOnlyRealClinicsStillInSetupAreWaitingForTheGate(t *testing.T) {
	eachGoLiveStore(t, func(t *testing.T, s goLiveSide) {
		ctx := context.Background()
		waiting := s.newClinic(t, "waiting", domain.Real)
		open := s.newClinic(t, "opened", domain.Real)
		demo := s.newClinic(t, "demo", domain.Demo)
		s.setStatus(open.ID, domain.Active)
		list, err := s.live.PendingRealClinics(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range list {
			got = append(got, c.ID.String())
			if c.ID == waiting.ID && (c.Slug != waiting.Slug || c.DisplayName != waiting.DisplayName) {
				t.Errorf("the clinic is listed as %+v", c)
			}
		}
		if !slices.Contains(got, waiting.ID.String()) || slices.Contains(got, open.ID.String()) || slices.Contains(got, demo.ID.String()) {
			t.Errorf("waiting %v", got)
		}
	})
}

func TestActivatingNeedsTheGateForARealClinicAndWorksOnceInOneTransaction(t *testing.T) {
	eachGoLiveStore(t, func(t *testing.T, s goLiveSide) {
		ctx := context.Background()
		real := s.newClinic(t, "real", domain.Real)
		demo := s.newClinic(t, "demo", domain.Demo)
		entries := 0
		record := func(context.Context, db.DBTX) error { entries++; return nil }

		// The gate has never been touched: a real clinic is refused, a demo clinic is not.
		if err := s.live.Activate(ctx, real.ID, "platform:op", t0, record); !errors.Is(err, ports.ErrGateClosed) || entries != 0 || s.activated(real.ID) != 0 {
			t.Fatalf("a real clinic, gate untouched: %v, entries %d", err, entries)
		}
		if err := s.live.Activate(ctx, demo.ID, "platform:op", t0, record); err != nil || entries != 1 || s.activated(demo.ID) != 1 {
			t.Fatalf("a demo clinic: %v, entries %d", err, entries)
		}

		if _, err := s.setGate(t, true, noEntry); err != nil {
			t.Fatal(err)
		}
		// An entry that cannot be written: the clinic stays in setup and nothing is announced.
		boom := errors.New("audit is down")
		if err := s.live.Activate(ctx, real.ID, "platform:op", t0, func(context.Context, db.DBTX) error { return boom }); !errors.Is(err, boom) {
			t.Fatalf("a failing entry: %v", err)
		}
		if c, _, _ := s.console.Find(ctx, real.ID); c.Status != domain.PendingSetup || s.activated(real.ID) != 0 || len(s.history(real.ID)) != 0 {
			t.Fatalf("a clinic opened without its entry: %s, events %d", c.Status, s.activated(real.ID))
		}

		if err := s.live.Activate(ctx, real.ID, "platform:op", t0, record); err != nil || entries != 2 {
			t.Fatalf("Activate: %v, entries %d", err, entries)
		}
		if c, _, _ := s.console.Find(ctx, real.ID); c.Status != domain.Active {
			t.Errorf("status %s", c.Status)
		}
		if h := s.history(real.ID); len(h) != 1 || h[0] != "PENDING_SETUP>ACTIVE by platform:op" {
			t.Errorf("history %v", h)
		}
		if s.activated(real.ID) != 1 {
			t.Errorf("%d events", s.activated(real.ID))
		}
		if at := s.activatedAt(real.ID); !at.Equal(t0) {
			t.Errorf("activated at %v, want %v", at, t0)
		}
		// Once only.
		if err := s.live.Activate(ctx, real.ID, "platform:op", t0, record); !errors.Is(err, ports.ErrNotPending) || entries != 2 || s.activated(real.ID) != 1 {
			t.Errorf("a second activation: %v, entries %d, events %d", err, entries, s.activated(real.ID))
		}
		if err := s.live.Activate(ctx, ids.New(), "platform:op", t0, record); !errors.Is(err, ports.ErrNoClinic) {
			t.Errorf("an unknown clinic: %v", err)
		}
		// A clinic that is not in setup is refused whatever its status.
		for _, st := range []domain.Status{domain.PastDue, domain.Suspended, domain.Archived} {
			c := s.newClinic(t, "late", domain.Demo)
			s.setStatus(c.ID, st)
			if err := s.live.Activate(ctx, c.ID, "platform:op", t0, record); !errors.Is(err, ports.ErrNotPending) {
				t.Errorf("%s: %v", st, err)
			}
		}
		// Closing the gate stops the next real clinic again.
		if _, err := s.setGate(t, false, noEntry); err != nil {
			t.Fatal(err)
		}
		second := s.newClinic(t, "second", domain.Real)
		if err := s.live.Activate(ctx, second.ID, "platform:op", t0, record); !errors.Is(err, ports.ErrGateClosed) {
			t.Errorf("after the gate closed: %v", err)
		}
	})
}

// --- the database itself ----------------------------------------------------------------------------

func TestTwoPressesOfGoLiveAtOnceOpenTheClinicOnceAndAnnounceItOnce(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	e.gate(t)
	w, _ := outbox.NewWriter("tenancy", clock.System{})
	g := &postgres.GoLive{Pool: e.console, Outbox: w}
	c := clinic(t, "double")
	e.clean(t, c.ID)
	if _, err := e.consoleStore(t).Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	side := goLiveSide{live: g, op: op.ID}
	if _, err := side.setGate(t, true, noEntry); err != nil {
		t.Fatal(err)
	}

	var won, entries, notPending atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := g.Activate(context.Background(), c.ID, "platform:op", t0, func(context.Context, db.DBTX) error { entries.Add(1); return nil })
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ports.ErrNotPending):
				notPending.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	var events, history int
	e.owner.QueryRow(context.Background(), `SELECT count(*) FROM tenancy.outbox WHERE clinic_id = $1 AND type = 'clinic.activated'`, c.ID).Scan(&events)     //nolint:errcheck
	e.owner.QueryRow(context.Background(), `SELECT count(*) FROM tenancy.status_history WHERE clinic_id = $1 AND to_status = 'ACTIVE'`, c.ID).Scan(&history) //nolint:errcheck
	if won.Load() != 1 || notPending.Load() != 7 || entries.Load() != 1 || events != 1 || history != 1 {
		t.Errorf("won %d, refused %d, entries %d, events %d, history rows %d", won.Load(), notPending.Load(), entries.Load(), events, history)
	}
}

func TestClosingTheGateWaitsForAGoLiveThatAlreadyReadItAsOpen(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	e.gate(t)
	w, _ := outbox.NewWriter("tenancy", clock.System{})
	g := &postgres.GoLive{Pool: e.console, Outbox: w}
	c := clinic(t, "ordered")
	e.clean(t, c.ID)
	if _, err := e.consoleStore(t).Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	side := goLiveSide{live: g, op: op.ID}
	if _, err := side.setGate(t, true, noEntry); err != nil {
		t.Fatal(err)
	}

	inside, release := make(chan struct{}), make(chan struct{})
	opened := make(chan error, 1)
	go func() {
		opened <- g.Activate(context.Background(), c.ID, "platform:op", t0, func(context.Context, db.DBTX) error {
			close(inside) // the gate was read as open and the transaction has not finished
			<-release
			return nil
		})
	}()
	<-inside
	closed := make(chan error, 1)
	go func() {
		_, err := g.SetGate(context.Background(), false, domain.Signoff{}, domain.Signoff{}, op.ID, 0, t0, noEntry)
		closed <- err
	}()
	select {
	case err := <-closed:
		t.Fatalf("the gate was closed (%v) while a go-live that had read it open was still running", err)
	case <-time.After(300 * time.Millisecond): // it waits, as it should
	}
	close(release)
	if err := <-opened; err != nil {
		t.Fatalf("the go-live: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("the close: %v", err)
	}
	if got, _ := g.Gate(context.Background()); got.Open {
		t.Error("the gate is still open")
	}
}

func TestAGateValueNobodyUnderstandsIsClosed(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	e.gate(t)
	w, _ := outbox.NewWriter("tenancy", clock.System{})
	g := &postgres.GoLive{Pool: e.console, Outbox: w}
	c := clinic(t, "odd")
	e.clean(t, c.ID)
	if _, err := e.consoleStore(t).Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"TRUE", "yes", "1", "true ", ""} {
		if _, err := e.owner.Exec(context.Background(), `
			INSERT INTO tenancy.platform_setting (key, value, version, changed_by, changed_at) VALUES ('real_data_allowed', $1, 1, $2, now())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, v, op.ID); err != nil {
			t.Fatal(err)
		}
		if got, err := g.Gate(context.Background()); err != nil || got.Open {
			t.Errorf("value %q reads as open: %+v, %v", v, got, err)
		}
		if err := g.Activate(context.Background(), c.ID, "platform:op", t0, noEntry); !errors.Is(err, ports.ErrGateClosed) {
			t.Errorf("value %q let a real clinic through: %v", v, err)
		}
	}
}

func TestTheGatesHistoryKeepsTheSignoffsItWasOpenedOn(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	e.gate(t)
	w, _ := outbox.NewWriter("tenancy", clock.System{})
	side := goLiveSide{live: &postgres.GoLive{Pool: e.console, Outbox: w}, op: op.ID}
	if _, err := side.setGate(t, true, noEntry); err != nil {
		t.Fatal(err)
	}
	if _, err := side.setGate(t, false, noEntry); err != nil {
		t.Fatal(err)
	}
	rows, err := e.owner.Query(context.Background(), `SELECT version, value, changed_by, evidence::text FROM tenancy.platform_setting_history WHERE key = 'real_data_allowed' ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		version  int
		value    string
		by       ids.ID
		evidence string
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.version, &r.value, &r.by, &r.evidence); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if len(got) != 2 || got[0].version != 1 || got[0].value != "true" || got[0].by != op.ID || got[1].version != 2 || got[1].value != "false" {
		t.Fatalf("history %+v", got)
	}
	for _, want := range []string{`"Wanjiru Kamau"`, `"Peter Otieno"`, `"Consent text v3"`, `"2026-12-05"`, `"hosting"`, `"consent"`} {
		if !strings.Contains(got[0].evidence, want) {
			t.Errorf("the opening's evidence lacks %s: %s", want, got[0].evidence)
		}
	}
	if got[1].evidence != "{}" {
		t.Errorf("closing carries evidence: %s", got[1].evidence)
	}
}

func TestTheGoLiveTablesAreTheConsolesAndTheAPIRoleSeesOnlyWhetherAnItemIsDone(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	e.gate(t)
	a, b := e.two(t)
	ctx := context.Background()
	w, _ := outbox.NewWriter("tenancy", clock.System{})
	g := &postgres.GoLive{Pool: e.console, Outbox: w}
	for _, c := range []domain.Clinic{a, b} {
		if err := g.RecordManualCheck(ctx, domain.ManualCheck{Clinic: c.ID, Key: "public_phone", Done: true, Note: "secret note", Evidence: "secret evidence", By: op.ID, At: t0}, noEntry); err != nil {
			t.Fatal(err)
		}
	}

	// The API role, in clinic a, reads its own item's state, and neither the note, the evidence nor who.
	as := func(clinic ids.ID, sql string, args ...any) (int, error) {
		tx, err := e.app.Begin(ctx)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		if _, err := tx.Exec(ctx, `SELECT set_config('app.clinic_id', $1, true)`, clinic.String()); err != nil {
			return 0, err
		}
		var n int
		err = tx.QueryRow(ctx, sql, args...).Scan(&n)
		return n, err
	}
	for _, table := range []string{"tenancy.manual_check", "tenancy.manual_check_history"} {
		if n, err := as(a.ID, `SELECT count(*) FROM `+table); err != nil || n != 1 {
			t.Errorf("%s: the clinic sees %d rows, %v", table, n, err)
		}
		if n, err := as(a.ID, `SELECT count(*) FROM `+table+` WHERE done AND key = 'public_phone' AND recorded_at IS NOT NULL`); err != nil || n != 1 {
			t.Errorf("%s: its columns: %d, %v", table, n, err)
		}
		for _, col := range []string{"note", "evidence", "recorded_by"} {
			_, err := as(a.ID, `SELECT count(`+col+`) FROM `+table)
			refused(t, table+" "+col, err)
		}
		_, err := as(a.ID, `WITH x AS (DELETE FROM `+table+` RETURNING 1) SELECT count(*) FROM x`)
		refused(t, table+" delete", err)
		_, err = as(a.ID, `WITH x AS (UPDATE `+table+` SET done = false RETURNING 1) SELECT count(*) FROM x`)
		refused(t, table+" update", err)
		_, err = as(a.ID, `WITH x AS (INSERT INTO `+table+` (clinic_id, key, done, note, evidence, recorded_by, recorded_at) VALUES ($1, 'x_y', true, 'n', 'e', $2, now()) RETURNING 1) SELECT count(*) FROM x`, a.ID, op.ID)
		refused(t, table+" insert", err)
	}
	// There is a history to protect: the gate has been opened once.
	if _, err := (goLiveSide{live: g, op: op.ID}).setGate(t, true, noEntry); err != nil {
		t.Fatal(err)
	}
	// The platform's setting history is the console's alone; the settings themselves show the API role a key and a
	// value (what Tenancy.Setting answers) and nothing of who changed it or when.
	_, err := as(a.ID, `SELECT count(*) FROM tenancy.platform_setting_history`)
	refused(t, "the API role reading tenancy.platform_setting_history", err)
	for _, col := range []string{"version", "changed_by", "changed_at"} {
		_, err := as(a.ID, `SELECT count(`+col+`) FROM tenancy.platform_setting`)
		refused(t, "the API role reading "+col+" of tenancy.platform_setting", err)
	}
	if _, err := as(a.ID, `SELECT count(*) FROM (SELECT key, value FROM tenancy.platform_setting) s`); err != nil {
		t.Errorf("the API role cannot read a setting's key and value: %v", err)
	}
	_, err = as(a.ID, `WITH x AS (UPDATE tenancy.platform_setting SET value = 'true' RETURNING 1) SELECT count(*) FROM x`)
	refused(t, "the API role changing a setting", err)

	// Nobody rewrites the histories, not even the console that writes them or the owner of the table.
	for _, table := range []string{"tenancy.manual_check_history", "tenancy.platform_setting_history"} {
		for what, run := range map[string]func(sql string) error{
			"console": func(sql string) error { _, err := e.console.Exec(ctx, sql); return err },
			"owner":   func(sql string) error { _, err := e.owner.Exec(ctx, sql); return err },
		} {
			for _, sql := range []string{`UPDATE ` + table + ` SET note_placeholder = 1`, `DELETE FROM ` + table, `TRUNCATE ` + table} {
				if strings.Contains(sql, "note_placeholder") {
					sql = `UPDATE ` + table + ` SET key = key`
				}
				refused(t, what+": "+sql, run(sql))
			}
		}
	}
}

func TestTheDatabaseRefusesAManualRecordThatBreaksTheRules(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	a, _ := e.two(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		key, note, evidence string
		done                bool
	}{
		"done with no evidence":   {"public_phone", "n", "  ", true},
		"no note":                 {"public_phone", " ", "e", true},
		"a key with a capital":    {"Public_phone", "n", "e", true},
		"a note over 500":         {"public_phone", strings.Repeat("n", 501), "e", true},
		"evidence over 300":       {"public_phone", "n", strings.Repeat("e", 301), true},
		"a key with a hyphen":     {"public-phone", "n", "e", true},
		"taken back with no note": {"public_phone", "", "", false},
	} {
		_, err := e.owner.Exec(ctx, `INSERT INTO tenancy.manual_check (clinic_id, key, done, note, evidence, recorded_by, recorded_at) VALUES ($1, $2, $3, $4, $5, $6, now())`,
			a.ID, tc.key, tc.done, tc.note, tc.evidence, op.ID)
		if pg := pgError(err); pg == nil || pg.Code != "23514" {
			t.Errorf("%s: %v, want a check violation", name, err)
		}
	}
	// An operator who does not exist cannot have recorded anything.
	_, err := e.owner.Exec(ctx, `INSERT INTO tenancy.manual_check (clinic_id, key, done, note, evidence, recorded_by, recorded_at) VALUES ($1, 'public_phone', true, 'n', 'e', $2, now())`, a.ID, ids.New())
	if pg := pgError(err); pg == nil || pg.Code != "23503" {
		t.Errorf("an unknown operator: %v", err)
	}
	_ = pgx.ErrNoRows
}

func TestAManualRecordShowsTheOperatorsName(t *testing.T) {
	e := newEnv(t)
	op := e.operator(t)
	c := clinic(t, "named")
	e.clean(t, c.ID)
	if _, err := e.consoleStore(t).Create(context.Background(), c, "platform:test"); err != nil {
		t.Fatal(err)
	}
	w, _ := outbox.NewWriter("tenancy", clock.System{})
	g := &postgres.GoLive{Pool: e.console, Outbox: w}
	if err := g.RecordManualCheck(context.Background(), domain.ManualCheck{Clinic: c.ID, Key: "public_phone", Done: true, Note: "n", Evidence: "e", By: op.ID, At: t0}, noEntry); err != nil {
		t.Fatal(err)
	}
	got, err := g.ManualChecks(context.Background(), c.ID)
	if err != nil || len(got) != 1 || got[0].ByName != "Test Operator" || got[0].By != op.ID {
		t.Errorf("records %+v, %v", got, err)
	}
}
