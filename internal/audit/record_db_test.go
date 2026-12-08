package audit_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/db"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/platform/tenant"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests run Record and RecordDenied against the real migrated database, as the API's own
// database role, so row-level security and the privileges are in force. They skip without
// TEST_DATABASE_URL. Tests of the database objects themselves (privileges, triggers, partitions)
// are in internal/wiring.

var (
	migrateOnce sync.Once
	migrateErr  error
)

type env struct {
	owner  *pgxpool.Pool // the database owner, who may read every clinic and clean up
	app    *pgxpool.Pool // logged in as app_role
	hasher *crypto.KeyedHasher
	logs   *bytes.Buffer
	mod    *audit.Module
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
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE app_role`)
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{9}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	mod, err := wiring.Audit(audit.Deps{Pool: app, Hasher: hasher, Log: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return env{owner: owner, app: app, hasher: hasher, logs: logs, mod: mod}
}

// newClinic returns a clinic id whose entries are removed when the test ends. Nothing else can
// remove an entry: the trail is append-only, so the cleanup turns the triggers off for its own
// session, which only a superuser may do.
func (e env) newClinic(t *testing.T) ids.ID {
	t.Helper()
	clinic := ids.New()
	t.Cleanup(func() {
		ctx := context.Background()
		tx, err := e.owner.Begin(ctx)
		if err != nil {
			t.Errorf("clean up: %v", err)
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		for _, sql := range []string{
			`SET LOCAL session_replication_role = replica`,
			`DELETE FROM audit.entry WHERE clinic_id = '` + clinic.String() + `'`,
		} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Errorf("clean up: %v", err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Errorf("clean up: %v", err)
		}
	})
	return clinic
}

type who struct {
	user, session, request ids.ID
}

// actor returns a context for a doctor working in clinic: the verified principal, the request, and
// the clinic for the transaction.
func actor(clinic ids.ID) (context.Context, who) {
	w := who{user: ids.New(), session: ids.New(), request: ids.New()}
	ctx := principal.With(context.Background(), principal.Principal{
		Kind: principal.Staff, ID: w.user, Role: "doctor", Clinic: clinic, SessionID: w.session,
	})
	ctx = principal.WithRequest(ctx, principal.Request{ID: w.request, IP: "41.90.1.2", UserAgent: "Mozilla/5.0 (Android)"})
	return tenant.With(ctx, clinic), w
}

type stored struct {
	ID                                              int64
	At                                              time.Time
	Category, Action, Outcome, ActorKind, Retention string
	ActorID, ActorRole, GrantID                     *string
	SubjectKind, SubjectID, RequestID, SessionID    *string
	IPHash, UAHash, RowHash                         []byte
	Reason                                          *string
	Sections                                        []string
	Partition                                       string
}

func (e env) entries(t *testing.T, clinic ids.ID) []stored {
	t.Helper()
	rows, err := e.owner.Query(context.Background(), `
		SELECT id, at, category, action, outcome, actor_kind, retention,
		       actor_id::text, actor_role, grant_id::text,
		       subject_kind, subject_id::text, request_id::text, session_id::text,
		       ip_hash, ua_hash, row_hash, reason, sections, tableoid::regclass::text
		  FROM audit.entry WHERE clinic_id = $1 ORDER BY id`, clinic.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []stored
	for rows.Next() {
		var s stored
		if err := rows.Scan(&s.ID, &s.At, &s.Category, &s.Action, &s.Outcome, &s.ActorKind, &s.Retention,
			&s.ActorID, &s.ActorRole, &s.GrantID,
			&s.SubjectKind, &s.SubjectID, &s.RequestID, &s.SessionID,
			&s.IPHash, &s.UAHash, &s.RowHash, &s.Reason, &s.Sections, &s.Partition); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e env) count(t *testing.T, clinic ids.ID) int { return len(e.entries(t, clinic)) }

var errBoom = errors.New("the action failed")

func TestAnEntryCommitsAndRollsBackWithItsAction(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, _ := actor(clinic)
	a := e.mod.Audit()

	// The action succeeds: the entry is there.
	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		return a.Record(ctx, tx, audit.Entry{Action: audit.ViewerOpened})
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, clinic); n != 1 {
		t.Fatalf("%d entries after a committed action, want 1", n)
	}

	// The action fails after recording: the entry goes with it, because it is in the same transaction.
	err = tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		if err := a.Record(ctx, tx, audit.Entry{Action: audit.ViewerOpened}); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
	if n := e.count(t, clinic); n != 1 {
		t.Errorf("%d entries after a rolled-back action, want still 1", n)
	}
}

func TestADeniedEntrySurvivesTheRollbackOfItsRequest(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, _ := actor(clinic)
	a := e.mod.Audit()

	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		if err := a.Record(ctx, tx, audit.Entry{Action: audit.ViewerOpened}); err != nil {
			return err
		}
		if err := a.RecordDenied(ctx, audit.Entry{Action: audit.ViewerOpened}); err != nil {
			return err
		}
		return errBoom // the request is refused and rolled back
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v", err)
	}
	got := e.entries(t, clinic)
	if len(got) != 1 || got[0].Outcome != "DENIED" {
		t.Fatalf("want exactly the DENIED entry to survive, got %+v", got)
	}
}

func TestADeniedEntryIsWrittenEvenWhenTheRequestWasCancelled(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, _ := actor(clinic)
	ctx, cancel := context.WithCancel(ctx)
	cancel() // the client went away while it was being refused

	if err := e.mod.Audit().RecordDenied(ctx, audit.Entry{Action: audit.ViewerOpened}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, clinic); n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
}

func TestTheStoredEntryHoldsOnlyWhatTheContextAndTheCatalogueSay(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, w := actor(clinic)
	patient := ids.New()
	before := time.Now().Add(-time.Minute)

	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		return e.mod.Audit().Record(ctx, tx, audit.Entry{
			Action:   audit.PageActionForTests,
			Subject:  audit.Subject{Kind: "patient", ID: patient},
			Reason:   "follow-up on the lab result",
			Sections: []string{"summary", "lab_results"},
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	got := e.entries(t, clinic)
	if len(got) != 1 {
		t.Fatalf("%d entries", len(got))
	}
	s := got[0]
	str := func(p *string) string {
		if p == nil {
			return "<null>"
		}
		return *p
	}
	checks := []struct{ field, got, want string }{
		{"category", s.Category, "ACCESS"},
		{"action", s.Action, "audit.test.page_opened"},
		{"outcome", s.Outcome, "ALLOWED"},
		{"retention", s.Retention, "CLINICAL"},
		{"actor kind", s.ActorKind, "STAFF"},
		{"actor id", str(s.ActorID), w.user.String()},
		{"actor role", str(s.ActorRole), "doctor"},
		{"grant", str(s.GrantID), "<null>"},
		{"subject kind", str(s.SubjectKind), "patient"},
		{"subject id", str(s.SubjectID), patient.String()},
		{"request", str(s.RequestID), w.request.String()},
		{"session", str(s.SessionID), w.session.String()},
		{"reason", str(s.Reason), "follow-up on the lab result"},
		{"sections", strings.Join(s.Sections, ","), "summary,lab_results"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.field, c.got, c.want)
		}
	}
	if s.ID <= 0 || s.At.Before(before) || s.At.After(time.Now().Add(time.Minute)) {
		t.Errorf("the database should have set id and time: id=%d at=%v", s.ID, s.At)
	}
	if !bytes.Equal(s.IPHash, e.hasher.Hash("audit.ip", "41.90.1.2")) || !bytes.Equal(s.UAHash, e.hasher.Hash("audit.ua", "Mozilla/5.0 (Android)")) {
		t.Error("the address and the device must be stored as keyed hashes")
	}
	if bytes.Contains(s.IPHash, []byte("41.90")) || len(s.RowHash) != 32 {
		t.Errorf("bad hashes: ip %x row %x", s.IPHash, s.RowHash)
	}
	if !strings.HasPrefix(s.Partition, "audit.entry_") {
		t.Errorf("the entry is in %q, want a monthly partition", s.Partition)
	}
}

func TestAnEntryForAnotherClinicThanTheTransactionsIsRefused(t *testing.T) {
	e := newEnv(t)
	mine, other := e.newClinic(t), e.newClinic(t)
	ctx, _ := actor(mine)
	// The principal says clinic "mine", the transaction belongs to "other": the database refuses.
	txCtx := tenant.With(ctx, other)

	err := tenant.InTx(txCtx, e.app, func(tx pgx.Tx) error {
		return e.mod.Audit().Record(ctx, tx, audit.Entry{Action: audit.ViewerOpened})
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("err = %v, want a row-level-security refusal", err)
	}
	if strings.Contains(err.Error(), mine.String()) || strings.Contains(err.Error(), other.String()) {
		t.Errorf("the error must not carry the row's values: %v", err)
	}
	if e.count(t, mine)+e.count(t, other) != 0 {
		t.Error("an entry was written")
	}
}

func TestASecurityEntryThatCannotBeWrittenDoesNotBreakTheRequest(t *testing.T) {
	e := newEnv(t)
	mine, other := e.newClinic(t), e.newClinic(t)
	ctx, _ := actor(mine)
	txCtx := tenant.With(ctx, other)
	a := e.mod.Audit()

	// A SECURITY entry that the database refuses is logged and swallowed, and the transaction is
	// still usable afterwards (the write ran under a savepoint): an ACCESS entry written next, for
	// the transaction's own clinic, goes through.
	otherCtx, _ := actor(other)
	err := tenant.InTx(txCtx, e.app, func(tx pgx.Tx) error {
		if err := a.Record(ctx, tx, audit.Entry{Action: audit.SecurityActionForTests}); err != nil {
			t.Errorf("a failed SECURITY entry must not be returned: %v", err)
		}
		return a.Record(otherCtx, tx, audit.Entry{Action: audit.ViewerOpened})
	})
	if err != nil {
		t.Fatalf("the transaction should have survived: %v", err)
	}
	if e.count(t, mine) != 0 {
		t.Error("the refused entry was written")
	}
	got := e.entries(t, other)
	if len(got) != 1 || got[0].Action != "audit.viewer.opened" {
		t.Errorf("want only the later ACCESS entry, got %+v", got)
	}
	logged := e.logs.String()
	if !strings.Contains(logged, "audit write failed") || !strings.Contains(logged, "audit.test.security_event") {
		t.Errorf("the failure must be logged, got %q", logged)
	}
}

func TestASecurityEntryThatCanBeWrittenIsKept(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, _ := actor(clinic)

	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		return e.mod.Audit().Record(ctx, tx, audit.Entry{Action: audit.SecurityActionForTests})
	})
	if err != nil {
		t.Fatal(err)
	}
	got := e.entries(t, clinic)
	if len(got) != 1 || got[0].Category != "SECURITY" || got[0].Retention != "SECURITY" {
		t.Errorf("got %+v", got)
	}
}

func TestEntriesThatBreakTheRulesWriteNothing(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, _ := actor(clinic)
	a := e.mod.Audit()
	patient := audit.Subject{Kind: "patient", ID: ids.New()}

	tests := []struct {
		name  string
		ctx   context.Context
		entry audit.Entry
		want  error
	}{
		{"the zero key", ctx, audit.Entry{}, audit.ErrUnknownAction},
		{"a reason with a phone number", ctx, audit.Entry{Action: audit.PageActionForTests, Subject: patient, Reason: "call 0712 345 678"}, audit.ErrReasonPersonalData},
		{"a section that is not listed", ctx, audit.Entry{Action: audit.PageActionForTests, Subject: patient, Reason: "x", Sections: []string{"billing"}}, audit.ErrSectionNotAllowed},
		{"no principal", tenant.With(context.Background(), clinic), audit.Entry{Action: audit.ViewerOpened}, audit.ErrNoPrincipal},
	}
	for _, tc := range tests {
		err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error { return a.Record(tc.ctx, tx, tc.entry) })
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if n := e.count(t, clinic); n != 0 {
		t.Errorf("%d entries written", n)
	}
}

func TestSeveralEntriesInOneTransactionKeepTheirOrder(t *testing.T) {
	e := newEnv(t)
	clinic := e.newClinic(t)
	ctx, _ := actor(clinic)
	a := e.mod.Audit()

	err := tenant.InTx(ctx, e.app, func(tx pgx.Tx) error {
		for i := 0; i < 3; i++ {
			if err := a.Record(ctx, tx, audit.Entry{Action: audit.ViewerOpened}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := e.entries(t, clinic)
	if len(got) != 3 || got[0].ID >= got[1].ID || got[1].ID >= got[2].ID {
		t.Errorf("ids must rise in write order: %+v", got)
	}
	if got[0].At.After(got[2].At) {
		t.Errorf("times must not run backwards: %v then %v", got[0].At, got[2].At)
	}
}
