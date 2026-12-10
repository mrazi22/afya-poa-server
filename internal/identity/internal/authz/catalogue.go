package authz

import (
	"fmt"
	"sync"
)

// Catalogue is the list of every permission. Permissions are added to it only by the declarations in
// the identity package's permissions.go, which run when the program starts: an invalid or
// duplicate definition stops the program (and every test) at once.
type Catalogue struct {
	mu    sync.RWMutex
	rules map[string]Rule
	order []string
}

// NewCatalogue returns an empty catalogue.
func NewCatalogue() *Catalogue { return &Catalogue{rules: map[string]Rule{}} }

// Define adds a permission and returns the only value that names it. It panics on an invalid or
// duplicate definition: this runs at start-up, and a catalogue that is wrong must not serve.
func (c *Catalogue) Define(name string, r Rule) Permission {
	if err := validate(name, r); err != nil {
		panic("authz: " + err.Error())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.rules[name]; dup {
		panic(fmt.Sprintf("authz: permission %q is defined twice", name))
	}
	r.Staff = append([]StaffGrant(nil), r.Staff...) // the rule is the catalogue's own copy
	c.rules[name] = r
	c.order = append(c.order, name)
	return Permission{name: name, cat: c}
}

// Lookup returns the rule for p, and false for the zero permission and for a permission that came
// from another catalogue.
func (c *Catalogue) Lookup(p Permission) (Rule, bool) {
	if p.cat != c || p.name == "" {
		return Rule{}, false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.rules[p.name]
	return r, ok
}

// ByName returns the permission with the given name. Modules name permissions in their own ports
// as strings (they may not import Identity), and wiring turns the name into the permission here;
// an unknown name is not found, which the caller must treat as a refusal.
func (c *Catalogue) ByName(name string) (Permission, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if _, ok := c.rules[name]; !ok {
		return Permission{}, false
	}
	return Permission{name: name, cat: c}, true
}

// All returns every permission in the order it was defined.
func (c *Catalogue) All() []Permission {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Permission, len(c.order))
	for i, n := range c.order {
		out[i] = Permission{name: n, cat: c}
	}
	return out
}
