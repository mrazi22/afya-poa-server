package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestEverySQLStatementIsMadeOfFixedText is the injection sweep of Tenancy S8's isolation test. The database's
// row-level security keeps clinics apart for code that behaves; its one weakness (ADR 0019) is that anything able to
// run arbitrary SQL as the application role can ask for any clinic. So the other wall is that no statement is ever
// built from anything a caller sent: every SQL text handed to Exec, Query or QueryRow must be a literal, a constant,
// or a concatenation of those, and values travel as parameters. Where a statement must name a table, a column or a
// number that the code itself chose, it is listed below with the reason, and the list is checked both ways.
func TestEverySQLStatementIsMadeOfFixedText(t *testing.T) {
	reviewed := map[string]string{
		"internal/platform/outbox/outbox.go: w.table":                             "a module's outbox table, made by NewWriter through db.Ident, which accepts only a lower-case schema name",
		"internal/platform/outbox/relay.go: table":                                "the same, through db.Ident",
		"internal/platform/inbox/inbox.go: i.table":                               "a module's inbox table, made by New through db.Ident",
		"internal/platform/timers/timers.go: s.table":                             "a module's timer table, made by New through db.Ident",
		"internal/platform/timers/timers.go: r.Store.table":                       "the same",
		"internal/identity/internal/adapters/postgres/staff.go: where":            "oneInvitation's condition: its three callers each pass a literal and every value is a parameter",
		"internal/tenancy/internal/adapters/postgres/billing.go: suffix":          "' FOR UPDATE' or nothing, chosen by a bool",
		"internal/tenancy/internal/adapters/postgres/billing.go: itemLock":        "' FOR UPDATE OF i' or nothing, chosen by a bool",
		"internal/tenancy/internal/adapters/postgres/billing.go: sql":             "idList's statement: its callers each pass a literal",
		"internal/tenancy/internal/adapters/postgres/exit.go: sql":                "a literal built from a constant column list, with ' FOR UPDATE' added by a bool",
		"internal/tenancy/internal/adapters/postgres/console_signals.go: clinics": "the signals helper's inner query: its seven callers each pass a literal",
	}
	used := map[string]bool{}
	var problems []string
	dirs := map[string][]string{}
	err := filepath.WalkDir("../..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		// The test harness builds statements from names its tests chose, and is not part of any process.
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") && !strings.Contains(filepath.ToSlash(p), "internal/platform/testkit/") {
			dirs[filepath.Dir(p)] = append(dirs[filepath.Dir(p)], p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for dir, files := range dirs {
		fset := token.NewFileSet()
		var parsed []*ast.File
		for _, f := range files {
			af, err := parser.ParseFile(fset, f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			parsed = append(parsed, af)
		}
		// The string constants of the package are fixed text too.
		consts := map[string]bool{}
		for _, af := range parsed {
			for _, decl := range af.Decls {
				if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.CONST {
					for _, spec := range g.Specs {
						for _, n := range spec.(*ast.ValueSpec).Names {
							consts[n.Name] = true
						}
					}
				}
			}
		}
		var fixed func(e ast.Expr) bool
		fixed = func(e ast.Expr) bool {
			switch x := e.(type) {
			case *ast.BasicLit:
				return x.Kind == token.STRING
			case *ast.Ident:
				return consts[x.Name]
			case *ast.ParenExpr:
				return fixed(x.X)
			case *ast.BinaryExpr:
				return x.Op == token.ADD && fixed(x.X) && fixed(x.Y)
			}
			return false
		}
		for i, af := range parsed {
			rel := filepath.ToSlash(strings.TrimPrefix(filepath.ToSlash(files[i]), "../../"))
			ast.Inspect(af, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "Exec" && sel.Sel.Name != "Query" && sel.Sel.Name != "QueryRow") {
					return true
				}
				calls++
				// The pieces of the statement that are not fixed text, each judged on its own.
				for _, piece := range dynamicPieces(call.Args[1], fixed) {
					key := rel + ": " + piece
					if _, ok := reviewed[key]; ok {
						used[key] = true
						continue
					}
					problems = append(problems, key+"  ("+fset.Position(call.Pos()).String()+")")
				}
				return true
			})
		}
		_ = dir
	}
	if calls < 100 {
		t.Errorf("the sweep saw only %d statements: it is not looking where the SQL is", calls)
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Errorf("a statement is not fixed text: %s", p)
	}
	for k := range reviewed {
		if !used[k] {
			t.Errorf("the reviewed list holds %q, which is no longer in the code", k)
		}
	}
}

// dynamicPieces returns the parts of a statement's text that are not fixed: the whole expression when it is not a
// concatenation, otherwise each operand of the concatenation that is not fixed.
func dynamicPieces(e ast.Expr, fixed func(ast.Expr) bool) []string {
	if fixed(e) {
		return nil
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return dynamicPieces(x.X, fixed)
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			return append(dynamicPieces(x.X, fixed), dynamicPieces(x.Y, fixed)...)
		}
	}
	return []string{types.ExprString(e)}
}
