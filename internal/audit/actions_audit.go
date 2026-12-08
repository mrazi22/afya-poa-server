package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Audit's own actions (design decision AU3). The viewer and the exports arrive in S3 and S4; their
// keys are declared now so the catalogue's shape is settled before the first module records.
//
// Adding an action is a pull request: its category, retention class, reason rule, subjects and
// sections are reviewed here, not chosen by the caller.
var (
	// ViewerOpened: someone opened the audit viewer.
	ViewerOpened = define("audit", "viewer.opened", domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical,
	})

	// ExportCreated: someone exported the trail, for the clinic or for one patient.
	ExportCreated = define("audit", "export.created", domain.Def{
		Category: domain.Access, Retention: domain.RetainClinical,
		Subjects: []string{"patient"},
	})

	// AnomalyReviewed: an owner marked an unusual-access alert as reviewed.
	AnomalyReviewed = define("audit", "anomaly.reviewed", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical,
		Subjects: []string{"anomaly"}, SubjectRequired: true,
	})

	// IncidentReviewRun: someone ran the incident review over a person's or a patient's trail.
	IncidentReviewRun = define("audit", "incident_review.run", domain.Def{
		Category: domain.Admin, Retention: domain.RetainClinical, Reason: domain.ReasonRequired,
		Subjects: []string{"patient", "user"},
	})

	// RuleChanged: the platform changed an unusual-access rule.
	RuleChanged = define("audit", "rule.changed", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
		Subjects: []string{"rule"}, SubjectRequired: true,
	})

	// VerifyRun: the platform ran the integrity check by hand.
	VerifyRun = define("audit", "verify.run", domain.Def{
		Category: domain.Platform, Retention: domain.RetainFinancial,
	})
)
