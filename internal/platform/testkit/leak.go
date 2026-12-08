package testkit

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/rls"
)

// LeakSeed inserts one valid row of one clinic table for the given clinic, inside tx. It runs as
// the database owner, so it may also insert the parent rows the table's foreign keys need. The
// generator finds the rows again by their clinic_id.
type LeakSeed func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error

// LeakSuite is the generated cross-clinic test of the tenancy design: for every clinic table, log
// in as the API role in clinic A and try to read, change, delete and insert clinic B's rows. It
// also checks that no clinic context means no rows, that a forged context shows nothing, and that
// the console role is turned away.
//
// A table needs a seed so the test has rows to try to reach; a table without one fails, which is
// how a new table is forced to come with its leak test.
type LeakSuite struct {
	// Pool connects as a user that may SET ROLE app_role and console_role (the owner or a
	// superuser, as in the local and CI databases).
	Pool *pgxpool.Pool
	// Policy names the schemas to cover and the reviewed exempt tables to skip.
	Policy rls.Policy
	// Seeds maps "schema.table" to the function that inserts one row for a clinic.
	Seeds map[string]LeakSeed
}

const insufficientPrivilege = "42501" // permission denied, or a row-level-security violation

// Run generates one subtest per clinic table.
func (s LeakSuite) Run(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	tables, err := rls.ClinicTables(ctx, s.Pool, s.Policy)
	if err != nil {
		t.Fatal(err)
	}
	for ref := range s.Seeds {
		found := false
		for _, table := range tables {
			found = found || table == ref
		}
		if !found {
			t.Errorf("a leak-test seed is registered for %s, which is not a clinic table (renamed or removed?)", ref)
		}
	}
	if len(tables) == 0 {
		t.Log("no clinic tables yet, so there is nothing to generate")
	}
	for _, table := range tables {
		t.Run(table, func(t *testing.T) {
			for _, problem := range s.CheckTable(ctx, table) {
				t.Error(problem)
			}
		})
	}
}

// CheckTable runs the generated test on one table, "schema.table", and returns what it found
// wrong. Everything happens in one transaction that is rolled back, so no rows are left behind.
func (s LeakSuite) CheckTable(ctx context.Context, ref string) (problems []string) {
	bad := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	schema, name, _ := cutRef(ref)
	table := pgx.Identifier{schema, name}.Sanitize()

	seed := s.Seeds[ref]
	if seed == nil {
		bad("no leak-test seed is registered for %s: add one in internal/wiring/leak_seeds_test.go that inserts one valid row for a clinic", ref)
		return problems
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		bad("begin: %v", err)
		return problems
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	a, b := ids.New(), ids.New()
	for _, clinic := range []ids.ID{a, b} {
		if err := seed(ctx, tx, clinic); err != nil {
			bad("the seed failed for a clinic: %v", err)
			return problems
		}
	}
	owned := map[ids.ID]int{}
	for _, clinic := range []ids.ID{a, b} {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE clinic_id = $1`, clinic).Scan(&n); err != nil {
			bad("count the seeded rows: %v", err)
			return problems
		}
		owned[clinic] = n
		if n == 0 {
			bad("the seed inserted no row with the clinic's clinic_id, so the test has nothing to protect")
			return problems
		}
	}

	// From here on, act as the application's database role.
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE app_role`); err != nil {
		bad("switch to app_role: %v", err)
		return problems
	}
	inClinic := func(clinic string) error {
		_, err := tx.Exec(ctx, `SELECT set_config('app.clinic_id', $1, true)`, clinic)
		return err
	}

	for _, pair := range [][2]ids.ID{{a, b}, {b, a}} {
		me, other := pair[0], pair[1]
		who := fmt.Sprintf("as clinic %s", short(me))
		if err := inClinic(me.String()); err != nil {
			bad("set the clinic: %v", err)
			return problems
		}

		// Read: exactly my rows (so the policy is not simply refusing everything), none of the other's.
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			bad("%s: cannot read the table: %v (does app_role have USAGE on the schema and SELECT on the table?)", who, err)
			return problems
		}
		if n != owned[me] {
			bad("%s: SELECT returned %d rows, want exactly the clinic's own %d", who, n, owned[me])
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE clinic_id = $1`, other).Scan(&n); err != nil {
			bad("%s: read the other clinic's rows: %v", who, err)
		} else if n != 0 {
			bad("%s: read %d row(s) of another clinic", who, n)
		}

		// Change and delete another clinic's rows: nothing may be affected.
		unwanted := func(what string, affected int64, err error) {
			switch {
			case err == nil && affected != 0:
				bad("%s: %s affected %d row(s) of another clinic", who, what, affected)
			case err != nil && sqlState(err) != insufficientPrivilege:
				bad("%s: %s failed unexpectedly: %v", who, what, err)
			}
		}
		affected, err := attempt(ctx, tx, `UPDATE `+table+` SET clinic_id = clinic_id WHERE clinic_id = $1`, other)
		unwanted("UPDATE", affected, err)
		affected, err = attempt(ctx, tx, `DELETE FROM `+table+` WHERE clinic_id = $1`, other)
		unwanted("DELETE", affected, err)

		// Hand my own row to the other clinic, or insert one as the other clinic: both must be refused.
		// (Postgres also applies the SELECT policy to the new row of an UPDATE, so the first can only
		// succeed if the read check above has already failed. It is kept as a second line of defence.)
		if affected, err = attempt(ctx, tx, `UPDATE `+table+` SET clinic_id = $2 WHERE clinic_id = $1`, me, other); !refused(affected, err) {
			bad("%s: moving a row to another clinic was not refused (rows=%d, err=%v)", who, affected, err)
		}
		if affected, err = attempt(ctx, tx, `INSERT INTO `+table+` (clinic_id) VALUES ($1)`, other); !refused(affected, err) {
			bad("%s: inserting a row for another clinic was not refused (rows=%d, err=%v)", who, affected, err)
		}
	}

	// No context, a forged context and a malformed one must show nothing.
	for _, c := range []struct{ what, value string }{
		{"with no clinic set", ""},
		{"with a clinic that owns nothing", ids.New().String()},
	} {
		if err := inClinic(c.value); err != nil {
			bad("set the clinic: %v", err)
			return problems
		}
		// In a savepoint, so a query that fails does not abort the rest of the test.
		if n, err := countInSavepoint(ctx, tx, table); err != nil {
			bad("%s: the query failed instead of returning no rows: %v", c.what, err)
		} else if n != 0 {
			bad("%s: SELECT returned %d row(s), want none", c.what, n)
		}
	}
	if err := inClinic("not-a-uuid"); err != nil {
		bad("set the clinic: %v", err)
		return problems
	}
	// A malformed value may fail the query (that is fine: it fails closed) but must never show rows.
	if n, err := countInSavepoint(ctx, tx, table); err == nil && n != 0 {
		bad("with a malformed clinic: SELECT returned %d row(s), want an error or none", n)
	}

	// The console role is turned away from clinical tables (it manages the tenancy schema).
	if _, err := tx.Exec(ctx, `RESET ROLE`); err != nil {
		bad("reset the role: %v", err)
		return problems
	}
	if schema != "tenancy" {
		// Not in a savepoint: a rolled-back savepoint would undo the role switch.
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE console_role`); err != nil {
			bad("switch to console_role: %v", err)
			return problems
		}
		if _, err := attempt(ctx, tx, `SELECT 1 FROM `+table+` LIMIT 1`); sqlState(err) != insufficientPrivilege {
			bad("console_role was not refused on %s (err=%v)", ref, err)
		}
	}
	return problems
}

// attempt runs one statement in a savepoint that is always rolled back, so a statement the database
// rejects does not abort the surrounding transaction and nothing it changes is kept. It returns
// the number of rows the statement affected.
func attempt(ctx context.Context, tx pgx.Tx, sql string, args ...any) (int64, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = sp.Rollback(context.WithoutCancel(ctx)) }()
	tag, err := sp.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

// countInSavepoint counts the rows of table that the current role and clinic can see, in a savepoint
// that is rolled back, so that an error from the query leaves the transaction usable.
func countInSavepoint(ctx context.Context, tx pgx.Tx, table string) (int, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = sp.Rollback(context.WithoutCancel(ctx)) }()
	var n int
	err = sp.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n)
	return n, err
}

// refused reports whether a write that must not happen was stopped by the database.
func refused(affected int64, err error) bool {
	return affected == 0 && sqlState(err) == insufficientPrivilege
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func cutRef(ref string) (schema, name string, ok bool) {
	for i := 0; i < len(ref); i++ {
		if ref[i] == '.' {
			return ref[:i], ref[i+1:], true
		}
	}
	return "", ref, false
}

func short(id ids.ID) string {
	s := id.String()
	return s[len(s)-6:]
}
