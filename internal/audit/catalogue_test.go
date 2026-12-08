package audit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestAuditsOwnActionsAreInTheCatalogue pins the six actions of design decision AU3, with the
// category each belongs to.
func TestAuditsOwnActionsAreInTheCatalogue(t *testing.T) {
	want := map[string]string{
		"audit.viewer.opened":       "ACCESS",
		"audit.export.created":      "ACCESS",
		"audit.anomaly.reviewed":    "ADMIN",
		"audit.incident_review.run": "ADMIN",
		"audit.rule.changed":        "PLATFORM",
		"audit.verify.run":          "PLATFORM",
	}
	got := map[string]string{}
	for _, k := range catalogue.Keys() {
		if strings.HasPrefix(k.String(), "audit.test.") {
			continue // added by export_test.go
		}
		def, _ := catalogue.Lookup(k)
		got[k.String()] = string(def.Category)
	}
	for key, category := range want {
		if got[key] != category {
			t.Errorf("%s: category %q, want %q", key, got[key], category)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the catalogue holds %d audit actions, want %d: %v", len(got), len(want), got)
	}
}

// TestActionsLiveInTheirModulesFile is the build check on the catalogue: every action is declared
// by a define call in actions_<module>.go, with that module's name, so a reviewer who owns a module
// sees every change to its actions in one file. Nothing else in the package may call define.
func TestActionsLiveInTheirModulesFile(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	calls := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		module, isActionsFile := strings.CutPrefix(strings.TrimSuffix(name, ".go"), "actions_")
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "define" {
				return true
			}
			calls++
			switch {
			case !isActionsFile:
				t.Errorf("%s: define is called outside an actions_<module>.go file", name)
			case len(call.Args) == 0:
				t.Errorf("%s: define without arguments", name)
			default:
				// The module must be written out as a string, so the check can read it.
				lit, isLit := call.Args[0].(*ast.BasicLit)
				if !isLit {
					t.Errorf("%s: the first argument of define must be the module's name as a string literal", name)
					break
				}
				if got, err := strconv.Unquote(lit.Value); err != nil || got != module {
					t.Errorf("%s: an action defined with module %s, but the file is for %q", name, lit.Value, module)
				}
			}
			return true
		})
	}
	if calls == 0 {
		t.Error("found no define calls at all: the check is looking in the wrong place")
	}
}
