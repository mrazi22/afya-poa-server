package wiring_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// These tests are about the audit schema itself: what the database allows and refuses, whoever the
// caller is. They run as the database owner and switch to app_role or console_role the way the real
// logins would. Tests of Record and RecordDenied are in internal/audit.

const (
	insufficientPrivilege = "42501"
	restrictViolation     = "23001" // the append-only trigger
	checkViolation        = "23514"
)

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// base is a valid entry's columns, as the owner would insert them. Tests override single columns.
func base(clinic ids.ID) map[string]any {
	return map[string]any{
		"clinic_id": clinic.String(), "category": "ACCESS", "action": "records.patient_page.opened",
		"outcome": "ALLOWED", "actor_kind": "STAFF", "actor_id": ids.New().String(), "retention": "CLINICAL",
	}
}

// insertAs inserts one entry built from cols and returns the error. The column names are ours, the
// values are query arguments.
func insertAs(ctx context.Context, q interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, cols map[string]any) error {
	names := make([]string, 0, len(cols))
	for name := range cols {
		names = append(names, name)
	}
	sort.Strings(names) // a fixed order, so the arguments line up with the columns
	marks := make([]string, len(names))
	args := make([]any, len(names))
	for i, name := range names {
		marks[i] = fmt.Sprintf("$%d", i+1)
		args[i] = cols[name]
	}
	_, err := q.Exec(ctx, `INSERT INTO audit.entry (`+strings.Join(names, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
	return err
}

// inRolledBackTx runs fn in a transaction on the owner's pool that is always rolled back, so a test
// can write entries without leaving any (the trail cannot be cleaned up afterwards).
func inRolledBackTx(t *testing.T, pool *pgxpool.Pool, fn func(ctx context.Context, tx pgx.Tx)) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	fn(ctx, tx)
}

// try runs one statement in a savepoint that is rolled back, and returns its error.
func try(ctx context.Context, tx pgx.Tx, sql string, args ...any) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	_, err = sp.Exec(ctx, sql, args...)
	return err
}

// actAs switches the transaction to a login role, in a clinic when one is given.
func actAs(t *testing.T, ctx context.Context, tx pgx.Tx, role string, clinic ids.ID) {
	t.Helper()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+role); err != nil {
		t.Fatal(err)
	}
	if !clinic.IsZero() {
		if _, err := tx.Exec(ctx, `SELECT set_config('app.clinic_id', $1, true)`, clinic.String()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheAuditTableRejectsMalformedEntriesWhoeverWritesThem(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()
	long := func(n int) string { return strings.Repeat("a", n) }

	cases := []struct {
		name       string
		set        map[string]any
		constraint string // "" means the entry must be accepted
	}{
		{"a valid entry", nil, ""},
		{"an unknown category", map[string]any{"category": "OTHER"}, "entry_category"},
		{"an action without a module", map[string]any{"action": "opened"}, "entry_action"},
		{"an action in capitals", map[string]any{"action": "Records.Opened"}, "entry_action"},
		{"an action that is too long", map[string]any{"action": "records." + long(60)}, "entry_action"},
		{"an unknown outcome", map[string]any{"outcome": "MAYBE"}, "entry_outcome"},
		{"an unknown kind of actor", map[string]any{"actor_kind": "ROBOT"}, "entry_actor_kind"},
		{"a staff member with no id", map[string]any{"actor_id": nil}, "entry_actor"},
		{"a job with no id is fine", map[string]any{"actor_kind": "SYSTEM", "actor_id": nil}, ""},
		{"support access without its grant", map[string]any{"actor_kind": "SUPPORT"}, "entry_grant"},
		{"a grant on someone who is not support", map[string]any{"grant_id": ids.New().String()}, "entry_grant"},
		{"support access with its grant", map[string]any{"actor_kind": "SUPPORT", "grant_id": ids.New().String()}, ""},
		{"a subject kind without an id", map[string]any{"subject_kind": "patient"}, "entry_subject"},
		{"a subject with both parts", map[string]any{"subject_kind": "patient", "subject_id": ids.New().String()}, ""},
		{"an address hash of the wrong length", map[string]any{"ip_hash": []byte{1, 2, 3}}, "entry_hashes"},
		{"an empty reason", map[string]any{"reason": ""}, "entry_reason"},
		{"a reason of 200 characters", map[string]any{"reason": long(200)}, ""},
		{"a reason of 201 characters", map[string]any{"reason": long(201)}, "entry_reason"},
		{"an empty list of sections", map[string]any{"sections": []string{}}, "entry_sections"},
		{"an access entry kept as financial", map[string]any{"retention": "FINANCIAL"}, "entry_retention"},
		{"a change kept as financial", map[string]any{"category": "CHANGE", "retention": "FINANCIAL"}, ""},
		{"a security entry kept as clinical", map[string]any{"category": "SECURITY"}, "entry_retention"},
		{"a security entry kept as security", map[string]any{"category": "SECURITY", "retention": "SECURITY"}, ""},
		{"a platform entry kept as clinical", map[string]any{"category": "PLATFORM"}, "entry_retention"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cols := base(clinic)
			for k, v := range c.set {
				cols[k] = v
			}
			inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
				err := insertAs(ctx, tx, cols)
				if c.constraint == "" {
					if err != nil {
						t.Errorf("a valid entry was refused: %v", err)
					}
					return
				}
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != checkViolation || pgErr.ConstraintName != c.constraint {
					t.Errorf("err = %v, want check %s", err, c.constraint)
				}
			})
		})
	}
}

func TestTheDatabaseStampsTheHashAndTheTime(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		cols := base(clinic)
		cols["row_hash"] = make([]byte, 32) // an insert that names its own hash
		if err := insertAs(ctx, tx, cols); err != nil {
			t.Fatal(err)
		}
		var zero, matches bool
		var id int64
		var at time.Time
		err := tx.QueryRow(ctx, `
			SELECT id, at, row_hash = '\x0000000000000000000000000000000000000000000000000000000000000000'::bytea,
			       row_hash = audit.hash_row(id, at, clinic_id, category, action, outcome, actor_kind, actor_id, actor_role,
			                                 grant_id, subject_kind, subject_id, request_id, session_id, ip_hash, ua_hash,
			                                 reason, sections, retention)
			  FROM audit.entry WHERE clinic_id = $1`, clinic.String()).Scan(&id, &at, &zero, &matches)
		if err != nil {
			t.Fatal(err)
		}
		if zero || !matches {
			t.Errorf("the supplied hash was kept (zero=%v) or the stored hash is not the row's hash (matches=%v)", zero, matches)
		}
		if id <= 0 || time.Since(at) > time.Minute || time.Until(at) > time.Minute {
			t.Errorf("id=%d at=%v: the database should set both", id, at)
		}
	})
}

// quoteNullable is how the hash function writes one value: NULL as the word, anything else in
// single quotes with the quotes doubled. (No value in this test holds a backslash, which Postgres
// would write differently.)
func quoteNullable(s *string) string {
	if s == nil {
		return "NULL"
	}
	return "'" + strings.ReplaceAll(*s, "'", "''") + "'"
}

// TestTheHashFormatDoesNotChange pins audit.hash_row, version v1: the same text, hashed in Go, gives
// the same bytes as the database, and those bytes are written down here. Every hash ever stored is
// checked against this function, so changing it would make the whole trail look tampered with.
func TestTheHashFormatDoesNotChange(t *testing.T) {
	pool, _ := migratedPool(t)
	str := func(s string) *string { return &s }
	const clinic = "0192f3a0-0000-7000-8000-000000000001"

	fields := []*string{
		str("42"),
		str("2026-12-08T09:15:30.123456"), // 09:15 UTC, to the microsecond
		str(clinic),
		str("ACCESS"), str("records.patient_page.opened"), str("ALLOWED"),
		str("STAFF"), str("0192f3a0-0000-7000-8000-0000000000d1"), str("doctor"), nil,
		str("patient"), str("0192f3a0-0000-7000-8000-0000000000a1"),
		str("0192f3a0-0000-7000-8000-0000000000f1"), nil,
		str(strings.Repeat("ab", 32)), nil,
		str("it's a test | with a pipe"),
		str("{summary,notes}"),
		str("CLINICAL"),
	}
	parts := []string{"v1"}
	for _, f := range fields {
		parts = append(parts, quoteNullable(f))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	inGo := hex.EncodeToString(sum[:])

	var inDB string
	err := pool.QueryRow(context.Background(), `
		SELECT encode(audit.hash_row(
			42, '2026-12-08 12:15:30.123456+03'::timestamptz, $1::uuid, 'ACCESS', 'records.patient_page.opened', 'ALLOWED',
			'STAFF', '0192f3a0-0000-7000-8000-0000000000d1', 'doctor', NULL,
			'patient', '0192f3a0-0000-7000-8000-0000000000a1',
			'0192f3a0-0000-7000-8000-0000000000f1', NULL,
			decode($2, 'hex'), NULL,
			'it''s a test | with a pipe', '{summary,notes}', 'CLINICAL'), 'hex')`,
		clinic, strings.Repeat("ab", 32)).Scan(&inDB)
	if err != nil {
		t.Fatal(err)
	}
	if inDB != inGo {
		t.Errorf("the database and the written-out format disagree:\n  database %s\n  go       %s", inDB, inGo)
	}
	const pinned = "15364dd647b0e7a6e78cfdd529097339406401bd5c75079472354fa3b698dd32"
	if inDB != pinned {
		t.Errorf("the v1 hash changed: got %s, pinned %s", inDB, pinned)
	}
}

func TestTwoDifferentEntriesNeverShareAHashInput(t *testing.T) {
	// Values that would collide under a naive join with "|" must not collide here.
	pool, _ := migratedPool(t)
	var a, b []byte
	args := func(role, reason string) []any { return []any{role, reason} }
	q := `SELECT audit.hash_row(1, '2026-01-01+00', '00000000-0000-0000-0000-000000000001', 'ACCESS', 'audit.viewer.opened', 'ALLOWED',
	             'STAFF', NULL, $1, NULL, NULL, NULL, NULL, NULL, NULL, NULL, $2, NULL, 'CLINICAL')`
	if err := pool.QueryRow(context.Background(), q, args("a|b", "c")...).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), q, args("a", "b|c")...).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if string(a) == string(b) {
		t.Error("two different entries have the same hash")
	}
	// NULL and the text 'NULL' are different values too.
	if err := pool.QueryRow(context.Background(), q, args("x", "NULL")...).Scan(&a); err != nil {
		t.Fatal(err)
	}
	var n *string
	if err := pool.QueryRow(context.Background(), q, "x", n).Scan(&b); err != nil {
		t.Fatal(err)
	}
	if string(a) == string(b) {
		t.Error("NULL and the text NULL have the same hash")
	}
}

func TestNobodyButTheOwnerTouchesTheTrailExceptToAddAndRead(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()

	var partition string
	if err := pool.QueryRow(context.Background(), `
		SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = 'audit.entry'::regclass AND c.relname <> 'entry_default' ORDER BY 1 LIMIT 1`).Scan(&partition); err != nil {
		t.Fatal(err)
	}

	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		if err := insertAs(ctx, tx, base(clinic)); err != nil { // a row for the attempts below to aim at
			t.Fatal(err)
		}
		actAs(t, ctx, tx, "app_role", clinic)

		// What the API role may do: add an entry naming the columns it is allowed to name, and read
		// its own clinic's entries.
		if err := try(ctx, tx, `INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, retention)
		                         VALUES ($1, 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', $2, 'CLINICAL')`,
			clinic.String(), ids.New().String()); err != nil {
			t.Errorf("the API role could not add an entry: %v", err)
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.entry`).Scan(&n); err != nil || n != 1 {
			t.Errorf("the API role should see its clinic's one entry: n=%d err=%v", n, err)
		}

		// What it may not.
		refused := []struct{ what, sql string }{
			{"UPDATE", `UPDATE audit.entry SET reason = 'x'`},
			{"UPDATE of the clinic", `UPDATE audit.entry SET clinic_id = clinic_id`},
			{"DELETE", `DELETE FROM audit.entry`},
			{"TRUNCATE", `TRUNCATE audit.entry`},
			{"choosing the id", `INSERT INTO audit.entry (id, clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			                     VALUES (1, '` + clinic.String() + `', 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', gen_random_uuid(), 'CLINICAL')`},
			{"choosing the time", `INSERT INTO audit.entry (at, clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			                       VALUES ('2020-01-01', '` + clinic.String() + `', 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', gen_random_uuid(), 'CLINICAL')`},
			{"choosing the hash", `INSERT INTO audit.entry (row_hash, clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			                       VALUES (decode(repeat('00', 32), 'hex'), '` + clinic.String() + `', 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', gen_random_uuid(), 'CLINICAL')`},
			{"reading a partition directly", `SELECT count(*) FROM audit.entry_default`},
			{"reading a monthly partition directly", `SELECT count(*) FROM audit.` + partition},
			{"writing a partition directly", `INSERT INTO audit.entry_default (clinic_id, category, action, outcome, actor_kind, actor_id, retention)
			                                  VALUES ('` + clinic.String() + `', 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', gen_random_uuid(), 'CLINICAL')`},
			{"making partitions", `SELECT audit.create_partitions(1)`},
			{"switching the trigger off", `ALTER TABLE audit.entry DISABLE TRIGGER entry_hash`},
			{"dropping the table", `DROP TABLE audit.entry`},
			{"moving the sequence", `SELECT setval('audit.entry_id_seq', 1)`},
			{"turning triggers off for the session", `SET session_replication_role = replica`},
		}
		for _, c := range refused {
			if err := try(ctx, tx, c.sql); pgCode(err) != insufficientPrivilege {
				t.Errorf("%s as app_role: err = %v, want permission denied", c.what, err)
			}
		}

		// The console role has nothing in this schema.
		if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
			t.Fatal(err)
		}
		actAs(t, ctx, tx, "console_role", ids.ID{})
		if err := try(ctx, tx, `SELECT count(*) FROM audit.entry`); pgCode(err) != insufficientPrivilege {
			t.Errorf("console_role reading the trail: err = %v, want permission denied", err)
		}
	})
}

func TestEvenTheOwnerCannotRewriteTheTrail(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		if err := insertAs(ctx, tx, base(clinic)); err != nil {
			t.Fatal(err)
		}
		for _, sql := range []string{
			`UPDATE audit.entry SET reason = 'edited' WHERE clinic_id = '` + clinic.String() + `'`,
			`UPDATE audit.entry SET row_hash = row_hash WHERE clinic_id = '` + clinic.String() + `'`,
			`DELETE FROM audit.entry WHERE clinic_id = '` + clinic.String() + `'`,
			`TRUNCATE audit.entry`,
			`TRUNCATE audit.entry_default`,
		} {
			err := try(ctx, tx, sql)
			if pgCode(err) != restrictViolation || !strings.Contains(err.Error(), "append-only") {
				t.Errorf("%s: err = %v, want the append-only refusal", sql, err)
			}
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.entry WHERE clinic_id = $1 AND reason IS NULL`, clinic.String()).Scan(&n); err != nil || n != 1 {
			t.Errorf("the entry must be untouched: n=%d err=%v", n, err)
		}
	})
}

func TestMonthlyPartitions(t *testing.T) {
	pool, _ := migratedPool(t)
	ctx := context.Background()

	// Making partitions twice makes them once.
	execAll(t, pool, `SELECT audit.create_partitions(2)`)
	var again int
	if err := pool.QueryRow(ctx, `SELECT audit.create_partitions(2)`).Scan(&again); err != nil || again != 0 {
		t.Errorf("the second run made %d partitions (err %v), want 0", again, err)
	}
	for _, months := range []string{"-1", "37", "NULL"} {
		if _, err := pool.Exec(ctx, `SELECT audit.create_partitions(`+months+`)`); err == nil {
			t.Errorf("create_partitions(%s) was accepted", months)
		}
	}

	// Every partition, including the default one, carries the three triggers.
	var bare []string
	rows, err := pool.Query(ctx, `
		SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
		 WHERE i.inhparent = 'audit.entry'::regclass
		   AND (SELECT count(DISTINCT t.tgname) FROM pg_trigger t
		         WHERE t.tgrelid = c.oid AND NOT t.tgisinternal
		           AND t.tgname IN ('entry_hash', 'entry_append_only', 'entry_no_truncate')) <> 3
		 ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		bare = append(bare, name)
	}
	rows.Close()
	if len(bare) != 0 {
		t.Errorf("partitions without the hash, append-only and truncate triggers: %v", bare)
	}

	// Entries land in the month their time says, bounds at midnight UTC.
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth := thisMonth.AddDate(0, 1, 0)
	name := func(m time.Time) string { return "audit.entry_" + m.Format("200601") }
	cases := []struct {
		what string
		at   time.Time
		want string
	}{
		{"the first instant of this month", thisMonth, name(thisMonth)},
		{"the last microsecond of this month", nextMonth.Add(-time.Microsecond), name(thisMonth)},
		{"the first instant of next month", nextMonth, name(nextMonth)},
		{"a month that has no partition", time.Date(2001, 5, 17, 12, 0, 0, 0, time.UTC), "audit.entry_default"},
	}
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		for i, c := range cases {
			clinic := ids.New()
			cols := base(clinic)
			cols["at"] = c.at
			if err := insertAs(ctx, tx, cols); err != nil {
				t.Fatalf("%s: %v", c.what, err)
			}
			var got string
			if err := tx.QueryRow(ctx, `SELECT tableoid::regclass::text FROM audit.entry WHERE clinic_id = $1`, clinic.String()).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("case %d, %s: row went to %s, want %s", i, c.what, got, c.want)
			}
		}
	})
}

func TestThePlatformsOwnEntriesAreOutOfTheAPIRolesReach(t *testing.T) {
	pool, _ := migratedPool(t)
	clinic := ids.New()
	const platform = "00000000-0000-0000-0000-000000000000"
	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		cols := base(ids.ID{})
		cols["clinic_id"] = platform
		cols["category"], cols["retention"], cols["actor_kind"], cols["actor_id"] = "PLATFORM", "FINANCIAL", "PLATFORM", ids.New().String()
		if err := insertAs(ctx, tx, cols); err != nil {
			t.Fatal(err)
		}
		actAs(t, ctx, tx, "app_role", clinic)

		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.entry WHERE clinic_id = $1`, platform).Scan(&n); err != nil || n != 0 {
			t.Errorf("the API role sees %d platform entries (err %v), want none", n, err)
		}
		err := try(ctx, tx, `INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, retention)
		                      VALUES ($1, 'ACCESS', 'audit.viewer.opened', 'ALLOWED', 'STAFF', $2, 'CLINICAL')`, platform, ids.New().String())
		if pgCode(err) != insufficientPrivilege {
			t.Errorf("the API role writing a platform entry: err = %v, want refused", err)
		}
	})
}

// TestTheConsoleWritesThePlatformChainThroughOneDoor: audit.record_platform is the console's only
// way into the trail. It writes the platform's own chain whatever it is asked, and cannot be made to
// write a clinic's chain, an entry of another actor kind or a clinical category; the console role can
// neither read the trail nor write it directly, and the API role cannot call the door.
func TestTheConsoleWritesThePlatformChainThroughOneDoor(t *testing.T) {
	pool, _ := migratedPool(t)
	const platform = "00000000-0000-0000-0000-000000000000"
	operator, session := ids.New(), ids.New()
	door := `SELECT audit.record_platform($1, 'tenancy.clinic.create_requested', 'ALLOWED', $2, 'operator', 'clinic', $3, NULL, $4, NULL, NULL, NULL, 'FINANCIAL')`

	inRolledBackTx(t, pool, func(ctx context.Context, tx pgx.Tx) {
		actAs(t, ctx, tx, "console_role", ids.ID{})
		clinic := ids.New()
		if _, err := tx.Exec(ctx, door, "PLATFORM", operator.String(), clinic.String(), session.String()); err != nil {
			t.Fatalf("the console writing a platform entry: %v", err)
		}
		security := strings.Replace(door, "'FINANCIAL'", "'SECURITY'", 1)
		if _, err := tx.Exec(ctx, security, "SECURITY", operator.String(), clinic.String(), session.String()); err != nil {
			t.Errorf("a SECURITY entry of the platform: %v", err)
		}
		for what, args := range map[string][]any{
			"an ACCESS entry":  {"ACCESS", operator.String(), clinic.String(), session.String()},
			"a CHANGE entry":   {"CHANGE", operator.String(), clinic.String(), session.String()},
			"no actor":         {"PLATFORM", nil, clinic.String(), session.String()},
			"a malformed kind": {"platform", operator.String(), clinic.String(), session.String()},
		} {
			if err := try(ctx, tx, door, args...); err == nil {
				t.Errorf("the door accepted %s", what)
			}
		}

		// The console still has no right of its own on the trail.
		for what, sql := range map[string]string{
			"reading the trail":          `SELECT count(*) FROM audit.entry`,
			"inserting a platform entry": `INSERT INTO audit.entry (clinic_id, category, action, outcome, actor_kind, actor_id, retention) VALUES ('` + platform + `', 'PLATFORM', 'x', 'ALLOWED', 'PLATFORM', gen_random_uuid(), 'FINANCIAL')`,
			"calling the hash":           `SELECT audit.hash_row(1, now(), NULL, 'a', 'b', 'c', 'd', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, 'f')`,
		} {
			if err := try(ctx, tx, sql); pgCode(err) != insufficientPrivilege {
				t.Errorf("console_role %s: err = %v, want permission denied", what, err)
			}
		}

		// What the door wrote is in the platform's chain, as the PLATFORM actor, and nowhere else.
		if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
			t.Fatal(err)
		}
		var n int
		var kind, hashOK string
		if err := tx.QueryRow(ctx, `SELECT count(*), min(actor_kind), (count(*) FILTER (WHERE row_hash IS NOT NULL))::text
		                              FROM audit.entry WHERE actor_id = $1`, operator.String()).Scan(&n, &kind, &hashOK); err != nil {
			t.Fatal(err)
		}
		if n != 2 || kind != "PLATFORM" || hashOK != "2" {
			t.Errorf("the door wrote %d entries of kind %q with %s hashes, want 2 PLATFORM entries with hashes", n, kind, hashOK)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit.entry WHERE actor_id = $1 AND clinic_id <> $2`, operator.String(), platform).Scan(&n); err != nil || n != 0 {
			t.Errorf("%d entries outside the platform's chain (err %v)", n, err)
		}

		// The API role cannot call it, in or out of a clinic.
		actAs(t, ctx, tx, "app_role", ids.New())
		if err := try(ctx, tx, door, "PLATFORM", operator.String(), clinic.String(), session.String()); pgCode(err) != insufficientPrivilege {
			t.Errorf("app_role calling the door: err = %v, want permission denied", err)
		}
	})
}
