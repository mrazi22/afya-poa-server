package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Actions that exist only in this package's test binary, for the tests that need a kind of action
// audit itself does not have yet (a SECURITY one, one with sections). They are not in the catalogue
// the program runs with.
var (
	// SecurityActionForTests is best-effort: a failed write is logged, never returned.
	SecurityActionForTests = define("audit", "test.security_event", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
	})

	// PageActionForTests names a subject and sections and needs a reason.
	PageActionForTests = define("audit", "test.page_opened", domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical, Reason: domain.ReasonRequired,
		Subjects: []string{"patient"}, SubjectRequired: true,
		Sections: []string{"summary", "notes", "lab_results"},
	})
)
