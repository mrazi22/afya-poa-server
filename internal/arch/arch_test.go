// Package arch holds the architecture rules as tests. They run with go test ./... and fail the
// build when code reaches across a boundary the design draws.
//
// The Go compiler already stops one module importing another module's internal/ folder. These
// tests add what the compiler cannot see: modules importing each other's public packages, the
// shared libraries importing modules, and the layers inside a module importing in the wrong
// direction.
package arch

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modulePath = "github.com/mrazi22/afya-poa-server"

// notModules are the folders under internal/ that are not business modules.
var notModules = []string{"platform", "wiring", "arch"}

type pkg struct {
	ImportPath   string
	Imports      []string
	TestImports  []string
	XTestImports []string
}

func (p pkg) allImports() []string {
	out := slices.Clone(p.Imports)
	out = append(out, p.TestImports...)
	return append(out, p.XTestImports...)
}

// trackSources reads every Go file under the repo so that go test's result cache notices when
// one changes. The go list below runs as a subprocess, and the cache cannot see what a
// subprocess reads, so without this a stale pass could hide a new violation.
func trackSources(t *testing.T) {
	t.Helper()
	err := filepath.WalkDir("../..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") || d.Name() == "go.mod" {
			if _, err := os.ReadFile(p); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read sources: %v", err)
	}
}

// listPackages runs go list over the whole module, from the repo root.
func listPackages(t *testing.T) []pkg {
	t.Helper()
	trackSources(t)
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = "../.."
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	var pkgs []pkg
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for {
		var p pkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

// area names the part of the repo a package belongs to.
//
//	module:<name>  internal/<name>/... for a business module
//	platform       internal/platform/...
//	wiring         internal/wiring
//	other          everything else (cmd, tools, arch)
func area(importPath string) string {
	rel, ok := strings.CutPrefix(importPath, modulePath+"/internal/")
	if !ok {
		return "other"
	}
	first, _, _ := strings.Cut(rel, "/")
	switch {
	case first == "platform":
		return "platform"
	case first == "wiring":
		return "wiring"
	case slices.Contains(notModules, first):
		return "other"
	}
	return "module:" + first
}

// layer returns the layer inside a module's private tree: domain, app, ports, adapters, http,
// jobs, inbox, engine and so on. It returns "" for the module's public package and for anything
// outside a module.
func layer(importPath string) string {
	if !strings.HasPrefix(area(importPath), "module:") {
		return ""
	}
	rel := strings.TrimPrefix(importPath, modulePath+"/internal/")
	parts := strings.Split(rel, "/") // <module> internal <layer> ...
	if len(parts) < 3 || parts[1] != "internal" {
		return ""
	}
	return parts[2]
}

func TestModulesDoNotImportEachOther(t *testing.T) {
	for _, p := range listPackages(t) {
		owner := area(p.ImportPath)
		if !strings.HasPrefix(owner, "module:") {
			continue
		}
		for _, imp := range p.allImports() {
			if other := area(imp); strings.HasPrefix(other, "module:") && other != owner {
				t.Errorf("%s imports %s: modules meet in internal/wiring, not by importing each other", path.Base(p.ImportPath), imp)
			}
		}
	}
}

func TestPlatformImportsNoModuleAndNotWiring(t *testing.T) {
	for _, p := range listPackages(t) {
		if area(p.ImportPath) != "platform" {
			continue
		}
		for _, imp := range p.allImports() {
			if a := area(imp); strings.HasPrefix(a, "module:") || a == "wiring" {
				t.Errorf("%s imports %s: shared libraries must not depend on modules or wiring", p.ImportPath, imp)
			}
		}
	}
}

// TestOnlyTheTenantPackageSetsTheClinic keeps the one way of telling Postgres which clinic a
// transaction belongs to in one place. A second place that called set_config could set the clinic
// for the whole session (false instead of true), which a pooled connection would carry into the
// next request. Test files and the test harness are exempt: they act as the application on purpose.
func TestOnlyTheTenantPackageSetsTheClinic(t *testing.T) {
	allowed := []string{
		filepath.FromSlash("../platform/tenant"),
		filepath.FromSlash("../platform/testkit"),
	}
	err := filepath.WalkDir("../..", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		abs, _ := filepath.Abs(p)
		for _, a := range allowed {
			dir, _ := filepath.Abs(a)
			if strings.HasPrefix(abs, dir+string(filepath.Separator)) {
				return nil
			}
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, banned := range []string{"app.clinic_id", "set_config("} {
			if strings.Contains(string(src), banned) {
				t.Errorf("%s mentions %q: only internal/platform/tenant may set the clinic of a transaction (use tenant.InTx)", filepath.ToSlash(p), banned)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// forbidden lists, for each layer, the layers of the same module it must not import.
var forbidden = map[string][]string{
	"ports":    {"app", "adapters", "http", "jobs", "inbox"},
	"authz":    {"app", "adapters", "http", "jobs", "inbox"}, // the rules read domain and nothing that does I/O
	"app":      {"adapters", "http", "jobs", "inbox"},
	"adapters": {"app", "http", "jobs", "inbox"},
	"http":     {"adapters"},
	"jobs":     {"adapters"},
	"inbox":    {"adapters"},
}

// domainMayImport are the only packages from elsewhere in this repo that a domain package may
// import besides the standard library and its own domain folders: the money type and the typed ids.
var domainMayImport = []string{
	modulePath + "/internal/platform/money",
	modulePath + "/internal/platform/ids",
}

// testsMayUseFakes lets the tests of a module's use cases, and of its HTTP layer (which drives the
// real use cases over the fakes, so a request is tested end to end without a database), import the
// module's own in-memory fakes (adapters/fake): that is what the fakes are for. The code itself
// still may not.
func testsMayUseFakes(p pkg, l, imp string) bool {
	return (l == "app" || l == "http") && strings.HasSuffix(imp, "/adapters/fake") &&
		!slices.Contains(p.Imports, imp) &&
		(slices.Contains(p.TestImports, imp) || slices.Contains(p.XTestImports, imp))
}

func TestLayersInsideAModuleImportDownwards(t *testing.T) {
	for _, p := range listPackages(t) {
		l := layer(p.ImportPath)
		if l == "" {
			continue
		}
		owner := area(p.ImportPath)
		for _, imp := range p.allImports() {
			if area(imp) == owner {
				if bad := layer(imp); slices.Contains(forbidden[l], bad) && !testsMayUseFakes(p, l, imp) {
					t.Errorf("%s (%s) imports %s (%s): not allowed inside a module", p.ImportPath, l, imp, bad)
				}
			}
			ownDomain := area(imp) == owner && layer(imp) == "domain"
			if l == "domain" && strings.HasPrefix(imp, modulePath+"/") && !ownDomain && !slices.Contains(domainMayImport, imp) {
				t.Errorf("%s imports %s: domain code may import only the standard library, money and ids", p.ImportPath, imp)
			}
		}
	}
}
