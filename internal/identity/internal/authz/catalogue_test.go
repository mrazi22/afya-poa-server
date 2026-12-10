package authz_test

import (
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
)

// defines reports what Define did with a rule: the panic message, or "" when it was accepted.
func defines(name string, r authz.Rule) (msg string) {
	defer func() {
		if p := recover(); p != nil {
			msg, _ = p.(string)
			if msg == "" {
				msg = "panic"
			}
		}
	}()
	authz.NewCatalogue().Define(name, r)
	return ""
}

func TestDefineAcceptsASoundRule(t *testing.T) {
	r := authz.Rule{Doc: "Read a thing.", Staff: []authz.StaffGrant{{Role: domain.Doctor, If: authz.Assigned}}}
	if msg := defines("thing.read", r); msg != "" {
		t.Errorf("a sound rule was refused: %s", msg)
	}
}

func TestDefineRefusesRulesThatCouldOnlyBeMistakes(t *testing.T) {
	ok := []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}
	cases := map[string]struct {
		name string
		rule authz.Rule
		want string
	}{
		"no name":                     {"", authz.Rule{Doc: "x", Staff: ok}, "lowercase dotted"},
		"one word":                    {"read", authz.Rule{Doc: "x", Staff: ok}, "lowercase dotted"},
		"capitals":                    {"Thing.Read", authz.Rule{Doc: "x", Staff: ok}, "lowercase dotted"},
		"a space":                     {"thing. read", authz.Rule{Doc: "x", Staff: ok}, "lowercase dotted"},
		"too long":                    {"a." + strings.Repeat("b", 80), authz.Rule{Doc: "x", Staff: ok}, "lowercase dotted"},
		"no doc":                      {"thing.read", authz.Rule{Staff: ok}, "Doc"},
		"nobody holds it":             {"thing.read", authz.Rule{Doc: "x"}, "nobody holds it"},
		"unknown role":                {"thing.read", authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: "god", If: authz.Always}}}, "unknown role"},
		"a role twice":                {"thing.read", authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Admin, If: authz.Always}, {Role: domain.Admin, If: authz.TargetBelowAdmin}}}, "twice"},
		"no condition":                {"thing.read", authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Admin}}}, "does not apply"},
		"switch on the wrong role":    {"thing.read", authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Reception, If: authz.ClinicalAccess}}}, "does not apply"},
		"doctor condition on a nurse": {"thing.read", authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Nurse, If: authz.AssignedActive}}}, "does not apply"},
		"bad support need":            {"thing.read", authz.Rule{Doc: "x", Staff: ok, Support: 9}, "support need"},
	}
	for label, c := range cases {
		msg := defines(c.name, c.rule)
		if msg == "" {
			t.Errorf("%s: accepted, want a refusal mentioning %q", label, c.want)
		} else if !strings.Contains(msg, c.want) {
			t.Errorf("%s: refused with %q, want it to mention %q", label, msg, c.want)
		}
	}
}

func TestDefineHoldsClinicalContentToTheInvariant(t *testing.T) {
	// Design section 4.2: admins and reception never obtain clinical content; nurses only if the
	// clinic granted it. The catalogue refuses to start with a clinical permission that breaks it.
	clinical := func(grants ...authz.StaffGrant) authz.Rule {
		return authz.Rule{Doc: "x", Clinical: true, Staff: grants}
	}
	for _, role := range []domain.Role{domain.Admin, domain.Owner, domain.Reception} {
		if msg := defines("x.read", clinical(authz.StaffGrant{Role: role, If: authz.Always})); !strings.Contains(msg, "never given") {
			t.Errorf("a clinical permission for %s: %q", role, msg)
		}
	}
	if msg := defines("x.read", clinical(authz.StaffGrant{Role: domain.Nurse, If: authz.Always})); !strings.Contains(msg, "switched it on") {
		t.Errorf("a clinical permission for every nurse: %q", msg)
	}
	if msg := defines("x.read", authz.Rule{Doc: "x", Clinical: true, Platform: true}); !strings.Contains(msg, "platform operator") {
		t.Errorf("a clinical permission for the platform operator: %q", msg)
	}
	if msg := defines("x.read", authz.Rule{Doc: "x", Clinical: true, Support: authz.SupportMetadata,
		Staff: []authz.StaffGrant{{Role: domain.Doctor, If: authz.AssignedActive}}}); !strings.Contains(msg, "metadata grant") {
		t.Errorf("a clinical permission a metadata grant could reach: %q", msg)
	}
	// What the invariant allows.
	for label, r := range map[string]authz.Rule{
		"doctor":                clinical(authz.StaffGrant{Role: domain.Doctor, If: authz.AssignedActive}),
		"nurse with the switch": clinical(authz.StaffGrant{Role: domain.Nurse, If: authz.ClinicalAccess}),
		"clinical grant":        {Doc: "x", Clinical: true, Support: authz.SupportClinical},
		"the patient":           {Doc: "x", Clinical: true, Patient: true},
	} {
		if msg := defines("x.read", r); msg != "" {
			t.Errorf("%s: refused: %s", label, msg)
		}
	}
	// A permission that is not clinical may go to anyone the rule names: the invariant is about content.
	if msg := defines("x.manage", authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Admin, If: authz.Always}}}); msg != "" {
		t.Errorf("a non-clinical admin permission: %s", msg)
	}
}

func TestDefineRefusesADuplicate(t *testing.T) {
	c := authz.NewCatalogue()
	r := authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}}
	c.Define("thing.read", r)
	defer func() {
		if recover() == nil {
			t.Error("a duplicate name must stop the program")
		}
	}()
	c.Define("thing.read", r)
}

func TestPermissionsBelongToTheirCatalogue(t *testing.T) {
	a, b := authz.NewCatalogue(), authz.NewCatalogue()
	r := authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}}
	pa := a.Define("thing.read", r)
	b.Define("thing.read", r)

	if _, ok := a.Lookup(pa); !ok {
		t.Error("a catalogue must know its own permission")
	}
	if _, ok := b.Lookup(pa); ok {
		t.Error("a permission minted by one catalogue must not be honoured by another, even with the same name")
	}
	if _, ok := a.Lookup(authz.Permission{}); ok {
		t.Error("the zero permission must not be found")
	}
	if got, ok := a.ByName("thing.read"); !ok || got != pa {
		t.Errorf("ByName = %v, %v", got, ok)
	}
	if _, ok := a.ByName("thing.write"); ok {
		t.Error("an unknown name must not be found")
	}
	if !pa.IsZero() == false && (authz.Permission{}).IsZero() == false {
		t.Error("IsZero is wrong")
	}
}

func TestDefineKeepsItsOwnCopyOfTheRule(t *testing.T) {
	c := authz.NewCatalogue()
	grants := []authz.StaffGrant{{Role: domain.Reception, If: authz.Always}}
	p := c.Define("thing.read", authz.Rule{Doc: "x", Staff: grants})
	grants[0].Role = domain.Owner // a caller changing the slice afterwards must not change the rule
	rule, _ := c.Lookup(p)
	if rule.Staff[0].Role != domain.Reception {
		t.Errorf("the catalogue's rule changed behind its back: %+v", rule.Staff)
	}
}

func TestAllKeepsDefinitionOrder(t *testing.T) {
	c := authz.NewCatalogue()
	r := authz.Rule{Doc: "x", Staff: []authz.StaffGrant{{Role: domain.Owner, If: authz.Always}}}
	for _, n := range []string{"c.one", "a.two", "b.three"} {
		c.Define(n, r)
	}
	var got []string
	for _, p := range c.All() {
		got = append(got, p.String())
	}
	if strings.Join(got, ",") != "c.one,a.two,b.three" {
		t.Errorf("All = %v", got)
	}
}
