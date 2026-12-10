package audit

import "github.com/mrazi22/afya-poa-server/internal/audit/internal/domain"

// Identity's actions (design decision AU3). Only the one Identity S0 records is declared here; the
// sign-in, staff, doctor and support-grant actions are added by the steps that record them, each
// with the pull request that writes the code, so an action is never in the catalogue before
// anything can use it.
var (
	// IdentityAuthzRefused: Identity's Authz refused a request. It is written as a DENIED entry by
	// RecordDenied, on its own connection, so it survives the rollback of the refused request. The
	// reason holds the name of the permission that was refused (a catalogue key such as
	// consult.clinical.read, never free text) and the subject is what it was asked about. It is a
	// SECURITY entry: best effort, so a failure to write it never turns a refusal into an error.
	//
	// The subject kinds are Identity's resource kinds; internal/wiring has a test that keeps the two
	// lists equal.
	IdentityAuthzRefused = define("identity", "authz.refused", domain.Def{
		Category: domain.Security, Retention: domain.RetainSecurity,
		Reason:   domain.ReasonRequired,
		Subjects: []string{"clinic", "patient", "consult", "thread", "payment", "user", "platform"},
	})
)
