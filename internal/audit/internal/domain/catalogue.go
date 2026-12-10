package domain

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Modules are the only prefixes an action key may start with: the module that owns the action.
var Modules = []string{
	"tenancy", "identity", "audit", "payments", "consultation", "intake", "records", "messaging", "reviews",
}

const (
	maxKeyLength  = 64
	maxSections   = 20
	maxSubjects   = 10
	keyPartFormat = `[a-z][a-z0-9_]*`
)

var (
	actionFormat = regexp.MustCompile(`^` + keyPartFormat + `(\.` + keyPartFormat + `)*$`)
	wordFormat   = regexp.MustCompile(`^` + keyPartFormat + `$`)
)

// ActionKey names one recordable action, such as "records.patient_page.opened". The only way to get
// one is Catalogue.Define, and its field is private, so code outside this package cannot make one up
// from a string: a key that is not in the catalogue does not compile. The zero value is the unknown
// action, and Record refuses it.
type ActionKey struct{ name string }

// String returns the dotted key.
func (k ActionKey) String() string { return k.name }

// IsZero reports whether k is the unknown action.
func (k ActionKey) IsZero() bool { return k.name == "" }

// Def is the rulebook for one action. It is reviewed code: adding an action is a pull request.
type Def struct {
	Category  Category
	Retention Retention
	Reason    ReasonRule

	// Subjects are the kinds of thing the action may be done to ("patient", "consult"...). Empty
	// means the action takes no subject.
	Subjects []string
	// SubjectRequired makes a subject mandatory.
	SubjectRequired bool
	// Sections are the codes of the parts of a page that may be named as shown. Empty means none.
	Sections []string
}

// Validate checks a definition before it enters the catalogue. module is the owning module and
// action the rest of the key.
func Validate(module, action string, d Def) error {
	if !slices.Contains(Modules, module) {
		return fmt.Errorf("module %q is not one of %s", module, strings.Join(Modules, ", "))
	}
	key := module + "." + action
	if !actionFormat.MatchString(action) {
		return fmt.Errorf("action %q: want lowercase dotted words like viewer.opened", key)
	}
	if len(key) > maxKeyLength {
		return fmt.Errorf("action %q: longer than %d characters", key, maxKeyLength)
	}
	if !d.Category.Valid() {
		return fmt.Errorf("action %q: unknown category %q", key, d.Category)
	}
	if !d.Retention.Valid() {
		return fmt.Errorf("action %q: unknown retention class %q", key, d.Retention)
	}
	if !d.Reason.Valid() {
		return fmt.Errorf("action %q: unknown reason rule %d", key, d.Reason)
	}

	// The retention class follows the category, with one freedom: a clinical or administrative
	// change may be financial (a payment confirmed is a CHANGE kept as a financial record).
	allowed := map[Category][]Retention{
		Access:   {RetainClinical},
		Privacy:  {RetainClinical},
		Change:   {RetainClinical, RetainFinancial},
		Admin:    {RetainClinical, RetainFinancial},
		Security: {RetainSecurity},
		Platform: {RetainFinancial},
	}[d.Category]
	if !slices.Contains(allowed, d.Retention) {
		return fmt.Errorf("action %q: a %s action cannot have retention %s (allowed: %v)", key, d.Category, d.Retention, allowed)
	}

	if err := checkWords(key, "subject kind", d.Subjects, maxSubjects); err != nil {
		return err
	}
	if d.SubjectRequired && len(d.Subjects) == 0 {
		return fmt.Errorf("action %q: a subject is required but no subject kind is allowed", key)
	}
	return checkWords(key, "section", d.Sections, maxSections)
}

func checkWords(key, what string, words []string, max int) error {
	if len(words) > max {
		return fmt.Errorf("action %q: more than %d %ss", key, max, what)
	}
	seen := map[string]bool{}
	for _, w := range words {
		if !wordFormat.MatchString(w) {
			return fmt.Errorf("action %q: %s %q: want lowercase letters, digits and underscores", key, what, w)
		}
		if seen[w] {
			return fmt.Errorf("action %q: %s %q is listed twice", key, what, w)
		}
		seen[w] = true
	}
	return nil
}

// Catalogue is the list of every recordable action. Build it at start-up with Define and then only
// read it: it is not safe for concurrent writes.
type Catalogue struct {
	defs map[string]Def
}

// NewCatalogue returns an empty catalogue.
func NewCatalogue() *Catalogue { return &Catalogue{defs: map[string]Def{}} }

// Define adds an action and returns its key. It panics if the definition is invalid or the key is
// already taken, which stops the program at start-up (and the tests), as the design asks: an
// unknown or malformed action must never reach production.
func (c *Catalogue) Define(module, action string, d Def) ActionKey {
	if err := Validate(module, action, d); err != nil {
		panic("audit catalogue: " + err.Error())
	}
	key := module + "." + action
	if _, dup := c.defs[key]; dup {
		panic(fmt.Sprintf("audit catalogue: action %q is defined twice", key))
	}
	// Keep our own copy of the slices, so a caller cannot change the rules afterwards.
	d.Subjects = slices.Clone(d.Subjects)
	d.Sections = slices.Clone(d.Sections)
	c.defs[key] = d
	return ActionKey{name: key}
}

// Lookup returns the definition of k, and false if the catalogue does not know it (including the
// zero key).
func (c *Catalogue) Lookup(k ActionKey) (Def, bool) {
	d, ok := c.defs[k.name]
	return d, ok
}

// Keys returns every action key, sorted.
func (c *Catalogue) Keys() []ActionKey {
	names := make([]string, 0, len(c.defs))
	for name := range c.defs {
		names = append(names, name)
	}
	sort.Strings(names)
	keys := make([]ActionKey, len(names))
	for i, n := range names {
		keys[i] = ActionKey{name: n}
	}
	return keys
}
