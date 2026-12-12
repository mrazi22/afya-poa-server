package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Tenancy's actions (design decision AU3): what the platform operator does in the console. They are
// PLATFORM entries of the platform's own chain, written with RecordPlatform and kept as long as
// financial records. A console action whose entry cannot be written does not happen (PLATFORM
// entries fail closed).
//
// No entry holds a name, an address or a phone number: the subject is a session or a clinic's id.
var (
	// TenancyConsoleLoginSucceeded: the operator signed in to the console with a second factor and
	// was given a session. The subject is the session.
	TenancyConsoleLoginSucceeded = define("tenancy", "console.login.succeeded", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"session"}, SubjectRequired: true,
	})

	// TenancyClinicCreateRequested: the operator asked for a clinic to be created (or, with the same
	// id, for its creation to carry on). It is written before anything is done, so a creation that
	// then fails still has its entry. The subject is the clinic.
	TenancyClinicCreateRequested = define("tenancy", "clinic.create_requested", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicSetupRun: the operator ran a clinic's setup steps again (the retry button). The
	// subject is the clinic.
	TenancyClinicSetupRun = define("tenancy", "clinic.setup_run", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})

	// TenancyClinicOwnerLinkIssued: the operator asked for a fresh link for a clinic's first owner and
	// was shown it. Written before the link is made. The link itself is never in the entry; the subject
	// is the clinic.
	TenancyClinicOwnerLinkIssued = define("tenancy", "clinic.owner_link_issued", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"clinic"}, SubjectRequired: true,
	})
)
