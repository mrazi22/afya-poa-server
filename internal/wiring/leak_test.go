package wiring_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/rls"
	"github.com/mrazi22/afya-poa-server/internal/platform/testkit"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// TestEveryClinicTableHasALeakTest is the generated cross-clinic test (T1 of the tenancy design)
// run on every clinic table of every module.
func TestEveryClinicTableHasALeakTest(t *testing.T) {
	pool, _ := migratedPool(t)
	testkit.LeakSuite{Pool: pool, Policy: wiring.RLSPolicy(), Seeds: leakSeeds}.Run(t)
}

// TestLeakSuiteCatchesBrokenIsolation proves the generated test is not vacuous: it passes a table
// built with the helper and fails each of the ways isolation can be broken.
func TestLeakSuiteCatchesBrokenIsolation(t *testing.T) {
	pool, schema := migratedPool(t)
	ctx := context.Background()
	table := fmt.Sprintf(`"%s".t`, schema)
	ref := schema + ".t"

	seed := func(ctx context.Context, tx pgx.Tx, clinic ids.ID) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+table+` (clinic_id, note) VALUES ($1, 'x')`, clinic)
		return err
	}
	const own = `clinic_id = tenancy.current_clinic()`
	enable := []string{
		`ALTER TABLE ` + table + ` ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE ` + table + ` FORCE ROW LEVEL SECURITY`,
	}
	grant := `GRANT SELECT, INSERT, UPDATE, DELETE ON ` + table + ` TO app_role`

	cases := []struct {
		name  string
		setup []string
		seed  testkit.LeakSeed
		want  string // a fragment of the problem the suite must report; "" means no problem
	}{
		{
			name:  "a table made with the helper is clean",
			setup: []string{`SELECT tenancy.enable_clinic_rls('` + table + `')`, grant},
			seed:  seed,
		},
		{
			name:  "no row-level security",
			setup: []string{grant},
			seed:  seed,
			want:  "of another clinic",
		},
		{
			name:  "a policy that lets everyone in",
			setup: append(append([]string{}, enable...), `CREATE POLICY p ON `+table+` TO app_role USING (true) WITH CHECK (true)`, grant),
			seed:  seed,
			want:  "of another clinic",
		},
		{
			name:  "a policy that lets nobody in",
			setup: append(append([]string{}, enable...), `CREATE POLICY p ON `+table+` TO app_role USING (false) WITH CHECK (false)`, grant),
			seed:  seed,
			want:  "want exactly the clinic's own",
		},
		{
			name: "reads and changes are protected but inserts are not",
			setup: append(append([]string{}, enable...),
				`CREATE POLICY r ON `+table+` FOR SELECT TO app_role USING (`+own+`)`,
				`CREATE POLICY u ON `+table+` FOR UPDATE TO app_role USING (`+own+`) WITH CHECK (`+own+`)`,
				`CREATE POLICY d ON `+table+` FOR DELETE TO app_role USING (`+own+`)`,
				`CREATE POLICY i ON `+table+` FOR INSERT TO app_role WITH CHECK (true)`,
				grant),
			seed: seed,
			want: "inserting a row for another clinic was not refused",
		},
		{
			// Not a hole, and the suite agrees: Postgres also applies the SELECT policy to the new
			// row of an UPDATE, so a row cannot be handed to a clinic whose rows the role cannot see.
			name: "an update policy that is loose on its own is held back by the select policy",
			setup: append(append([]string{}, enable...),
				`CREATE POLICY r ON `+table+` FOR SELECT TO app_role USING (`+own+`)`,
				`CREATE POLICY u ON `+table+` FOR UPDATE TO app_role USING (`+own+`) WITH CHECK (true)`,
				`CREATE POLICY d ON `+table+` FOR DELETE TO app_role USING (`+own+`)`,
				`CREATE POLICY i ON `+table+` FOR INSERT TO app_role WITH CHECK (`+own+`)`,
				grant),
			seed: seed,
		},
		{
			name: "a policy written with a bare cast fails when the setting is empty",
			setup: append(append([]string{}, enable...),
				`CREATE POLICY p ON `+table+` TO app_role
				   USING (clinic_id = current_setting('app.clinic_id', true)::uuid)
				   WITH CHECK (clinic_id = current_setting('app.clinic_id', true)::uuid)`,
				grant),
			seed: seed,
			want: "the query failed instead of returning no rows",
		},
		{
			name: "the console role holds a right on the table",
			// With the use of the schema, so that only the table's own grant can decide.
			setup: []string{`SELECT tenancy.enable_clinic_rls('` + table + `')`, grant,
				`GRANT USAGE ON SCHEMA "` + schema + `" TO console_role`, `GRANT SELECT ON ` + table + ` TO console_role`},
			seed: seed,
			want: "console_role was not refused",
		},
		{
			name:  "the application role was never granted the table",
			setup: []string{`SELECT tenancy.enable_clinic_rls('` + table + `')`},
			seed:  seed,
			want:  "does app_role have USAGE on the schema and SELECT on the table",
		},
		{
			name:  "no seed was registered",
			setup: []string{`SELECT tenancy.enable_clinic_rls('` + table + `')`, grant},
			seed:  nil,
			want:  "no leak-test seed",
		},
		{
			name:  "a seed that inserts nothing",
			setup: []string{`SELECT tenancy.enable_clinic_rls('` + table + `')`, grant},
			seed:  func(context.Context, pgx.Tx, ids.ID) error { return nil },
			want:  "inserted no row",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// A module's first migration grants app_role the use of its schema; the cases below
			// grant on the table (or deliberately do not).
			execAll(t, pool, `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`, `CREATE SCHEMA "`+schema+`"`,
				`GRANT USAGE ON SCHEMA "`+schema+`" TO app_role`,
				`CREATE TABLE `+table+` (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), clinic_id uuid NOT NULL, note text)`)
			execAll(t, pool, c.setup...)

			seeds := map[string]testkit.LeakSeed{}
			if c.seed != nil {
				seeds[ref] = c.seed
			}
			suite := testkit.LeakSuite{Pool: pool, Policy: rls.Policy{Schemas: []string{schema}}, Seeds: seeds}
			problems := suite.CheckTable(ctx, ref)

			if c.want == "" {
				for _, p := range problems {
					t.Error(p)
				}
				return
			}
			for _, p := range problems {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Errorf("no problem mentioning %q; got %q", c.want, problems)
		})
	}

	// The suite leaves nothing behind, even when it fails: everything it does is rolled back.
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d seeded rows were left in the table", rows)
	}
}
