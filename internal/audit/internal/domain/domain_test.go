package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func TestValidateAcceptsTheDesignsExamples(t *testing.T) {
	good := []struct {
		module, action string
		def            domain.Def
	}{
		{"records", "patient_page.opened", domain.Def{Category: domain.Access, Retention: domain.RetainClinical,
			Subjects: []string{"patient"}, SubjectRequired: true, Sections: []string{"intake", "tests", "thread"}}},
		{"payments", "payment.confirmed", domain.Def{Category: domain.Change, Retention: domain.RetainFinancial, Subjects: []string{"payment"}}},
		{"identity", "sign_in.failed", domain.Def{Category: domain.Security, Retention: domain.RetainSecurity}},
		{"tenancy", "clinic.suspended", domain.Def{Category: domain.Platform, Retention: domain.RetainFinancial, Reason: domain.ReasonRequired}},
		{"identity", "support.access", domain.Def{Category: domain.Access, Retention: domain.RetainClinical, Reason: domain.ReasonRequired}},
	}
	for _, g := range good {
		if err := domain.Validate(g.module, g.action, g.def); err != nil {
			t.Errorf("%s.%s: %v", g.module, g.action, err)
		}
	}
}

func TestValidateRefusesWhatTheCatalogueMustNeverHold(t *testing.T) {
	ok := domain.Def{Category: domain.Access, Retention: domain.RetainClinical}
	with := func(f func(*domain.Def)) domain.Def { d := ok; f(&d); return d }

	cases := []struct {
		name           string
		module, action string
		def            domain.Def
		want           string
	}{
		{"a module that does not exist", "billing", "x.y", ok, "is not one of"},
		{"an upper case key", "records", "Patient.Opened", ok, "lowercase dotted"},
		{"a key with a space", "records", "patient page", ok, "lowercase dotted"},
		{"an empty action", "records", "", ok, "lowercase dotted"},
		{"a key that is too long", "records", strings.Repeat("a", 70), ok, "longer than"},
		{"an unknown category", "records", "x.y", with(func(d *domain.Def) { d.Category = "SECRET" }), "unknown category"},
		{"an unknown retention class", "records", "x.y", with(func(d *domain.Def) { d.Retention = "FOREVER" }), "unknown retention"},
		{"an unknown reason rule", "records", "x.y", with(func(d *domain.Def) { d.Reason = 9 }), "unknown reason rule"},
		{"an access entry kept as a financial record", "records", "x.y", with(func(d *domain.Def) { d.Retention = domain.RetainFinancial }), "cannot have retention"},
		{"a security entry kept as clinical", "identity", "x.y", domain.Def{Category: domain.Security, Retention: domain.RetainClinical}, "cannot have retention"},
		{"clinical retention on a platform entry", "tenancy", "x.y", domain.Def{Category: domain.Platform, Retention: domain.RetainClinical}, "cannot have retention"},
		{"a subject required but none allowed", "records", "x.y", with(func(d *domain.Def) { d.SubjectRequired = true }), "no subject kind is allowed"},
		{"a subject kind with a capital", "records", "x.y", with(func(d *domain.Def) { d.Subjects = []string{"Patient"} }), "subject kind"},
		{"a section listed twice", "records", "x.y", with(func(d *domain.Def) { d.Sections = []string{"a", "a"} }), "listed twice"},
		{"a section that is free text", "records", "x.y", with(func(d *domain.Def) { d.Sections = []string{"the patient's name"} }), "section"},
		{"too many sections", "records", "x.y", with(func(d *domain.Def) {
			for i := 0; i < 21; i++ {
				d.Sections = append(d.Sections, "s"+strings.Repeat("a", i))
			}
		}), "more than"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := domain.Validate(c.module, c.action, c.def)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want one mentioning %q", err, c.want)
			}
		})
	}
}

func TestDefinePanicsSoABadCatalogueStopsTheStart(t *testing.T) {
	c := domain.NewCatalogue()
	good := domain.Def{Category: domain.Access, Retention: domain.RetainClinical}
	c.Define("records", "report.opened", good)

	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: no panic", name)
			}
		}()
		f()
	}
	mustPanic("a duplicate", func() { c.Define("records", "report.opened", good) })
	mustPanic("an invalid definition", func() { c.Define("records", "Bad Key", good) })
}

func TestLookupKnowsOnlyWhatWasDefined(t *testing.T) {
	c := domain.NewCatalogue()
	def := domain.Def{Category: domain.Change, Retention: domain.RetainFinancial, Subjects: []string{"payment"}}
	key := c.Define("payments", "payment.confirmed", def)

	got, ok := c.Lookup(key)
	if !ok || got.Category != domain.Change {
		t.Fatalf("Lookup = %+v, %v", got, ok)
	}
	if key.String() != "payments.payment.confirmed" {
		t.Errorf("key = %q", key)
	}
	if _, ok := c.Lookup(domain.ActionKey{}); ok {
		t.Error("the zero key is known")
	}
	if !(domain.ActionKey{}).IsZero() || key.IsZero() {
		t.Error("IsZero is wrong")
	}

	// A key made by another catalogue is unknown here: it is the name that counts.
	other := domain.NewCatalogue()
	foreign := other.Define("payments", "payment.refunded", def)
	if _, ok := c.Lookup(foreign); ok {
		t.Error("a key from another catalogue was accepted")
	}

	// The definition cannot be changed through the slice the caller still holds.
	def.Subjects[0] = "patient"
	if got, _ := c.Lookup(key); got.Subjects[0] != "payment" {
		t.Error("changing the caller's slice changed the catalogue")
	}

	if keys := c.Keys(); len(keys) != 1 || keys[0] != key {
		t.Errorf("Keys = %v", keys)
	}
}

func TestCheckEnforcesTheReasonSubjectAndSectionRules(t *testing.T) {
	patient := ids.New()
	def := domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical, Reason: domain.ReasonRequired,
		Subjects: []string{"patient"}, SubjectRequired: true, Sections: []string{"intake", "tests"},
	}
	good := domain.Entry{Subject: domain.Subject{Kind: "patient", ID: patient}, Reason: "Support ticket 4821", Sections: []string{"intake"}}
	if err := def.Check(good); err != nil {
		t.Fatalf("a good entry: %v", err)
	}

	with := func(f func(*domain.Entry)) domain.Entry { e := good; f(&e); return e }
	cases := []struct {
		name string
		e    domain.Entry
		want error
	}{
		{"no reason where one is required", with(func(e *domain.Entry) { e.Reason = "" }), domain.ErrReasonRequired},
		{"a reason with an email address", with(func(e *domain.Entry) { e.Reason = "asked by mary@example.com" }), domain.ErrReasonPersonalData},
		{"a reason with a phone number", with(func(e *domain.Entry) { e.Reason = "call 0712 345 678" }), domain.ErrReasonPersonalData},
		{"a reason that is too long", with(func(e *domain.Entry) { e.Reason = strings.Repeat("a", domain.MaxReasonRunes+1) }), domain.ErrReasonTooLong},
		{"no subject where one is required", with(func(e *domain.Entry) { e.Subject = domain.Subject{} }), domain.ErrSubjectRequired},
		{"the wrong kind of subject", with(func(e *domain.Entry) { e.Subject.Kind = "consult" }), domain.ErrSubjectNotAllowed},
		{"a subject without an id", with(func(e *domain.Entry) { e.Subject.ID = ids.ID{} }), domain.ErrSubjectNotAllowed},
		{"a section the action does not list", with(func(e *domain.Entry) { e.Sections = []string{"billing"} }), domain.ErrSectionNotAllowed},
		{"a section named twice", with(func(e *domain.Entry) { e.Sections = []string{"intake", "intake"} }), domain.ErrSectionNotAllowed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := def.Check(c.e); !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
		})
	}

	t.Run("a reason where none is allowed", func(t *testing.T) {
		quiet := domain.Def{Category: domain.Access, Retention: domain.RetainClinical}
		if err := quiet.Check(domain.Entry{Reason: "why not"}); !errors.Is(err, domain.ErrReasonNotAllowed) {
			t.Errorf("err = %v, want ErrReasonNotAllowed", err)
		}
		if err := quiet.Check(domain.Entry{Subject: domain.Subject{Kind: "patient", ID: patient}}); !errors.Is(err, domain.ErrSubjectNotAllowed) {
			t.Errorf("a subject on an action that takes none: err = %v", err)
		}
	})
}

func TestACountOfSixDigitsIsNotAContactNumber(t *testing.T) {
	def := domain.Def{Category: domain.Platform, Retention: domain.RetainFinancial, Reason: domain.ReasonRequired}
	if err := def.Check(domain.Entry{Reason: "ticket 123456"}); err != nil {
		t.Errorf("six digits: %v", err)
	}
	if err := def.Check(domain.Entry{Reason: "ticket 1234567"}); !errors.Is(err, domain.ErrReasonPersonalData) {
		t.Errorf("seven digits: err = %v", err)
	}
}

func TestCategoryRules(t *testing.T) {
	failOpen := map[domain.Category]bool{domain.Security: true}
	visible := map[domain.Category]bool{domain.Access: true, domain.Change: true, domain.Privacy: true}
	for _, c := range []domain.Category{domain.Access, domain.Change, domain.Privacy, domain.Admin, domain.Security, domain.Platform} {
		if !c.Valid() {
			t.Errorf("%s is not valid", c)
		}
		if c.FailOpen() != failOpen[c] {
			t.Errorf("%s FailOpen = %v", c, c.FailOpen())
		}
		if c.PatientVisible() != visible[c] {
			t.Errorf("%s PatientVisible = %v", c, c.PatientVisible())
		}
	}
	if domain.Category("").Valid() || domain.Category("access").Valid() {
		t.Error("an empty or lower case category is valid")
	}
}
