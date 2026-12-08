// Command newmodule creates a module skeleton under internal/ and its wiring stub.
//
//	go run ./tools/newmodule <name> "<one-line purpose>" [extra/folder ...]
//
// It writes the public files (doc.go, api.go, events.go, module.go), the private folders the
// architecture document prescribes (domain, app, ports, adapters, http, jobs), any extra folders
// given on the command line, and internal/wiring/<name>.go.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
)

const modulePath = "github.com/mrazi22/afya-poa-server"

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// standardDirs are inside internal/<name>/internal/, the part only the module itself may import.
var standardDirs = []string{
	"domain",
	"app",
	"ports",
	"adapters/postgres",
	"adapters/fake",
	"http",
	"jobs",
}

type data struct {
	Name       string // package and folder name, for example "identity"
	Title      string // Go identifier, for example "Identity"
	Purpose    string
	ModulePath string
}

var files = map[string]string{
	"doc.go": `// Package {{.Name}} is the {{.Title}} module: {{.Purpose}}
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package {{.Name}}
`,
	"api.go": `package {{.Name}}

// This file is the public contract of the {{.Name}} module: the interface other modules may call
// and the types it returns. Write it before the first use case that another module depends on.
`,
	"events.go": `package {{.Name}}

// This file holds the events the {{.Name}} module publishes. They are public so that other modules
// can subscribe to them. Every event carries a unique id.
`,
	"module.go": `package {{.Name}}

// Module is what internal/wiring builds and what each process mounts. It will expose Routes, Jobs,
// Subscribers, Readiness, Exporter and Eraser.
type Module struct{}

// New returns the module. Ports implemented by real adapters are passed in here.
func New() *Module { return &Module{} }
`,
}

const wiringFile = `package wiring

import "{{.ModulePath}}/internal/{{.Name}}"

// {{.Title}} builds the {{.Name}} module with its real adapters.
func {{.Title}}() *{{.Name}}.Module { return {{.Name}}.New() }
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "newmodule:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: go run ./tools/newmodule <name> \"<one-line purpose>\" [extra/folder ...]")
	}
	name, purpose, extra := args[0], args[1], args[2:]
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q must be lower case letters and digits, starting with a letter", name)
	}
	d := data{Name: name, Title: strings.ToUpper(name[:1]) + name[1:], Purpose: purpose, ModulePath: modulePath}

	root := filepath.Join("internal", name)
	if _, err := os.Stat(root); err == nil {
		return fmt.Errorf("%s already exists", root)
	}

	for fname, text := range files {
		if err := render(filepath.Join(root, fname), text, d); err != nil {
			return err
		}
	}
	for _, dir := range append(append([]string{}, standardDirs...), extra...) {
		keep := filepath.Join(root, "internal", filepath.FromSlash(dir), ".gitkeep")
		if err := os.MkdirAll(filepath.Dir(keep), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(keep, nil, 0o644); err != nil {
			return err
		}
	}
	return render(filepath.Join("internal", "wiring", name+".go"), wiringFile, d)
}

func render(path, text string, d data) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return template.Must(template.New(path).Parse(text)).Execute(f, d)
}
