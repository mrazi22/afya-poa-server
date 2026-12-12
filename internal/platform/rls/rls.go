// Package rls checks, against a migrated database, that every table keeps one clinic's rows away
// from another's. It is the build-time check of the tenancy design: tools/rlslint runs it in CI, and
// a test runs it on every `go test`, so a migration that adds a table without the protection fails
// the build and cannot ship.
//
// The rule is default deny. Every table in a module's schema falls into exactly one of three
// kinds, and a table that is none of them is a violation:
//
//   - A clinic table has a clinic_id column. It must have row-level security enabled and forced,
//     and its only policies must be the standard one (tenancy.enable_clinic_rls adds it). The
//     console role may have no access to it, outside the tenancy schema, and the API role may not
//     TRUNCATE it, because TRUNCATE ignores row-level security.
//   - An exempt table is on a reviewed list of queue-like tables (outbox, inbox, timers) that carry
//     ids and times but no personal data, and that workers must read across clinics.
//   - A global table is on a reviewed list of tables that hold no clinic's rows at all (the plans,
//     the platform settings). Putting a table here is a statement that it has no clinic's data.
//
// Two more rules sit on top of these:
//
//   - A partition of a table (the monthly pieces of the audit trail) is not classified on its own:
//     its parent is. But the API role and the console role may hold no privilege on a partition,
//     because row-level security on the parent does not apply to a query that names the partition.
//   - An append-only table is on a reviewed list of tables nobody may rewrite (the audit trail).
//     The API role may not UPDATE or DELETE it, at table or column level.
//   - A SECURITY DEFINER function runs with its owner's rights, so it skips row-level security the
//     way a table owner would. Every one in a module schema must be on a reviewed list, must fix
//     its search_path, and must not be executable by PUBLIC. (Views are not checked yet.)
//
// The lists live in internal/wiring, so a change to any of them shows in review.
package rls

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mrazi22/afya-poa-server/internal/platform/db"
)

// Entry is one table on a reviewed list, with the reason it is there.
type Entry struct {
	Table  string // "schema.table"
	Reason string
}

// Policy says what to check and which tables are reviewed exceptions.
type Policy struct {
	// Schemas are the module schemas to check. Anything else in the database is ignored.
	Schemas []string
	// Exempt are clinic-keyed queue tables that skip row-level security (they carry ids and times only).
	Exempt []Entry
	// Global are tables with no clinic's rows in them.
	Global []Entry
	// AppendOnly are tables whose rows nobody rewrites after the insert (the audit trail). The
	// API role may not UPDATE or DELETE them. They still follow the rules of their kind above.
	AppendOnly []Entry
	// Definers are the SECURITY DEFINER functions, "schema.function", that may exist in the
	// checked schemas. Each is a deliberate door through the row-level security, so each needs a
	// reason a reviewer can challenge.
	Definers []Entry
}

// Violation is one broken rule on one table.
type Violation struct {
	Table  string
	Rule   string
	Detail string
}

func (v Violation) String() string { return fmt.Sprintf("%s: %s: %s", v.Table, v.Rule, v.Detail) }

// Rule names, so a test can tell which rule fired.
const (
	RuleUnclassified    = "unclassified"
	RuleNotEnabled      = "rls-not-enabled"
	RuleNotForced       = "rls-not-forced"
	RuleNoPolicy        = "no-policy"
	RuleBadPolicy       = "bad-policy"
	RuleConsoleAccess   = "console-access"
	RuleAppTruncate     = "app-truncate"
	RulePartitionAccess = "partition-access"
	RuleAppendOnly      = "append-only-violated"
	RuleStaleEntry      = "stale-entry"
	RuleExemptAndGlobal = "listed-twice"
	RuleDefinerUnlisted = "definer-unlisted"
	RuleDefinerPath     = "definer-search-path"
	RuleDefinerPublic   = "definer-public"
)

// Report is what Check found.
type Report struct {
	Checked    int // tables looked at
	Violations []Violation
}

// The text Postgres gives back for the standard policy's expressions (pg_policies shows the
// deparsed expression). Only this exact shape passes: anything cleverer, such as an added OR, is
// a hole until a person has reviewed it and widened this check.
const clinicExpr = "(clinic_id = tenancy.current_clinic())"

type tableFacts struct {
	schema, name               string
	hasClinicID                bool
	enabled, forced            bool
	appTruncate, consoleAccess bool
	isPartition                bool
	appAccess, appRewrite      bool // app_role holds any privilege / UPDATE or DELETE (table or column)
}

func (f tableFacts) ref() string { return f.schema + "." + f.name }

type policyFacts struct {
	table, name, permissive, cmd, qual, check string
	roles                                     []string
}

// ClinicTables returns the "schema.table" of every clinic table in the policy's schemas that is not
// exempt. The leak-test generator runs one test for each.
func ClinicTables(ctx context.Context, q db.DBTX, p Policy) ([]string, error) {
	facts, err := readTables(ctx, q, p.Schemas)
	if err != nil {
		return nil, err
	}
	exempt := refs(p.Exempt)
	var out []string
	for _, f := range facts {
		if f.hasClinicID && !f.isPartition && !slices.Contains(exempt, f.ref()) {
			out = append(out, f.ref())
		}
	}
	return out, nil
}

// Check inspects every table in the policy's schemas. The database must have been migrated, so that
// the roles app_role and console_role exist.
func Check(ctx context.Context, q db.DBTX, p Policy) (Report, error) {
	facts, err := readTables(ctx, q, p.Schemas)
	if err != nil {
		return Report{}, err
	}
	policies, err := readPolicies(ctx, q, p.Schemas)
	if err != nil {
		return Report{}, err
	}

	var r Report
	add := func(table, rule, format string, args ...any) {
		r.Violations = append(r.Violations, Violation{Table: table, Rule: rule, Detail: fmt.Sprintf(format, args...)})
	}

	exempt, global, appendOnly := refs(p.Exempt), refs(p.Global), refs(p.AppendOnly)
	for _, ref := range exempt {
		if slices.Contains(global, ref) {
			add(ref, RuleExemptAndGlobal, "it is on both the exempt list and the global list")
		}
	}

	seen := map[string]bool{}
	for _, f := range facts {
		ref := f.ref()
		if f.isPartition {
			// The parent's policy does not apply to a query that names the partition, so neither
			// application role may touch one. The parent carries the classification.
			if f.appAccess || f.consoleAccess {
				add(ref, RulePartitionAccess, "a role has a privilege on a partition, which would bypass the row-level security of its parent; grant on the parent only")
			}
			continue
		}
		seen[ref] = true
		r.Checked++

		if f.appTruncate {
			add(ref, RuleAppTruncate, "app_role may TRUNCATE it, and TRUNCATE ignores row-level security")
		}
		if f.appRewrite && slices.Contains(appendOnly, ref) {
			add(ref, RuleAppendOnly, "app_role may UPDATE or DELETE rows of an append-only table")
		}
		if slices.Contains(exempt, ref) || slices.Contains(global, ref) {
			continue
		}
		if !f.hasClinicID {
			add(ref, RuleUnclassified, "it has no clinic_id column and is not on the reviewed global or exempt list (internal/wiring/rls.go)")
			continue
		}

		if !f.enabled {
			add(ref, RuleNotEnabled, "row-level security is not enabled; call tenancy.enable_clinic_rls in the migration that creates the table")
		}
		if !f.forced {
			add(ref, RuleNotForced, "row-level security is not forced, so the table's owner would see every clinic's rows")
		}
		if f.consoleAccess && f.schema != "tenancy" {
			add(ref, RuleConsoleAccess, "console_role has a privilege on a clinical table")
		}

		var mine []policyFacts
		for _, pol := range policies {
			if pol.table == ref {
				mine = append(mine, pol)
			}
		}
		if len(mine) == 0 {
			add(ref, RuleNoPolicy, "it has no policy, so nobody can use it; call tenancy.enable_clinic_rls")
		}
		for _, pol := range mine {
			if detail := policyProblem(f.schema, pol); detail != "" {
				add(ref, RuleBadPolicy, "policy %q: %s", pol.name, detail)
			}
		}
	}

	for _, e := range slices.Concat(p.Exempt, p.Global, p.AppendOnly) {
		if !seen[e.Table] {
			add(e.Table, RuleStaleEntry, "it is on a reviewed list but there is no such table in the checked schemas")
		}
	}

	definers, err := readDefiners(ctx, q, p.Schemas)
	if err != nil {
		return Report{}, err
	}
	listed, found := refs(p.Definers), map[string]bool{}
	for _, d := range definers {
		found[d.ref] = true
		if !slices.Contains(listed, d.ref) {
			add(d.ref, RuleDefinerUnlisted, "it is SECURITY DEFINER, so it runs with its owner's rights and skips row-level security; list it in internal/wiring/rls.go with the reason it needs to")
			continue
		}
		if !d.fixedPath {
			add(d.ref, RuleDefinerPath, "it is SECURITY DEFINER without a fixed search_path, so a schema the caller controls could stand in for one it uses; add SET search_path = pg_catalog, pg_temp")
		}
		if d.publicExec {
			add(d.ref, RuleDefinerPublic, "PUBLIC may execute it; revoke that and grant the roles that need it")
		}
	}
	for _, e := range p.Definers {
		if !found[e.Table] {
			add(e.Table, RuleStaleEntry, "it is on the reviewed list of SECURITY DEFINER functions but no such function exists in the checked schemas")
		}
	}

	slices.SortStableFunc(r.Violations, func(a, b Violation) int {
		if c := strings.Compare(a.Table, b.Table); c != 0 {
			return c
		}
		return strings.Compare(a.Rule, b.Rule)
	})
	return r, nil
}

// doorPolicies are the policies that let the owner of a reviewed SECURITY DEFINER function reach a
// clinic table across clinics. Each is a whole door: its table, its name, the one role it is for, the
// one command it allows and the exact text Postgres prints for its condition (USING for a read,
// WITH CHECK for an insert).
var doorPolicies = []struct{ table, name, role, cmd, qual, check string }{
	{"tenancy.clinic", "resolver_read", "tenancy_resolver", "SELECT", "true", ""},
	{"identity.membership", "directory_read", "identity_directory", "SELECT", "true", ""},
	{"audit.entry", "platform_chain", "audit_platform", "INSERT", "", "(clinic_id = '00000000-0000-0000-0000-000000000000'::uuid)"},
	{"identity.membership", "provisioner_read", "identity_provisioner", "SELECT", "((role = 'OWNER'::text) AND (revoked_at IS NULL))", ""},
	{"identity.invitation", "provisioner_invite", "identity_provisioner", "INSERT", "", "(role = 'OWNER'::text)"},
	{"identity.invitation", "provisioner_read", "identity_provisioner", "SELECT", "(role = 'OWNER'::text)", ""},
	{"identity.invitation", "provisioner_void", "identity_provisioner", "UPDATE", "((role = 'OWNER'::text) AND (accepted_at IS NULL))", "(role = 'OWNER'::text)"},
}

// policyProblem returns what is wrong with one policy on a clinic table, or "" if it is fine.
func policyProblem(schema string, pol policyFacts) string {
	// The console manages the tenancy registry and sees every clinic's row there by design.
	if schema == "tenancy" && slices.Equal(pol.roles, []string{"console_role"}) {
		return ""
	}
	// The owners of the reviewed SECURITY DEFINER functions reach one table each, outside any clinic
	// context: tenancy.resolve_slug reads the registry, identity.clinics_of the memberships,
	// audit.record_platform writes the platform's own chain. Only that table, only that command, only
	// that role; the function and the column privileges decide what it can actually do.
	for _, door := range doorPolicies {
		if pol.table == door.table && pol.name == door.name && pol.cmd == door.cmd &&
			pol.qual == door.qual && pol.check == door.check && slices.Equal(pol.roles, []string{door.role}) {
			return ""
		}
	}
	// A restrictive policy can only take rows away, so it cannot open a hole by itself.
	if pol.permissive == "RESTRICTIVE" {
		return ""
	}
	needsUsing := slices.Contains([]string{"ALL", "SELECT", "UPDATE", "DELETE"}, pol.cmd)
	needsCheck := slices.Contains([]string{"ALL", "INSERT"}, pol.cmd)
	if needsUsing && pol.qual != clinicExpr {
		return fmt.Sprintf("USING is %q, want %q", pol.qual, clinicExpr)
	}
	if needsCheck && pol.check != clinicExpr {
		return fmt.Sprintf("WITH CHECK is %q, want %q", pol.check, clinicExpr)
	}
	if pol.cmd == "UPDATE" && pol.check != "" && pol.check != clinicExpr {
		return fmt.Sprintf("WITH CHECK is %q, want %q", pol.check, clinicExpr)
	}
	return ""
}

func refs(es []Entry) []string {
	out := make([]string, 0, len(es))
	for _, e := range es {
		out = append(out, e.Table)
	}
	return out
}

func readTables(ctx context.Context, q db.DBTX, schemas []string) ([]tableFacts, error) {
	rows, err := q.Query(ctx, `
		SELECT n.nspname, c.relname,
		       EXISTS (SELECT 1 FROM pg_attribute a
		                WHERE a.attrelid = c.oid AND a.attname = 'clinic_id' AND a.attnum > 0 AND NOT a.attisdropped),
		       c.relrowsecurity, c.relforcerowsecurity,
		       has_table_privilege('app_role', c.oid, 'TRUNCATE'),
		       has_any_column_privilege('console_role', c.oid, 'SELECT,INSERT,UPDATE,REFERENCES')
		         OR has_table_privilege('console_role', c.oid, 'DELETE,TRUNCATE,TRIGGER'),
		       c.relispartition,
		       has_any_column_privilege('app_role', c.oid, 'SELECT,INSERT,UPDATE,REFERENCES')
		         OR has_table_privilege('app_role', c.oid, 'DELETE,TRUNCATE,TRIGGER'),
		       has_any_column_privilege('app_role', c.oid, 'UPDATE')
		         OR has_table_privilege('app_role', c.oid, 'DELETE')
		  FROM pg_class c
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE c.relkind IN ('r', 'p')
		   AND n.nspname = ANY($1)
		   AND c.relname <> 'goose_version'
		 ORDER BY n.nspname, c.relname`, schemas)
	if err != nil {
		return nil, fmt.Errorf("rls: read tables (has the database been migrated, so app_role and console_role exist?): %w", err)
	}
	defer rows.Close()
	var out []tableFacts
	for rows.Next() {
		var f tableFacts
		if err := rows.Scan(&f.schema, &f.name, &f.hasClinicID, &f.enabled, &f.forced, &f.appTruncate, &f.consoleAccess,
			&f.isPartition, &f.appAccess, &f.appRewrite); err != nil {
			return nil, fmt.Errorf("rls: read tables: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func readPolicies(ctx context.Context, q db.DBTX, schemas []string) ([]policyFacts, error) {
	rows, err := q.Query(ctx, `
		SELECT schemaname || '.' || tablename, policyname, permissive, cmd, roles::text[],
		       coalesce(qual, ''), coalesce(with_check, '')
		  FROM pg_policies
		 WHERE schemaname = ANY($1)
		 ORDER BY 1, 2`, schemas)
	if err != nil {
		return nil, fmt.Errorf("rls: read policies: %w", err)
	}
	defer rows.Close()
	var out []policyFacts
	for rows.Next() {
		var p policyFacts
		if err := rows.Scan(&p.table, &p.name, &p.permissive, &p.cmd, &p.roles, &p.qual, &p.check); err != nil {
			return nil, fmt.Errorf("rls: read policies: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type definerFacts struct {
	ref        string
	fixedPath  bool
	publicExec bool
}

// readDefiners returns every SECURITY DEFINER function in the schemas, with whether it fixes its
// search_path and whether PUBLIC may execute it. Overloads share a name here: listing the name
// covers them all, which is why a module should not overload a definer.
func readDefiners(ctx context.Context, q db.DBTX, schemas []string) ([]definerFacts, error) {
	rows, err := q.Query(ctx, `
		SELECT n.nspname || '.' || p.proname,
		       coalesce(EXISTS (SELECT 1 FROM unnest(p.proconfig) cfg WHERE cfg LIKE 'search_path=%'), false),
		       EXISTS (SELECT 1 FROM aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
		                WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE')
		  FROM pg_proc p
		  JOIN pg_namespace n ON n.oid = p.pronamespace
		 WHERE p.prosecdef AND n.nspname = ANY($1)
		 ORDER BY 1`, schemas)
	if err != nil {
		return nil, fmt.Errorf("rls: read functions: %w", err)
	}
	defer rows.Close()
	var out []definerFacts
	for rows.Next() {
		var d definerFacts
		if err := rows.Scan(&d.ref, &d.fixedPath, &d.publicExec); err != nil {
			return nil, fmt.Errorf("rls: read functions: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
