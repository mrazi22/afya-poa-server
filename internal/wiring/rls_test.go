package wiring_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/rls"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// TestMigratedDatabasePassesTheRLSCheck is the build-time check itself, run on every
// `go test` against the migrated database: every table of every module has the protection.
func TestMigratedDatabasePassesTheRLSCheck(t *testing.T) {
	pool, _ := migratedPool(t)
	report, err := rls.Check(context.Background(), pool, wiring.RLSPolicy())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range report.Violations {
		t.Error(v)
	}
}

func rules(r rls.Report) []string {
	var out []string
	for _, v := range r.Violations {
		out = append(out, v.Table[strings.Index(v.Table, ".")+1:]+":"+v.Rule)
	}
	return out
}

// TestRLSCheckCatchesWhatItIsMeantTo builds small tables the way a careless migration would and
// checks that each mistake is reported, and that the helper's own output passes.
func TestRLSCheckCatchesWhatItIsMeantTo(t *testing.T) {
	pool, schema := migratedPool(t)
	ctx := context.Background()
	q := func(name string) string { return fmt.Sprintf(`"%s".%s`, schema, name) }
	policy := func(exempt, global []rls.Entry) rls.Policy {
		return rls.Policy{Schemas: []string{schema}, Exempt: exempt, Global: global}
	}
	const cols = `(id uuid PRIMARY KEY, clinic_id uuid NOT NULL, note text)`

	cases := []struct {
		name   string
		setup  []string
		policy func() rls.Policy
		want   []string // "table:rule", in the order the report sorts them
	}{
		{
			name: "a table made with the helper passes",
			setup: []string{
				`CREATE TABLE ` + q("ok") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("ok") + `')`,
				`GRANT SELECT, INSERT, UPDATE, DELETE ON ` + q("ok") + ` TO app_role`,
			},
		},
		{
			name:  "no row-level security at all",
			setup: []string{`CREATE TABLE ` + q("bare") + cols},
			want:  []string{"bare:no-policy", "bare:rls-not-enabled", "bare:rls-not-forced"},
		},
		{
			name: "enabled but not forced",
			setup: []string{
				`CREATE TABLE ` + q("unforced") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("unforced") + `')`,
				`ALTER TABLE ` + q("unforced") + ` NO FORCE ROW LEVEL SECURITY`,
			},
			want: []string{"unforced:rls-not-forced"},
		},
		{
			name: "a policy that lets everyone in",
			setup: []string{
				`CREATE TABLE ` + q("open") + cols,
				`ALTER TABLE ` + q("open") + ` ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE ` + q("open") + ` FORCE ROW LEVEL SECURITY`,
				`CREATE POLICY p ON ` + q("open") + ` TO app_role USING (true) WITH CHECK (true)`,
			},
			want: []string{"open:bad-policy"},
		},
		{
			name: "a policy with an OR true added",
			setup: []string{
				`CREATE TABLE ` + q("sneaky") + cols,
				`ALTER TABLE ` + q("sneaky") + ` ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE ` + q("sneaky") + ` FORCE ROW LEVEL SECURITY`,
				`CREATE POLICY p ON ` + q("sneaky") + ` TO app_role
				   USING (clinic_id = tenancy.current_clinic() OR true)
				   WITH CHECK (clinic_id = tenancy.current_clinic())`,
			},
			want: []string{"sneaky:bad-policy"},
		},
		{
			name: "a policy with no WITH CHECK, so writes could target another clinic",
			setup: []string{
				`CREATE TABLE ` + q("nocheck") + cols,
				`ALTER TABLE ` + q("nocheck") + ` ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE ` + q("nocheck") + ` FORCE ROW LEVEL SECURITY`,
				`CREATE POLICY p ON ` + q("nocheck") + ` FOR INSERT TO app_role WITH CHECK (true)`,
			},
			want: []string{"nocheck:bad-policy"},
		},
		{
			name: "the policy written by hand with a bare cast, which errors on a reused connection",
			setup: []string{
				`CREATE TABLE ` + q("naive") + cols,
				`ALTER TABLE ` + q("naive") + ` ENABLE ROW LEVEL SECURITY`,
				`ALTER TABLE ` + q("naive") + ` FORCE ROW LEVEL SECURITY`,
				`CREATE POLICY p ON ` + q("naive") + ` TO app_role
				   USING (clinic_id = current_setting('app.clinic_id', true)::uuid)
				   WITH CHECK (clinic_id = current_setting('app.clinic_id', true)::uuid)`,
			},
			want: []string{"naive:bad-policy"},
		},
		{
			name: "a table with no clinic_id that nobody has classified",
			setup: []string{
				`CREATE TABLE ` + q("mystery") + ` (id uuid PRIMARY KEY, name text)`,
			},
			want: []string{"mystery:unclassified"},
		},
		{
			name:   "the same table once it is on the global list",
			setup:  []string{`CREATE TABLE ` + q("plan") + ` (id uuid PRIMARY KEY, name text)`},
			policy: func() rls.Policy { return policy(nil, []rls.Entry{{Table: schema + ".plan", Reason: "platform data"}}) },
		},
		{
			name:   "an outbox-like table on the exempt list skips the clinic rules",
			setup:  []string{`CREATE TABLE ` + q("outbox") + cols},
			policy: func() rls.Policy { return policy([]rls.Entry{{Table: schema + ".outbox", Reason: "queue"}}, nil) },
		},
		{
			name: "app_role holding TRUNCATE, even on a table that is otherwise exempt",
			setup: []string{
				`CREATE TABLE ` + q("outbox") + cols,
				`GRANT TRUNCATE ON ` + q("outbox") + ` TO app_role`,
			},
			policy: func() rls.Policy { return policy([]rls.Entry{{Table: schema + ".outbox", Reason: "queue"}}, nil) },
			want:   []string{"outbox:app-truncate"},
		},
		{
			name: "the console role holding a right on a clinical table",
			setup: []string{
				`CREATE TABLE ` + q("seen") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("seen") + `')`,
				`GRANT SELECT (note) ON ` + q("seen") + ` TO console_role`,
			},
			want: []string{"seen:console-access"},
		},
		{
			name:   "a reviewed entry whose table no longer exists",
			policy: func() rls.Policy { return policy(nil, []rls.Entry{{Table: schema + ".gone", Reason: "was a table"}}) },
			want:   []string{"gone:stale-entry"},
		},
		{
			name: "a partitioned clinic table whose partitions nobody can reach",
			setup: []string{
				partitioned(q("parted")),
				`SELECT tenancy.enable_clinic_rls('` + q("parted") + `')`,
				`GRANT SELECT, INSERT ON ` + q("parted") + ` TO app_role`,
			},
		},
		{
			name: "app_role holding a right on a partition, which skips the parent's policy",
			setup: []string{
				partitioned(q("parted")),
				`SELECT tenancy.enable_clinic_rls('` + q("parted") + `')`,
				`GRANT SELECT ON ` + q("parted") + ` TO app_role`,
				`GRANT SELECT (note) ON ` + q("parted_2026") + ` TO app_role`,
			},
			want: []string{"parted_2026:partition-access"},
		},
		{
			name: "console_role holding a right on a partition",
			setup: []string{
				partitioned(q("parted")),
				`SELECT tenancy.enable_clinic_rls('` + q("parted") + `')`,
				`GRANT SELECT ON ` + q("parted_2026") + ` TO console_role`,
			},
			want: []string{"parted_2026:partition-access"},
		},
		{
			name: "an append-only table that app_role can only read and insert into",
			setup: []string{
				`CREATE TABLE ` + q("trail") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("trail") + `')`,
				`GRANT SELECT, INSERT ON ` + q("trail") + ` TO app_role`,
			},
			policy: func() rls.Policy { return appendOnly(schema, "trail") },
		},
		{
			name: "an append-only table that app_role may UPDATE",
			setup: []string{
				`CREATE TABLE ` + q("trail") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("trail") + `')`,
				`GRANT SELECT, INSERT, UPDATE ON ` + q("trail") + ` TO app_role`,
			},
			policy: func() rls.Policy { return appendOnly(schema, "trail") },
			want:   []string{"trail:append-only-violated"},
		},
		{
			name: "an append-only table that app_role may UPDATE in one column",
			setup: []string{
				`CREATE TABLE ` + q("trail") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("trail") + `')`,
				`GRANT SELECT, INSERT ON ` + q("trail") + ` TO app_role`,
				`GRANT UPDATE (note) ON ` + q("trail") + ` TO app_role`,
			},
			policy: func() rls.Policy { return appendOnly(schema, "trail") },
			want:   []string{"trail:append-only-violated"},
		},
		{
			name: "an append-only table that app_role may DELETE from",
			setup: []string{
				`CREATE TABLE ` + q("trail") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("trail") + `')`,
				`GRANT SELECT, INSERT, DELETE ON ` + q("trail") + ` TO app_role`,
			},
			policy: func() rls.Policy { return appendOnly(schema, "trail") },
			want:   []string{"trail:append-only-violated"},
		},
		{
			name: "a table that app_role may rewrite is fine when it is not on the append-only list",
			setup: []string{
				`CREATE TABLE ` + q("trail") + cols,
				`SELECT tenancy.enable_clinic_rls('` + q("trail") + `')`,
				`GRANT SELECT, INSERT, UPDATE, DELETE ON ` + q("trail") + ` TO app_role`,
			},
		},
		{
			name:   "an append-only entry whose table no longer exists",
			policy: func() rls.Policy { return appendOnly(schema, "gone") },
			want:   []string{"gone:stale-entry"},
		},
		{
			name:  "a table on both lists",
			setup: []string{`CREATE TABLE ` + q("both") + ` (id uuid PRIMARY KEY)`},
			policy: func() rls.Policy {
				e := []rls.Entry{{Table: schema + ".both", Reason: "?"}}
				return policy(e, e)
			},
			want: []string{"both:listed-twice"},
		},
		{
			name:  "a SECURITY DEFINER function that is not on the reviewed list",
			setup: []string{definer(q("door"), "SET search_path = pg_catalog, pg_temp", true)},
			want:  []string{"door:definer-unlisted"},
		},
		{
			name:   "a reviewed SECURITY DEFINER function with a fixed search_path and no PUBLIC access passes",
			setup:  []string{definer(q("door"), "SET search_path = pg_catalog, pg_temp", true)},
			policy: func() rls.Policy { return definers(schema, "door") },
		},
		{
			name:   "a reviewed SECURITY DEFINER function without a fixed search_path",
			setup:  []string{definer(q("door"), "", true)},
			policy: func() rls.Policy { return definers(schema, "door") },
			want:   []string{"door:definer-search-path"},
		},
		{
			name:   "a reviewed SECURITY DEFINER function that PUBLIC may execute",
			setup:  []string{definer(q("door"), "SET search_path = pg_catalog, pg_temp", false)},
			policy: func() rls.Policy { return definers(schema, "door") },
			want:   []string{"door:definer-public"},
		},
		{
			name:   "a reviewed SECURITY DEFINER function that no longer exists",
			policy: func() rls.Policy { return definers(schema, "gone") },
			want:   []string{"gone:stale-entry"},
		},
		{
			name:  "an ordinary function is not a door",
			setup: []string{`CREATE FUNCTION ` + q("plain") + `() RETURNS int LANGUAGE sql AS 'SELECT 1'`},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Each case gets the schema to itself.
			execAll(t, pool, `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`, `CREATE SCHEMA "`+schema+`"`)
			execAll(t, pool, c.setup...)
			p := policy(nil, nil)
			if c.policy != nil {
				p = c.policy()
			}
			report, err := rls.Check(ctx, pool, p)
			if err != nil {
				t.Fatal(err)
			}
			got := rules(report)
			if strings.Join(got, " ") != strings.Join(c.want, " ") {
				t.Errorf("violations = %v, want %v\n%v", got, c.want, report.Violations)
			}
		})
	}
}

// partitioned returns the statements that create table (a name already quoted with its schema) as a
// table partitioned by month, with one partition called <table>_2026, the way the audit trail is.
func partitioned(table string) string {
	return `CREATE TABLE ` + table + ` (id bigint NOT NULL, clinic_id uuid NOT NULL, at timestamptz NOT NULL, note text)
	          PARTITION BY RANGE (at);
	        CREATE TABLE ` + table + `_2026 PARTITION OF ` + table + `
	          FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`
}

// definer returns the statements that create a SECURITY DEFINER function (a name already quoted with
// its schema), with the given extra clause such as SET search_path, and takes execution away from
// PUBLIC when revoke is true.
func definer(fn, clause string, revoke bool) string {
	s := `CREATE FUNCTION ` + fn + `() RETURNS int LANGUAGE sql SECURITY DEFINER ` + clause + ` AS 'SELECT 1'`
	if revoke {
		s += `; REVOKE ALL ON FUNCTION ` + fn + `() FROM PUBLIC`
	}
	return s
}

// definers is a policy for schema that lists function as a reviewed SECURITY DEFINER function.
func definers(schema, function string) rls.Policy {
	return rls.Policy{Schemas: []string{schema}, Definers: []rls.Entry{{Table: schema + "." + function, Reason: "a test"}}}
}

// appendOnly is a policy for schema that lists table as append-only.
func appendOnly(schema, table string) rls.Policy {
	return rls.Policy{Schemas: []string{schema}, AppendOnly: []rls.Entry{{Table: schema + "." + table, Reason: "audit trail"}}}
}

func TestEnableClinicRLSRefusesATableWithoutAClinicID(t *testing.T) {
	pool, schema := migratedPool(t)
	execAll(t, pool,
		fmt.Sprintf(`CREATE TABLE "%s".nope (id uuid PRIMARY KEY)`, schema),
		fmt.Sprintf(`CREATE TABLE "%s".nullable (id uuid PRIMARY KEY, clinic_id uuid)`, schema),
		fmt.Sprintf(`CREATE TABLE "%s".texty (id uuid PRIMARY KEY, clinic_id text NOT NULL)`, schema),
	)
	for _, table := range []string{"nope", "nullable", "texty"} {
		_, err := pool.Exec(context.Background(), fmt.Sprintf(`SELECT tenancy.enable_clinic_rls('"%s".%s')`, schema, table))
		if err == nil || !strings.Contains(err.Error(), "needs a clinic_id column of type uuid NOT NULL") {
			t.Errorf("%s: err = %v, want a refusal", table, err)
		}
	}
}

func TestEnableClinicRLSIsSafeToRunTwice(t *testing.T) {
	pool, schema := migratedPool(t)
	table := fmt.Sprintf(`"%s".twice`, schema)
	execAll(t, pool,
		`CREATE TABLE `+table+` (id uuid PRIMARY KEY, clinic_id uuid NOT NULL)`,
		`SELECT tenancy.enable_clinic_rls('`+table+`')`,
		`SELECT tenancy.enable_clinic_rls('`+table+`')`,
	)
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_policies WHERE schemaname = $1 AND tablename = 'twice'`, schema).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d policies after running the helper twice, want 1", n)
	}
}
